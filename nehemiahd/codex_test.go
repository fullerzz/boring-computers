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

	"github.com/gorilla/websocket"
)

type scriptedCodexTransport struct {
	reads  []json.RawMessage
	writes []map[string]any
}

func (t *scriptedCodexTransport) ReadMessage() (json.RawMessage, error) {
	if len(t.reads) == 0 {
		return nil, io.EOF
	}
	message := t.reads[0]
	t.reads = t.reads[1:]
	return message, nil
}

func (t *scriptedCodexTransport) WriteMessage(value any) error {
	data, err := json.Marshal(value)
	if err != nil {
		return err
	}
	var message map[string]any
	if err := json.Unmarshal(data, &message); err != nil {
		return err
	}
	t.writes = append(t.writes, message)
	return nil
}

func (*scriptedCodexTransport) Close() error { return nil }

type blockingCodexTransport struct{ ctx context.Context }

func (transport *blockingCodexTransport) ReadMessage() (json.RawMessage, error) {
	<-transport.ctx.Done()
	return nil, transport.ctx.Err()
}

func (*blockingCodexTransport) WriteMessage(any) error { return nil }
func (*blockingCodexTransport) Close() error           { return nil }

type codexNopWriteCloser struct{ io.Writer }

func (codexNopWriteCloser) Close() error { return nil }

type repeatedByteReader struct{ remaining int }

func (reader *repeatedByteReader) Read(buffer []byte) (int, error) {
	if reader.remaining == 0 {
		return 0, io.EOF
	}
	count := min(len(buffer), reader.remaining)
	for index := range buffer[:count] {
		buffer[index] = 'x'
	}
	reader.remaining -= count
	return count, nil
}

type stubAgentProvider struct {
	run func(context.Context, agentRun) error
}

func (provider stubAgentProvider) Run(ctx context.Context, run agentRun) error {
	return provider.run(ctx, run)
}

func TestRunCodexSessionExecutesDynamicToolAndNarrates(t *testing.T) {
	transport := &scriptedCodexTransport{reads: []json.RawMessage{
		json.RawMessage(`{"id":1,"result":{}}`),
		json.RawMessage(`{"id":2,"result":{"thread":{"id":"thread-1"}}}`),
		json.RawMessage(`{"id":3,"result":{"turn":{"id":"turn-1"}}}`),
		json.RawMessage(`{"id":60,"method":"item/tool/call","params":{"tool":"run_command","arguments":{"command":"date"}}}`),
		json.RawMessage(`{"method":"item/completed","params":{"item":{"type":"agentMessage","text":"Done: Saturday."}}}`),
		json.RawMessage(`{"method":"turn/completed","params":{"turn":{"status":"completed"}}}`),
	}}

	var command string
	var narration string
	err := runCodexSession(context.Background(), transport, agentRun{
		Goal:       "print the date",
		System:     "Use the terminal.",
		Effort:     "low",
		MaxSteps:   2,
		WorkingDir: "/tmp/codex-work",
		Tool: agentTool{
			Name:        "run_command",
			Description: "Run one command.",
			InputSchema: map[string]any{
				"type":       "object",
				"properties": map[string]any{"command": map[string]any{"type": "string"}},
				"required":   []string{"command"},
			},
			Call: func(_ context.Context, input map[string]any) agentToolResult {
				command, _ = input["command"].(string)
				return agentToolResult{Text: "Sat Aug 15"}
			},
		},
		Say: func(text string) { narration = text },
	})
	if err != nil {
		t.Fatalf("runCodexSession() error = %v", err)
	}
	if command != "date" || narration != "Done: Saturday." {
		t.Fatalf("command/narration = %q/%q", command, narration)
	}
	if len(transport.writes) != 5 {
		t.Fatalf("writes = %d, want 5", len(transport.writes))
	}
	thread := transport.writes[2]["params"].(map[string]any)
	if thread["approvalPolicy"] != "never" || thread["sandbox"] != "read-only" || thread["ephemeral"] != true {
		t.Fatalf("unsafe thread params: %#v", thread)
	}
	if environments, ok := thread["environments"].([]any); !ok || len(environments) != 0 {
		t.Fatalf("thread environments = %#v, want empty", thread["environments"])
	}
	result := transport.writes[4]["result"].(map[string]any)
	if result["success"] != true {
		t.Fatalf("tool result = %#v", result)
	}
}

func TestRunCodexSessionReturnsComputerScreenshot(t *testing.T) {
	transport := &scriptedCodexTransport{reads: []json.RawMessage{
		json.RawMessage(`{"id":1,"result":{}}`),
		json.RawMessage(`{"id":2,"result":{"thread":{"id":"thread-2"}}}`),
		json.RawMessage(`{"id":3,"result":{"turn":{"id":"turn-2"}}}`),
		json.RawMessage(`{"id":70,"method":"item/tool/call","params":{"tool":"computer","arguments":{"action":"screenshot"}}}`),
		json.RawMessage(`{"method":"turn/completed","params":{"turn":{"status":"completed"}}}`),
	}}

	err := runCodexSession(context.Background(), transport, agentRun{
		Goal:       "inspect the screen",
		System:     "Use the computer.",
		Model:      "gpt-5.4",
		Effort:     "medium",
		MaxSteps:   2,
		WorkingDir: "/tmp/codex-work",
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
	thread := transport.writes[2]["params"].(map[string]any)
	if thread["model"] != "gpt-5.4" {
		t.Fatalf("thread model = %v", thread["model"])
	}
	input := transport.writes[3]["params"].(map[string]any)["input"].([]any)
	if len(input) != 2 || !strings.HasPrefix(input[1].(map[string]any)["url"].(string), "data:image/png;base64,") {
		t.Fatalf("turn input = %#v", input)
	}
	result := transport.writes[4]["result"].(map[string]any)
	items := result["contentItems"].([]any)
	if items[0].(map[string]any)["type"] != "inputImage" {
		t.Fatalf("computer tool result = %#v", result)
	}
}

func TestRunCodexSessionEnforcesToolStepCap(t *testing.T) {
	transport := &scriptedCodexTransport{reads: []json.RawMessage{
		json.RawMessage(`{"id":1,"result":{}}`),
		json.RawMessage(`{"id":2,"result":{"thread":{"id":"thread-3"}}}`),
		json.RawMessage(`{"id":3,"result":{"turn":{"id":"turn-3"}}}`),
		json.RawMessage(`{"id":80,"method":"item/tool/call","params":{"tool":"run_command","arguments":{"command":"one"}}}`),
		json.RawMessage(`{"id":81,"method":"item/tool/call","params":{"tool":"run_command","arguments":{"command":"two"}}}`),
	}}
	var calls int
	err := runCodexSession(context.Background(), transport, agentRun{
		Goal:       "do two things",
		MaxSteps:   1,
		WorkingDir: "/tmp/codex-work",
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
	result := transport.writes[len(transport.writes)-1]["result"].(map[string]any)
	if result["success"] != false {
		t.Fatalf("step-limit response = %#v", result)
	}
}

func TestCodexProviderTimesOutStalledSessionAndReleasesLock(t *testing.T) {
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
	go func() { done <- provider.Run(context.Background(), agentRun{}) }()
	select {
	case err := <-done:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("Run() error = %v, want context.DeadlineExceeded", err)
		}
	case <-time.After(time.Second):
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

func TestJSONLTransportBoundsMessages(t *testing.T) {
	want := strings.Repeat("x", 2<<20)
	line := `{"text":"` + want + `"}` + "\n"
	transport := newJSONLTransport(io.NopCloser(strings.NewReader(line)), codexNopWriteCloser{Writer: io.Discard})
	message, err := transport.ReadMessage()
	if err != nil || !strings.Contains(string(message), want) {
		t.Fatalf("large valid message bytes=%d error=%v", len(message), err)
	}

	reader := &repeatedByteReader{remaining: maxCodexMessageBytes + 2*(64<<10)}
	transport = newJSONLTransport(io.NopCloser(reader), codexNopWriteCloser{Writer: io.Discard})
	_, err = transport.ReadMessage()
	if err == nil || !strings.Contains(err.Error(), "exceeds") || reader.remaining == 0 {
		t.Fatalf("oversized message error=%v remaining=%d", err, reader.remaining)
	}
}

func TestCodexProviderRequiresAuthOnPublicListener(t *testing.T) {
	if provider := newAgentProvider(Config{AgentProvider: "codex", Addr: "0.0.0.0:8080"}); provider != nil {
		t.Fatal("public unauthenticated Codex provider should be unavailable")
	}
	for _, address := range []string{"127.0.0.1:8080", "localhost:8080", "[::1]:8080"} {
		if provider := newAgentProvider(Config{AgentProvider: "codex", Addr: address}); provider == nil {
			t.Errorf("loopback Codex provider at %q should be available", address)
		}
	}
	if provider := newAgentProvider(Config{AgentProvider: "codex", Addr: "0.0.0.0:8080", Token: "secret"}); provider == nil {
		t.Fatal("authenticated public Codex provider should be available")
	}
}

func TestCodexDisablesAmbientCapabilities(t *testing.T) {
	joined := strings.Join(codexArgs(), " ")
	for _, required := range []string{
		"--strict-config", "--disable apps", "--disable plugins", "--disable multi_agent",
		"--disable browser_use", "--disable computer_use", "--disable image_generation",
		`-c web_search="disabled"`, "-c mcp_servers={}", "app-server --stdio",
	} {
		if !strings.Contains(joined, required) {
			t.Errorf("Codex args %q do not contain %q", joined, required)
		}
	}
	for _, key := range []string{
		"include_environment_context", "include_permissions_instructions",
		"include_apps_instructions", "include_collaboration_mode_instructions",
	} {
		if value, ok := codexSafetyConfig()[key]; !ok || value != false {
			t.Errorf("safety config %q = %#v, want false", key, value)
		}
	}
}

func TestAgentProviderSelectionIsLocalOnly(t *testing.T) {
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

	local := Config{
		AgentProvider: "auto",
		Addr:          "127.0.0.1:8080",
		CodexBin:      bin,
		CodexHome:     home,
		CodexWorkDir:  filepath.Join(root, "work"),
		CodexUser:     "externally-provisioned-user",
	}
	if provider := newAgentProvider(local); provider != nil {
		t.Fatalf("auto provider without a work directory = %T, want unavailable", provider)
	}
	if err := os.Mkdir(local.CodexWorkDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, ok := newAgentProvider(local).(*codexProvider); !ok {
		t.Fatal("auto provider did not select a ready Codex installation")
	}
	local.AnthropicKey = "anthropic-key"
	if _, ok := newAgentProvider(local).(*anthropicProvider); !ok {
		t.Fatal("auto provider did not prefer configured Anthropic")
	}
	local.NehemiahMode = true
	if provider := newAgentProvider(local); provider != nil {
		t.Fatalf("managed mode provider = %T, want unavailable", provider)
	}
}

func TestLoadConfigCodexDefaultsAndOptionalModel(t *testing.T) {
	t.Setenv("NEHEMIAH_AGENT_PROVIDER", "codex")
	t.Setenv("NEHEMIAH_AGENT_MODEL", "")
	t.Setenv("BORING_AGENT_MODEL", "")
	t.Setenv("NEHEMIAH_CODEX_BIN", "")
	t.Setenv("NEHEMIAH_CODEX_HOME", "")
	t.Setenv("NEHEMIAH_CODEX_WORKDIR", "")
	t.Setenv("NEHEMIAH_CODEX_USER", "")

	cfg := LoadConfig()
	if cfg.AgentProvider != "codex" || cfg.AgentModel != "" {
		t.Fatalf("provider/model = %q/%q, want codex with no forced model", cfg.AgentProvider, cfg.AgentModel)
	}
	if cfg.CodexBin != "/usr/local/bin/codex" || cfg.CodexHome != "/var/lib/nehemiahd/codex" || cfg.CodexWorkDir != "/var/lib/nehemiahd/codex-work" || cfg.CodexUser != "nehemiah-codex" {
		t.Fatalf("Codex defaults = bin %q, home %q, workdir %q, user %q", cfg.CodexBin, cfg.CodexHome, cfg.CodexWorkDir, cfg.CodexUser)
	}
}

func TestCodexChildEnvironmentDoesNotInheritDaemonSecrets(t *testing.T) {
	t.Setenv("NEHEMIAH_TOKEN", "do-not-copy")
	t.Setenv("NEHEMIAH_S3_SECRET", "do-not-copy")
	environment := codexChildEnv(Config{CodexHome: "/var/lib/nehemiahd/codex"}, "/home/nehemiah-codex")
	joined := strings.Join(environment, "\n")
	if strings.Contains(joined, "do-not-copy") || strings.Contains(joined, "NEHEMIAH_TOKEN") {
		t.Fatalf("Codex child inherited daemon secrets: %q", joined)
	}
	if !strings.Contains(joined, "CODEX_HOME=/var/lib/nehemiahd/codex") || !strings.Contains(joined, "HOME=/home/nehemiah-codex") {
		t.Fatalf("Codex child environment = %q", joined)
	}
}

func TestCallAnthropicAPIContextPreservesCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := callAnthropicAPIContext(ctx, Config{AnthropicKey: "test"}, anthropicRequest{Model: "claude-opus-4-8"})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("callAnthropicAPIContext() error = %v, want context.Canceled", err)
	}
}

func TestAnthropicProviderPreservesShellToolLoop(t *testing.T) {
	var requests []map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(request.Body).Decode(&body); err != nil {
			t.Errorf("decode request: %v", err)
			response.WriteHeader(http.StatusBadRequest)
			return
		}
		requests = append(requests, body)
		response.Header().Set("Content-Type", "application/json")
		if len(requests) == 1 {
			_, _ = io.WriteString(response, `{"content":[{"type":"text","text":"Running the date command."},{"type":"tool_use","id":"tool-1","name":"run_command","input":{"command":"date"}}]}`)
			return
		}
		_, _ = io.WriteString(response, `{"content":[{"type":"text","text":"Done: Saturday."}]}`)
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
				return agentToolResult{Text: "Sat Aug 15"}
			},
		},
		Say: func(text string) { narrations = append(narrations, text) },
	})
	if err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	if len(requests) != 2 || len(commands) != 1 || commands[0] != "date" {
		t.Fatalf("requests=%d commands=%#v", len(requests), commands)
	}
	if len(narrations) != 2 || narrations[1] != "Done: Saturday." {
		t.Fatalf("narrations=%#v", narrations)
	}
}

func TestLocalComputerAgentRunsThroughSelectedProvider(t *testing.T) {
	cfg := internalTestConfig(t)
	id := "m-01020304"
	mgr := NewManager(cfg)
	mgr.machines[id] = &Machine{ID: id, Status: "running", Ready: true, driver: &fcDriver{vsockUDS: startLocalRFBVsock(t)}}
	server := NewServer(cfg, mgr)
	runSeen := make(chan agentRun, 1)
	server.agent = stubAgentProvider{run: func(_ context.Context, run agentRun) error {
		runSeen <- run
		run.say("Done: provider selected.")
		return nil
	}}
	httpServer := httptest.NewServer(server)
	defer httpServer.Close()

	connection, _, err := websocket.DefaultDialer.Dial("ws"+httpServer.URL[len("http"):]+"/v1/machines/"+id+"/agent", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer connection.Close()
	goal := "inspect this desktop"
	if err := connection.WriteJSON(shellAgentStart{Type: "start", Version: 1, Goal: goal}); err != nil {
		t.Fatal(err)
	}
	for {
		var event map[string]any
		if err := connection.ReadJSON(&event); err != nil {
			t.Fatal(err)
		}
		if event["type"] == "error" {
			t.Fatalf("agent event = %#v", event)
		}
		if event["type"] == "done" {
			break
		}
	}

	select {
	case run := <-runSeen:
		if run.Goal != goal || run.Tool.Kind != agentToolComputer || len(run.InitialPNG) == 0 {
			t.Fatalf("provider run = goal %q kind %q png bytes %d", run.Goal, run.Tool.Kind, len(run.InitialPNG))
		}
	case <-time.After(time.Second):
		t.Fatal("computer-agent run did not reach the selected provider")
	}
}
