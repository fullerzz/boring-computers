package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"os/user"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

const (
	maxCodexMessageBytes = 32 << 20
	codexRunTimeout      = 10 * time.Minute
)

var (
	codexRunMu   sync.Mutex
	errCodexBusy = errors.New("another OpenAI Codex agent is already running")
)

type codexTransport interface {
	ReadMessage() (json.RawMessage, error)
	WriteMessage(any) error
	Close() error
}

type jsonlTransport struct {
	reader *bufio.Reader
	read   io.ReadCloser
	write  io.WriteCloser
	enc    *json.Encoder
	mu     sync.Mutex
}

func newJSONLTransport(read io.ReadCloser, write io.WriteCloser) *jsonlTransport {
	return &jsonlTransport{
		reader: bufio.NewReaderSize(read, 64<<10),
		read:   read,
		write:  write,
		enc:    json.NewEncoder(write),
	}
}

func (transport *jsonlTransport) ReadMessage() (json.RawMessage, error) {
	var line []byte
	for {
		fragment, err := transport.reader.ReadSlice('\n')
		if len(line)+len(fragment) > maxCodexMessageBytes {
			return nil, fmt.Errorf("Codex message exceeds %d bytes", maxCodexMessageBytes)
		}
		line = append(line, fragment...)
		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		trimmed := bytes.TrimSpace(line)
		if len(trimmed) != 0 {
			if !json.Valid(trimmed) {
				return nil, fmt.Errorf("invalid JSON from Codex app-server")
			}
			return json.RawMessage(trimmed), nil
		}
		if err != nil {
			return nil, err
		}
		line = line[:0]
	}
}

func (transport *jsonlTransport) WriteMessage(value any) error {
	transport.mu.Lock()
	defer transport.mu.Unlock()
	return transport.enc.Encode(value)
}

func (transport *jsonlTransport) Close() error {
	return errors.Join(transport.write.Close(), transport.read.Close())
}

type codexProvider struct {
	cfg        Config
	runTimeout time.Duration
	start      func(context.Context, Config) (codexTransport, func() error, error)
}

func newCodexProvider(cfg Config) *codexProvider {
	return &codexProvider{cfg: cfg, runTimeout: codexRunTimeout, start: startCodexProcess}
}

func (provider *codexProvider) Run(ctx context.Context, run agentRun) error {
	// ponytail: one process per shared Codex home avoids auth/config races; use a
	// long-lived app-server only if concurrent subscription runs become necessary.
	if !codexRunMu.TryLock() {
		return errCodexBusy
	}
	defer codexRunMu.Unlock()

	timeout := provider.runTimeout
	if timeout <= 0 {
		timeout = codexRunTimeout
	}
	runContext, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	start := provider.start
	if start == nil {
		start = startCodexProcess
	}
	transport, cleanup, err := start(runContext, provider.cfg)
	if err != nil {
		return err
	}
	err = runCodexSession(runContext, transport, run)
	_ = transport.Close()
	cleanupErr := cleanup()
	if err != nil {
		return err
	}
	if runContext.Err() != nil {
		return runContext.Err()
	}
	// Closing the pipes intentionally terminates this one-run app-server, so its
	// post-completion exit status is not useful.
	_ = cleanupErr
	return nil
}

func startCodexProcess(ctx context.Context, cfg Config) (codexTransport, func() error, error) {
	if cfg.CodexBin == "" || cfg.CodexHome == "" || cfg.CodexWorkDir == "" || cfg.CodexUser == "" {
		return nil, nil, fmt.Errorf("OpenAI Codex is not fully configured")
	}
	account, err := user.Lookup(cfg.CodexUser)
	if err != nil {
		return nil, nil, fmt.Errorf("OpenAI Codex user %q is unavailable", cfg.CodexUser)
	}
	uid, err := strconv.ParseUint(account.Uid, 10, 32)
	if err != nil {
		return nil, nil, fmt.Errorf("OpenAI Codex user %q has an invalid uid", cfg.CodexUser)
	}
	gid, err := strconv.ParseUint(account.Gid, 10, 32)
	if err != nil {
		return nil, nil, fmt.Errorf("OpenAI Codex user %q has an invalid gid", cfg.CodexUser)
	}

	processContext, cancel := context.WithCancel(ctx)
	command := exec.CommandContext(processContext, cfg.CodexBin, codexArgs()...)
	command.Dir = cfg.CodexWorkDir
	command.Env = codexChildEnv(cfg, account.HomeDir)
	command.Stderr = io.Discard
	command.WaitDelay = 5 * time.Second
	command.SysProcAttr = &syscall.SysProcAttr{
		Setsid: true,
		Credential: &syscall.Credential{
			Uid:    uint32(uid),
			Gid:    uint32(gid),
			Groups: []uint32{uint32(gid)},
		},
	}
	command.Cancel = func() error {
		if command.Process == nil {
			return nil
		}
		return syscall.Kill(-command.Process.Pid, syscall.SIGKILL)
	}
	stdout, err := command.StdoutPipe()
	if err != nil {
		cancel()
		return nil, nil, fmt.Errorf("could not open OpenAI Codex output")
	}
	stdin, err := command.StdinPipe()
	if err != nil {
		cancel()
		return nil, nil, fmt.Errorf("could not open OpenAI Codex input")
	}
	if err := command.Start(); err != nil {
		cancel()
		_ = stdout.Close()
		_ = stdin.Close()
		return nil, nil, fmt.Errorf("could not start OpenAI Codex")
	}
	cleanup := func() error {
		cancel()
		return command.Wait()
	}
	return newJSONLTransport(stdout, stdin), cleanup, nil
}

func codexArgs() []string {
	args := []string{"--strict-config"}
	for _, feature := range []string{
		"apps", "plugins", "remote_plugin", "multi_agent", "browser_use",
		"browser_use_external", "browser_use_full_cdp_access", "computer_use",
		"image_generation", "hooks", "goals", "memories",
		"skill_mcp_dependency_install", "shell_tool", "unified_exec",
	} {
		args = append(args, "--disable", feature)
	}
	return append(args,
		"-c", `web_search="disabled"`,
		"-c", "mcp_servers={}",
		"-c", "analytics.enabled=false",
		"app-server", "--stdio",
	)
}

// The child receives no daemon credentials or ambient executable search path.
func codexChildEnv(cfg Config, home string) []string {
	if home == "" {
		home = cfg.CodexHome
	}
	return []string{
		"HOME=" + home,
		"CODEX_HOME=" + cfg.CodexHome,
		"PATH=/usr/local/bin:/usr/bin:/bin",
		"LANG=C.UTF-8",
		"LC_ALL=C.UTF-8",
		"TERM=dumb",
		"NO_COLOR=1",
	}
}

func codexSafetyConfig() map[string]any {
	features := map[string]any{}
	for _, feature := range []string{
		"apps", "plugins", "remote_plugin", "multi_agent", "browser_use",
		"browser_use_external", "browser_use_full_cdp_access", "computer_use",
		"image_generation", "hooks", "goals", "memories",
		"skill_mcp_dependency_install", "shell_tool", "unified_exec",
	} {
		features[feature] = false
	}
	return map[string]any{
		"web_search":                              "disabled",
		"mcp_servers":                             map[string]any{},
		"include_environment_context":             false,
		"include_permissions_instructions":        false,
		"include_apps_instructions":               false,
		"include_collaboration_mode_instructions": false,
		"features":                                features,
	}
}

type codexEnvelope struct {
	ID     json.RawMessage `json:"id"`
	Method string          `json:"method"`
	Params json.RawMessage `json:"params"`
	Result json.RawMessage `json:"result"`
	Error  *struct {
		Message string `json:"message"`
	} `json:"error"`
}

func runCodexSession(ctx context.Context, transport codexTransport, run agentRun) error {
	if err := transport.WriteMessage(map[string]any{
		"id":     1,
		"method": "initialize",
		"params": map[string]any{
			"clientInfo": map[string]any{"name": "nehemiahd", "title": "Nehemiah", "version": "1"},
			"capabilities": map[string]any{
				"experimentalApi":    true,
				"requestAttestation": false,
			},
		},
	}); err != nil {
		return fmt.Errorf("could not initialize OpenAI Codex")
	}
	if _, err := readCodexResponse(ctx, transport, 1); err != nil {
		return err
	}
	if err := transport.WriteMessage(map[string]any{"method": "initialized"}); err != nil {
		return fmt.Errorf("could not acknowledge OpenAI Codex initialization")
	}

	threadParams := map[string]any{
		"baseInstructions":      run.System,
		"cwd":                   run.WorkingDir,
		"approvalPolicy":        "never",
		"sandbox":               "read-only",
		"ephemeral":             true,
		"experimentalRawEvents": false,
		"environments":          []any{},
		"config":                codexSafetyConfig(),
		"dynamicTools": []any{map[string]any{
			"type":        "function",
			"name":        run.Tool.Name,
			"description": run.Tool.Description,
			"inputSchema": run.Tool.InputSchema,
		}},
	}
	if run.Model != "" {
		threadParams["model"] = run.Model
	}
	if err := transport.WriteMessage(map[string]any{"id": 2, "method": "thread/start", "params": threadParams}); err != nil {
		return fmt.Errorf("could not start an OpenAI Codex thread")
	}
	threadRaw, err := readCodexResponse(ctx, transport, 2)
	if err != nil {
		return err
	}
	var threadResult struct {
		Thread struct {
			ID string `json:"id"`
		} `json:"thread"`
	}
	if json.Unmarshal(threadRaw, &threadResult) != nil || threadResult.Thread.ID == "" {
		return fmt.Errorf("OpenAI Codex returned an invalid thread")
	}

	input := []any{map[string]any{
		"type":          "text",
		"text":          "Your task: " + run.Goal,
		"text_elements": []any{},
	}}
	if len(run.InitialPNG) != 0 {
		input = append(input, map[string]any{"type": "image", "url": pngDataURL(run.InitialPNG)})
	}
	turnParams := map[string]any{
		"threadId":     threadResult.Thread.ID,
		"input":        input,
		"environments": []any{},
	}
	if run.Effort != "" {
		turnParams["effort"] = run.Effort
	}
	if err := transport.WriteMessage(map[string]any{"id": 3, "method": "turn/start", "params": turnParams}); err != nil {
		return fmt.Errorf("could not start an OpenAI Codex turn")
	}
	if _, err := readCodexResponse(ctx, transport, 3); err != nil {
		return err
	}

	toolCalls := 0
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		raw, err := transport.ReadMessage()
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return fmt.Errorf("OpenAI Codex disconnected")
		}
		var envelope codexEnvelope
		if json.Unmarshal(raw, &envelope) != nil {
			return fmt.Errorf("OpenAI Codex returned an invalid message")
		}
		if envelope.Error != nil {
			return codexError(envelope.Error.Message)
		}

		switch envelope.Method {
		case "item/tool/call":
			var call struct {
				Tool      string         `json:"tool"`
				Arguments map[string]any `json:"arguments"`
			}
			if len(envelope.ID) == 0 || json.Unmarshal(envelope.Params, &call) != nil {
				return fmt.Errorf("OpenAI Codex returned an invalid tool call")
			}
			if call.Tool != run.Tool.Name || run.Tool.Call == nil {
				if err := writeCodexToolResult(transport, envelope.ID, agentToolResult{Text: "tool is unavailable", IsError: true}); err != nil {
					return err
				}
				continue
			}
			if toolCalls >= run.MaxSteps {
				if err := writeCodexToolResult(transport, envelope.ID, agentToolResult{Text: errAgentStepLimit.Error(), IsError: true}); err != nil {
					return err
				}
				return errAgentStepLimit
			}
			toolCalls++
			result := run.Tool.Call(ctx, call.Arguments)
			if err := ctx.Err(); err != nil {
				return err
			}
			if err := writeCodexToolResult(transport, envelope.ID, result); err != nil {
				return err
			}

		case "item/completed":
			var completed struct {
				Item struct {
					Type string `json:"type"`
					Text string `json:"text"`
				} `json:"item"`
			}
			if json.Unmarshal(envelope.Params, &completed) == nil && completed.Item.Type == "agentMessage" {
				if text := strings.TrimSpace(completed.Item.Text); text != "" {
					run.say(text)
				}
			}

		case "turn/completed":
			var completed struct {
				Turn struct {
					Status string `json:"status"`
					Error  *struct {
						Message string `json:"message"`
					} `json:"error"`
				} `json:"turn"`
			}
			if json.Unmarshal(envelope.Params, &completed) != nil {
				return fmt.Errorf("OpenAI Codex returned an invalid completion")
			}
			if completed.Turn.Status == "completed" {
				return nil
			}
			if completed.Turn.Error != nil {
				return codexError(completed.Turn.Error.Message)
			}
			return fmt.Errorf("OpenAI Codex turn ended with status %q", completed.Turn.Status)

		case "error":
			var notification struct {
				Error struct {
					Message string `json:"message"`
				} `json:"error"`
			}
			_ = json.Unmarshal(envelope.Params, &notification)
			return codexError(notification.Error.Message)
		}
	}
}

func readCodexResponse(ctx context.Context, transport codexTransport, id int) (json.RawMessage, error) {
	wantedID := strconv.Itoa(id)
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		raw, err := transport.ReadMessage()
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return nil, fmt.Errorf("OpenAI Codex disconnected during startup")
		}
		var envelope codexEnvelope
		if json.Unmarshal(raw, &envelope) != nil {
			return nil, fmt.Errorf("OpenAI Codex returned an invalid startup message")
		}
		if envelope.Error != nil {
			return nil, codexError(envelope.Error.Message)
		}
		if envelope.Method == "error" {
			return nil, codexError("")
		}
		if strings.TrimSpace(string(envelope.ID)) == wantedID {
			return envelope.Result, nil
		}
	}
}

func writeCodexToolResult(transport codexTransport, id json.RawMessage, result agentToolResult) error {
	var content []any
	if len(result.PNG) != 0 && !result.IsError {
		content = []any{map[string]any{"type": "inputImage", "imageUrl": pngDataURL(result.PNG)}}
	} else {
		text := result.Text
		if text == "" {
			if result.IsError {
				text = "tool failed"
			} else {
				text = "(no output)"
			}
		}
		content = []any{map[string]any{"type": "inputText", "text": text}}
	}
	if err := transport.WriteMessage(map[string]any{
		"id": id,
		"result": map[string]any{
			"contentItems": content,
			"success":      !result.IsError,
		},
	}); err != nil {
		return fmt.Errorf("could not return a tool result to OpenAI Codex")
	}
	return nil
}

func pngDataURL(png []byte) string {
	return "data:image/png;base64," + base64.StdEncoding.EncodeToString(png)
}

func codexError(message string) error {
	message = strings.TrimSpace(message)
	if message == "" {
		return fmt.Errorf("OpenAI Codex reported an error")
	}
	return fmt.Errorf("OpenAI Codex: %s", message)
}
