package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/gorilla/websocket"
)

const agentControlFrameLimit = 64 << 10

// anthropicRequest holds the parameters for a call to the Anthropic Messages API.
type anthropicRequest struct {
	Model      string
	MaxTokens  int
	System     string
	Tools      []any
	Messages   []json.RawMessage
	Effort     string // "low", "medium", "high"; empty omits output_config
	BetaHeader string // non-empty adds the anthropic-beta header
}

type anthropicProvider struct {
	cfg       Config
	endpoint  string
	client    *http.Client
	callModel func(context.Context, anthropicRequest) (*apiResp, error)
}

func newAnthropicProvider(cfg Config) *anthropicProvider {
	return &anthropicProvider{
		cfg:      cfg,
		endpoint: "https://api.anthropic.com/v1/messages",
		client:   &http.Client{Timeout: 120 * time.Second},
	}
}

func (provider *anthropicProvider) Run(ctx context.Context, run agentRun) error {
	if run.Model == "" {
		run.Model = "claude-opus-4-8"
	}
	var tool any
	betaHeader := ""
	if run.Tool.Kind == agentToolComputer {
		tool = map[string]any{
			"type":              "computer_20251124",
			"name":              run.Tool.Name,
			"display_width_px":  run.Tool.DisplayWidth,
			"display_height_px": run.Tool.DisplayHeight,
			"display_number":    0,
		}
		betaHeader = "computer-use-2025-11-24"
	} else {
		tool = map[string]any{
			"name":         run.Tool.Name,
			"description":  run.Tool.Description,
			"input_schema": run.Tool.InputSchema,
		}
	}

	var messages []json.RawMessage
	if len(run.InitialPNG) != 0 {
		messages = []json.RawMessage{userGoalMessage(run.Goal, run.InitialPNG)}
	} else {
		messages = []json.RawMessage{userTextMessage("Your task: " + run.Goal)}
	}

	for step := 0; step < run.MaxSteps; step++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		request := anthropicRequest{
			Model:      run.Model,
			MaxTokens:  run.MaxTokens,
			System:     run.System,
			Tools:      []any{tool},
			Messages:   messages,
			Effort:     run.Effort,
			BetaHeader: betaHeader,
		}
		var response *apiResp
		var err error
		if provider.callModel != nil {
			response, err = provider.callModel(ctx, request)
		} else {
			response, err = provider.call(ctx, request)
		}
		if err != nil {
			return err
		}
		messages = append(messages, assistantMessage(response.Content))

		var results []json.RawMessage
		for _, raw := range response.Content {
			var block blockHead
			if json.Unmarshal(raw, &block) != nil {
				continue
			}
			switch block.Type {
			case "text":
				if text := strings.TrimSpace(block.Text); text != "" {
					run.say(text)
				}
			case "tool_use":
				if err := ctx.Err(); err != nil {
					return err
				}
				if run.Tool.Call == nil {
					return fmt.Errorf("agent tool %q is unavailable", run.Tool.Name)
				}
				result := run.Tool.Call(ctx, block.Input)
				if len(result.PNG) != 0 && !result.IsError {
					results = append(results, toolResult(block.ID, result.PNG, ""))
				} else {
					results = append(results, textToolResult(block.ID, result.Text, result.IsError))
				}
			}
		}
		if len(results) == 0 {
			return nil
		}
		messages = append(messages, userToolResults(results))
	}
	return errAgentStepLimit
}

func (provider *anthropicProvider) call(ctx context.Context, req anthropicRequest) (*apiResp, error) {
	body := map[string]any{
		"model":      req.Model,
		"max_tokens": req.MaxTokens,
		"system":     req.System,
		"tools":      req.Tools,
		"messages":   req.Messages,
	}
	if req.Effort != "" {
		body["output_config"] = map[string]any{"effort": req.Effort}
	}
	data, _ := json.Marshal(body)
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, provider.endpoint, bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	request.Header.Set("content-type", "application/json")
	request.Header.Set("x-api-key", provider.cfg.AnthropicKey)
	request.Header.Set("anthropic-version", "2023-06-01")
	if req.BetaHeader != "" {
		request.Header.Set("anthropic-beta", req.BetaHeader)
	}
	response, err := provider.client.Do(request)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("the AI is unreachable right now")
	}
	defer response.Body.Close()
	responseData, _ := io.ReadAll(io.LimitReader(response.Body, 1<<20))
	if response.StatusCode != http.StatusOK {
		var apiError struct {
			Error struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		_ = json.Unmarshal(responseData, &apiError)
		if apiError.Error.Message != "" {
			return nil, fmt.Errorf("model error: %s", apiError.Error.Message)
		}
		return nil, fmt.Errorf("model http %d", response.StatusCode)
	}
	var output apiResp
	if err := json.Unmarshal(responseData, &output); err != nil {
		return nil, fmt.Errorf("bad model response")
	}
	return &output, nil
}

// callAnthropicAPI posts a request to the Anthropic Messages API and returns
// the parsed response. Both the computer-use agent and the shell agent use this.
func callAnthropicAPI(cfg Config, req anthropicRequest) (*apiResp, error) {
	return callAnthropicAPIContext(context.Background(), cfg, req)
}

func callAnthropicAPIContext(ctx context.Context, cfg Config, req anthropicRequest) (*apiResp, error) {
	return newAnthropicProvider(cfg).call(ctx, req)
}

// agentGuard holds the shared boilerplate that both the computer-use agent and
// the shell agent check before entering their main loops.
type agentGuard struct {
	conn          *websocket.Conn
	send          func(typ, text string)
	stopped       func() bool
	stop          chan struct{}
	keepaliveStop func()
	ctx           context.Context
	cancel        context.CancelFunc
	provider      agentProvider
}

// setupAgentGuard validates auth, budget and concurrency, upgrades the WebSocket,
// and wires up a stop-detection goroutine. Returns nil if any precondition fails
// (an error response has already been written).
func (s *Server) setupAgentGuard(w http.ResponseWriter, r *http.Request) *agentGuard {
	conn, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		return nil
	}
	conn.SetReadLimit(agentControlFrameLimit)
	stopKeepalive := startWebSocketKeepalive(conn)
	send := func(typ, text string) {
		_ = conn.WriteJSON(map[string]string{"type": typ, "text": text})
	}

	provider := s.agent
	if provider == nil {
		send("error", "the agent isn't configured on this server")
		stopKeepalive()
		conn.Close()
		return nil
	}
	if n := agentRunsAdd(1); int(n) > s.cfg.AgentMaxConcurrent {
		agentRunsAdd(-1)
		send("error", "too many agents are running right now — try again in a moment")
		stopKeepalive()
		conn.Close()
		return nil
	}
	if !s.agentBudget.allow() {
		agentRunsAdd(-1)
		send("error", "the daily AI limit has been reached — please try again tomorrow")
		stopKeepalive()
		conn.Close()
		return nil
	}

	stop := make(chan struct{})
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		for {
			if _, _, err := conn.ReadMessage(); err != nil {
				cancel()
				close(stop)
				return
			}
		}
	}()
	stopped := func() bool {
		select {
		case <-ctx.Done():
			return true
		default:
			return false
		}
	}

	return &agentGuard{
		conn: conn, send: send, stopped: stopped, stop: stop, keepaliveStop: stopKeepalive, ctx: ctx, cancel: cancel, provider: provider,
	}
}

// close releases the concurrency slot and closes the WebSocket.
func (g *agentGuard) close() {
	if g.cancel != nil {
		g.cancel()
	}
	agentRunsAdd(-1)
	g.keepaliveStop()
	g.conn.Close()
}
