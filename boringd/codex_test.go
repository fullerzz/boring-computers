package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type scriptedCodexTransport struct {
	reads  []json.RawMessage
	writes []map[string]any
}

func (t *scriptedCodexTransport) ReadMessage() (json.RawMessage, error) {
	if len(t.reads) == 0 {
		return nil, io.EOF
	}
	msg := t.reads[0]
	t.reads = t.reads[1:]
	return msg, nil
}

func (t *scriptedCodexTransport) WriteMessage(v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	var msg map[string]any
	if err := json.Unmarshal(b, &msg); err != nil {
		return err
	}
	t.writes = append(t.writes, msg)
	return nil
}

func (t *scriptedCodexTransport) Close() error { return nil }

type blockingCodexTransport struct {
	ctx context.Context
}

func (t *blockingCodexTransport) ReadMessage() (json.RawMessage, error) {
	<-t.ctx.Done()
	return nil, t.ctx.Err()
}

func (*blockingCodexTransport) WriteMessage(any) error { return nil }
func (*blockingCodexTransport) Close() error           { return nil }

func rawJSON(s string) json.RawMessage { return json.RawMessage(s) }

func TestRunCodexSessionHandshakeToolTextAndCompletion(t *testing.T) {
	transport := &scriptedCodexTransport{reads: []json.RawMessage{
		rawJSON(`{"id":1,"result":{"serverInfo":{"name":"codex-app-server","version":"0.144.6"}}}`),
		rawJSON(`{"id":2,"result":{"thread":{"id":"thread-1"}}}`),
		rawJSON(`{"id":3,"result":{"turn":{"id":"turn-1"}}}`),
		rawJSON(`{"id":60,"method":"item/tool/call","params":{"threadId":"thread-1","turnId":"turn-1","callId":"call-1","tool":"run_command","arguments":{"command":"date"}}}`),
		rawJSON(`{"method":"item/completed","params":{"item":{"id":"item-1","type":"agentMessage","text":"Done: it is Saturday."}}}`),
		rawJSON(`{"method":"turn/completed","params":{"turn":{"id":"turn-1","status":"completed"}}}`),
	}}

	var calls int
	var narrations []string
	err := runCodexSession(context.Background(), transport, agentRun{
		Goal:       "print today's date",
		System:     "Use the terminal carefully.",
		Effort:     "low",
		MaxSteps:   3,
		MaxTokens:  4096,
		WorkingDir: "/",
		Tool: agentTool{
			Name:        "run_command",
			Description: "Run one command.",
			InputSchema: map[string]any{
				"type":       "object",
				"properties": map[string]any{"command": map[string]any{"type": "string"}},
				"required":   []string{"command"},
			},
			Call: func(_ context.Context, input map[string]any) agentToolResult {
				calls++
				if got := input["command"]; got != "date" {
					t.Fatalf("tool command = %v, want date", got)
				}
				return agentToolResult{Text: "Sat Jul 18"}
			},
		},
		Say: func(text string) { narrations = append(narrations, text) },
	})
	if err != nil {
		t.Fatalf("runCodexSession() error = %v", err)
	}
	if calls != 1 {
		t.Fatalf("tool calls = %d, want 1", calls)
	}
	if len(narrations) != 1 || narrations[0] != "Done: it is Saturday." {
		t.Fatalf("narrations = %#v", narrations)
	}
	if len(transport.writes) != 5 {
		t.Fatalf("writes = %d, want 5: %#v", len(transport.writes), transport.writes)
	}

	initialize := transport.writes[0]
	if initialize["method"] != "initialize" || initialize["id"] != float64(1) {
		t.Fatalf("initialize request = %#v", initialize)
	}
	initParams := initialize["params"].(map[string]any)
	clientInfo := initParams["clientInfo"].(map[string]any)
	if clientInfo["name"] != "boring-computers" || clientInfo["title"] != "Boring Computers" || clientInfo["version"] == "" {
		t.Fatalf("initialize clientInfo = %#v", clientInfo)
	}
	capabilities := initParams["capabilities"].(map[string]any)
	if capabilities["experimentalApi"] != true || capabilities["requestAttestation"] != false {
		t.Fatalf("initialize capabilities = %#v", capabilities)
	}
	if got := transport.writes[1]["method"]; got != "initialized" {
		t.Fatalf("second message method = %v, want initialized", got)
	}

	threadStart := transport.writes[2]
	if threadStart["method"] != "thread/start" {
		t.Fatalf("thread request = %#v", threadStart)
	}
	threadParams := threadStart["params"].(map[string]any)
	if threadParams["ephemeral"] != true || threadParams["sandbox"] != "read-only" || threadParams["approvalPolicy"] != "never" {
		t.Fatalf("thread safety params = %#v", threadParams)
	}
	if _, ok := threadParams["model"]; ok {
		t.Fatalf("thread params unexpectedly force a model: %#v", threadParams)
	}
	if environments, ok := threadParams["environments"].([]any); !ok || len(environments) != 0 {
		t.Fatalf("thread environments = %#v, want empty array", threadParams["environments"])
	}
	tools := threadParams["dynamicTools"].([]any)
	tool := tools[0].(map[string]any)
	if tool["type"] != "function" || tool["name"] != "run_command" {
		t.Fatalf("dynamic tool = %#v", tool)
	}

	turnParams := transport.writes[3]["params"].(map[string]any)
	if turnParams["threadId"] != "thread-1" || turnParams["effort"] != "low" {
		t.Fatalf("turn params = %#v", turnParams)
	}
	input := turnParams["input"].([]any)
	if input[0].(map[string]any)["text"] != "Your task: print today's date" {
		t.Fatalf("turn input = %#v", input)
	}
	if elements, ok := input[0].(map[string]any)["text_elements"].([]any); !ok || len(elements) != 0 {
		t.Fatalf("turn text_elements = %#v, want empty array", input[0].(map[string]any)["text_elements"])
	}

	toolResponse := transport.writes[4]
	if toolResponse["id"] != float64(60) {
		t.Fatalf("tool response = %#v", toolResponse)
	}
	result := toolResponse["result"].(map[string]any)
	if result["success"] != true {
		t.Fatalf("tool response result = %#v", result)
	}
	items := result["contentItems"].([]any)
	if items[0].(map[string]any)["text"] != "Sat Jul 18" {
		t.Fatalf("tool content = %#v", items)
	}
}

func TestRunCodexSessionReturnsComputerScreenshot(t *testing.T) {
	transport := &scriptedCodexTransport{reads: []json.RawMessage{
		rawJSON(`{"id":1,"result":{}}`),
		rawJSON(`{"id":2,"result":{"thread":{"id":"thread-2"}}}`),
		rawJSON(`{"id":3,"result":{"turn":{"id":"turn-2"}}}`),
		rawJSON(`{"id":70,"method":"item/tool/call","params":{"threadId":"thread-2","turnId":"turn-2","callId":"call-2","tool":"computer","arguments":{"action":"screenshot"}}}`),
		rawJSON(`{"method":"turn/completed","params":{"turn":{"id":"turn-2","status":"completed"}}}`),
	}}

	err := runCodexSession(context.Background(), transport, agentRun{
		Goal:       "inspect the screen",
		System:     "Use the computer.",
		Model:      "gpt-5.4",
		Effort:     "medium",
		MaxSteps:   2,
		WorkingDir: "/",
		InitialPNG: []byte("initial-png"),
		Tool: agentTool{
			Name:        "computer",
			Description: "Control the computer.",
			InputSchema: map[string]any{"type": "object"},
			Call: func(context.Context, map[string]any) agentToolResult {
				return agentToolResult{PNG: []byte("next-png")}
			},
		},
	})
	if err != nil {
		t.Fatalf("runCodexSession() error = %v", err)
	}

	threadParams := transport.writes[2]["params"].(map[string]any)
	if threadParams["model"] != "gpt-5.4" {
		t.Fatalf("thread model = %v", threadParams["model"])
	}
	turnInput := transport.writes[3]["params"].(map[string]any)["input"].([]any)
	if len(turnInput) != 2 || !strings.HasPrefix(turnInput[1].(map[string]any)["url"].(string), "data:image/png;base64,") {
		t.Fatalf("turn input = %#v", turnInput)
	}
	toolResult := transport.writes[4]["result"].(map[string]any)
	items := toolResult["contentItems"].([]any)
	if items[0].(map[string]any)["type"] != "inputImage" {
		t.Fatalf("computer tool result = %#v", toolResult)
	}
}

func TestRunCodexSessionEnforcesToolStepCap(t *testing.T) {
	transport := &scriptedCodexTransport{reads: []json.RawMessage{
		rawJSON(`{"id":1,"result":{}}`),
		rawJSON(`{"id":2,"result":{"thread":{"id":"thread-3"}}}`),
		rawJSON(`{"id":3,"result":{"turn":{"id":"turn-3"}}}`),
		rawJSON(`{"id":80,"method":"item/tool/call","params":{"tool":"run_command","arguments":{"command":"one"}}}`),
		rawJSON(`{"id":81,"method":"item/tool/call","params":{"tool":"run_command","arguments":{"command":"two"}}}`),
	}}

	var calls int
	err := runCodexSession(context.Background(), transport, agentRun{
		Goal:       "do two things",
		MaxSteps:   1,
		WorkingDir: "/",
		Tool: agentTool{
			Name:        "run_command",
			Description: "Run one command.",
			InputSchema: map[string]any{"type": "object"},
			Call: func(context.Context, map[string]any) agentToolResult {
				calls++
				return agentToolResult{Text: "ok"}
			},
		},
	})
	if !errors.Is(err, errAgentStepLimit) {
		t.Fatalf("runCodexSession() error = %v, want errAgentStepLimit", err)
	}
	if calls != 1 {
		t.Fatalf("tool calls = %d, want 1", calls)
	}
	last := transport.writes[len(transport.writes)-1]
	result := last["result"].(map[string]any)
	if result["success"] != false {
		t.Fatalf("step-limit response = %#v", result)
	}
}

func TestCodexProviderTimesOutStalledSessionAndReleasesLock(t *testing.T) {
	parent, cancel := context.WithCancel(context.Background())
	defer cancel()
	cleanupCalled := false
	provider := &codexProvider{
		runTimeout: 25 * time.Millisecond,
		start: func(ctx context.Context, _ Config) (codexTransport, func() error, error) {
			return &blockingCodexTransport{ctx: ctx}, func() error {
				cleanupCalled = true
				return nil
			}, nil
		},
	}

	done := make(chan error, 1)
	go func() { done <- provider.Run(parent, agentRun{}) }()

	select {
	case err := <-done:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("Run() error = %v, want context.DeadlineExceeded", err)
		}
	case <-time.After(time.Second):
		cancel()
		<-done
		t.Fatal("Run() did not return after its deadline")
	}
	if !cleanupCalled {
		t.Fatal("Run() did not clean up the timed-out process")
	}
	if !codexRunMu.TryLock() {
		t.Fatal("Run() retained the Codex lock after timing out")
	}
	codexRunMu.Unlock()
}

type nopWriteCloser struct{ io.Writer }

func (nopWriteCloser) Close() error { return nil }

type repeatedByteReader struct {
	remaining int
}

func (r *repeatedByteReader) Read(p []byte) (int, error) {
	if r.remaining == 0 {
		return 0, io.EOF
	}
	n := min(len(p), r.remaining)
	for i := range p[:n] {
		p[i] = 'x'
	}
	r.remaining -= n
	return n, nil
}

func TestJSONLTransportReadsLargeMessage(t *testing.T) {
	want := strings.Repeat("x", 2<<20)
	line := `{"method":"item/completed","params":{"item":{"type":"agentMessage","text":"` + want + `"}}}` + "\n"
	transport := newJSONLTransport(io.NopCloser(strings.NewReader(line)), nopWriteCloser{Writer: io.Discard})
	got, err := transport.ReadMessage()
	if err != nil {
		t.Fatalf("ReadMessage() error = %v", err)
	}
	if !strings.Contains(string(got), want) {
		t.Fatalf("large message was truncated: got %d bytes", len(got))
	}
}

func TestJSONLTransportRejectsOversizedMessageBeforeConsumingStream(t *testing.T) {
	reader := &repeatedByteReader{remaining: maxCodexMessageBytes + 2*(64<<10)}
	transport := newJSONLTransport(io.NopCloser(reader), nopWriteCloser{Writer: io.Discard})

	_, err := transport.ReadMessage()
	if err == nil || !strings.Contains(err.Error(), "exceeds") {
		t.Fatalf("ReadMessage() error = %v, want size-limit error", err)
	}
	if reader.remaining == 0 {
		t.Fatal("ReadMessage() consumed the entire oversized stream before enforcing the limit")
	}
}

func TestCodexProviderRequiresAuthOnPublicListener(t *testing.T) {
	public := Config{AgentProvider: "codex", Addr: "0.0.0.0:8080"}
	if got := newAgentProvider(public); got != nil {
		t.Fatal("public unauthenticated Codex provider should be unavailable")
	}

	for _, addr := range []string{"127.0.0.1:8080", "localhost:8080", "[::1]:8080"} {
		loopback := Config{AgentProvider: "codex", Addr: addr}
		if got := newAgentProvider(loopback); got == nil {
			t.Errorf("loopback Codex provider at %q should be available without an API token", addr)
		}
	}

	authenticated := Config{AgentProvider: "codex", Addr: "0.0.0.0:8080", Token: "secret"}
	if got := newAgentProvider(authenticated); got == nil {
		t.Fatal("authenticated public Codex provider should be available")
	}
}

func TestAutoProviderSelection(t *testing.T) {
	root := t.TempDir()
	bin := filepath.Join(root, "codex")
	if err := os.WriteFile(bin, []byte("fake"), 0o755); err != nil {
		t.Fatal(err)
	}
	home := filepath.Join(root, "home")
	if err := os.Mkdir(home, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "auth.json"), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}

	ready := Config{
		AgentProvider: "auto",
		Addr:          "127.0.0.1:8080",
		CodexBin:      bin,
		CodexHome:     home,
	}
	if _, ok := newAgentProvider(ready).(*codexProvider); !ok {
		t.Fatal("auto provider did not select ready Codex installation")
	}
	ready.AnthropicKey = "anthropic-key"
	if _, ok := newAgentProvider(ready).(*anthropicProvider); !ok {
		t.Fatal("auto provider did not prefer configured Anthropic")
	}
	if got := newAgentProvider(Config{AgentProvider: "auto", Addr: "127.0.0.1:8080"}); got != nil {
		t.Fatalf("auto provider without credentials/install = %T, want unavailable", got)
	}
}

func TestLoadConfigCodexDefaultsAndOptionalModel(t *testing.T) {
	t.Setenv("BORING_AGENT_PROVIDER", "codex")
	t.Setenv("BORING_AGENT_MODEL", "")
	t.Setenv("BORING_CODEX_BIN", "")
	t.Setenv("BORING_CODEX_HOME", "")
	t.Setenv("BORING_CODEX_WORKDIR", "")
	t.Setenv("BORING_CODEX_USER", "")

	cfg := LoadConfig()
	if cfg.AgentProvider != "codex" {
		t.Fatalf("AgentProvider = %q", cfg.AgentProvider)
	}
	if cfg.AgentModel != "" {
		t.Fatalf("Codex AgentModel = %q, want blank default", cfg.AgentModel)
	}
	if cfg.CodexBin != "/usr/local/bin/codex" || cfg.CodexHome != "/var/lib/boring/codex" || cfg.CodexWorkDir != "/var/lib/boring/codex-work" || cfg.CodexUser != "boring-codex" {
		t.Fatalf("Codex defaults = bin %q, home %q, workdir %q, user %q", cfg.CodexBin, cfg.CodexHome, cfg.CodexWorkDir, cfg.CodexUser)
	}
}

func TestCodexProcessDisablesAmbientCapabilities(t *testing.T) {
	joined := strings.Join(codexArgs(), " ")
	for _, want := range []string{
		"--strict-config",
		"--disable apps",
		"--disable plugins",
		"--disable multi_agent",
		"--disable browser_use",
		"--disable browser_use_external",
		"--disable browser_use_full_cdp_access",
		"--disable computer_use",
		"--disable image_generation",
		`-c web_search="disabled"`,
		"-c mcp_servers={}",
		"app-server --stdio",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("codex args %q do not contain %q", joined, want)
		}
	}
}

func TestCodexThreadConfigDisablesAmbientInstructions(t *testing.T) {
	config := codexSafetyConfig()
	for _, key := range []string{
		"include_environment_context",
		"include_permissions_instructions",
		"include_apps_instructions",
		"include_collaboration_mode_instructions",
	} {
		if got, ok := config[key]; !ok || got != false {
			t.Errorf("safety config %q = %#v, want false", key, got)
		}
	}
}

func TestAnthropicCallPreservesContextCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	p := &anthropicProvider{
		cfg:      Config{AnthropicKey: "test"},
		endpoint: "http://127.0.0.1:1",
		client:   http.DefaultClient,
	}
	_, err := p.call(ctx, anthropicRequest{Model: "claude-opus-4-8"})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("call() error = %v, want context.Canceled", err)
	}
}

func TestAnthropicProviderPreservesShellToolLoop(t *testing.T) {
	var requests []map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode request: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		requests = append(requests, body)
		w.Header().Set("Content-Type", "application/json")
		if len(requests) == 1 {
			_, _ = io.WriteString(w, `{"content":[{"type":"text","text":"Running the date command."},{"type":"tool_use","id":"tool-1","name":"run_command","input":{"command":"date"}}],"stop_reason":"tool_use"}`)
			return
		}
		_, _ = io.WriteString(w, `{"content":[{"type":"text","text":"Done: Saturday."}],"stop_reason":"end_turn"}`)
	}))
	defer server.Close()

	provider := newAnthropicProvider(Config{AnthropicKey: "anthropic-test-key"})
	provider.endpoint = server.URL
	provider.client = server.Client()
	var commands []string
	var narrations []string
	err := provider.Run(context.Background(), agentRun{
		Goal:      "print the date",
		System:    "Use the terminal.",
		Effort:    "low",
		MaxSteps:  3,
		MaxTokens: 4096,
		Tool: agentTool{
			Kind:        agentToolShell,
			Name:        "run_command",
			Description: "Run one command.",
			InputSchema: map[string]any{
				"type":       "object",
				"properties": map[string]any{"command": map[string]any{"type": "string"}},
				"required":   []string{"command"},
			},
			Call: func(_ context.Context, input map[string]any) agentToolResult {
				commands = append(commands, input["command"].(string))
				return agentToolResult{Text: "Sat Jul 18"}
			},
		},
		Say: func(text string) { narrations = append(narrations, text) },
	})
	if err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	if len(requests) != 2 {
		t.Fatalf("Anthropic requests = %d, want 2", len(requests))
	}
	if requests[0]["model"] != "claude-opus-4-8" {
		t.Fatalf("default model = %v", requests[0]["model"])
	}
	tools := requests[0]["tools"].([]any)
	tool := tools[0].(map[string]any)
	if tool["name"] != "run_command" || tool["input_schema"] == nil {
		t.Fatalf("Anthropic shell tool = %#v", tool)
	}
	if len(commands) != 1 || commands[0] != "date" {
		t.Fatalf("commands = %#v", commands)
	}
	if len(narrations) != 2 || narrations[1] != "Done: Saturday." {
		t.Fatalf("narrations = %#v", narrations)
	}
	secondMessages := requests[1]["messages"].([]any)
	if len(secondMessages) != 3 {
		t.Fatalf("second request messages = %d, want 3", len(secondMessages))
	}
}

func TestCodexChildEnvDoesNotInheritBoringSecrets(t *testing.T) {
	t.Setenv("BORING_S3_SECRET", "do-not-copy")
	t.Setenv("BORING_TOKEN", "do-not-copy")
	env := codexChildEnv(Config{CodexHome: "/var/lib/boring/codex"}, "/home/boring-codex")
	for _, entry := range env {
		if strings.HasPrefix(entry, "BORING_") || strings.Contains(entry, "do-not-copy") {
			t.Fatalf("child inherited a Boring Computers secret: %q", entry)
		}
	}
	joined := strings.Join(env, "\n")
	if !strings.Contains(joined, "CODEX_HOME=/var/lib/boring/codex") || !strings.Contains(joined, "HOME=/home/boring-codex") {
		t.Fatalf("child env = %#v", env)
	}
}
