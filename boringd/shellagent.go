package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// The terminal agent drives a shell to accomplish a natural-language goal. It
// types real commands into the guest's serial console (so a user watching the
// terminal sees the AI work) and reads their output back by watching for the
// shell prompt. Narration streams to the browser over the same JSON protocol as
// the computer-use agent (say / action / done / error).

const shellAgentSystem = `You build and run things in a Linux computer to accomplish the user's goal. This is a LIVE demo on a public website — a real person is watching the terminal as you type.

The computer has python3, pip, node, npm, git, curl and full internet access; you run as root. Use the run_command tool to run ONE command at a time; you get its combined output back.

Before each command, write ONE short, friendly, first-person sentence about what you're doing (e.g. "Writing the server file now." or "Installing express."). One sentence — don't over-explain.

Write each file in ONE command — the whole file in a single cat > file <<'EOF' … EOF heredoc (or one printf). Do NOT append line-by-line; it wastes your limited steps. Keep commands non-interactive (-y, --quiet) and NEVER block the terminal — run servers in the BACKGROUND with & .

If the goal is a web app, game, site, or server: build it as a self-contained page when possible, START a server in the BACKGROUND bound to 0.0.0.0 on a port (python3 may be absent — a tiny node http server is the safe choice, e.g. node -e 'require("http").createServer((q,r)=>{r.end(require("fs").readFileSync("index.html"))}).listen(8000,"0.0.0.0")' & — or python3 -m http.server 8000 --bind 0.0.0.0 & if python3 exists), then curl localhost:<port> to confirm it responds. As SOON as it responds, output a line with exactly PORT=<the port> on its own — that immediately gives the user a live, playable link. Do this before any final summary.

You have a limited number of steps — be efficient. When done, reply with one sentence starting with "Done:" and stop calling tools.`

const agentPrompt = "@> " // unique PS1 so output capture works on any shell
const maxShellAgentCommandBytes = 64 << 10

var ansiRe = regexp.MustCompile(`\x1b\[[0-9;?]*[a-zA-Z]|\x1b\][^\x07]*\x07|\r`)
var promptRe = regexp.MustCompile(regexp.QuoteMeta(agentPrompt))
var portRe = regexp.MustCompile(`PORT=(\d{2,5})`)

func stripANSI(s string) string { return ansiRe.ReplaceAllString(s, "") }

func (s *Server) runShellAgent(w http.ResponseWriter, r *http.Request) {
	if !s.authorized(r) {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "unauthorized"})
		return
	}
	id := r.PathValue("id")
	goal := strings.TrimSpace(r.URL.Query().Get("goal"))
	if goal == "" {
		goal = "Print a friendly greeting and today's date."
	}
	if len(goal) > 400 {
		goal = goal[:400]
	}

	console, consoleLock, ok := s.mgr.ConsoleLock(id)
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "not found"})
		return
	}
	// Exclusive console access for the whole run — a concurrent /exec would
	// garble the serial line (and vice versa).
	if !consoleLock.TryLock() {
		writeJSON(w, http.StatusConflict, map[string]any{"error": "machine console is busy (an exec or another agent is running)"})
		return
	}
	defer consoleLock.Unlock()

	guard := s.setupAgentGuard(w, r)
	if guard == nil {
		return
	}
	defer guard.close()

	_, sub := console.Subscribe()
	defer console.Unsubscribe(sub)

	// Set a unique prompt so output capture works on any shell (desktop dash
	// prints "# ", Alpine prints "boring:~#").
	if _, err := console.Write([]byte("PS1='" + agentPrompt + "'\n")); err != nil {
		guard.send("error", "the terminal is no longer available")
		return
	}
	time.Sleep(300 * time.Millisecond)

	guard.send("say", "On it — let me get to work in the terminal.")
	// Keep the machine alive while the model reasons and before every command.
	s.mgr.ExtendIfExpiring(id, 2*time.Minute)
	runErr := s.agent.Run(guard.ctx, agentRun{
		Goal:       goal,
		System:     shellAgentSystem,
		Model:      s.cfg.AgentModel,
		Effort:     "low",
		MaxSteps:   s.cfg.AgentMaxSteps,
		MaxTokens:  4096,
		WorkingDir: s.cfg.CodexWorkDir,
		Tool: agentTool{
			Kind:        agentToolShell,
			Name:        "run_command",
			Description: "Run one shell command in the Linux terminal and get its combined stdout/stderr back.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{"command": map[string]any{
					"type":        "string",
					"description": "the shell command to run",
					"maxLength":   maxShellAgentCommandBytes,
				}},
				"required":             []string{"command"},
				"additionalProperties": false,
			},
			Call: func(ctx context.Context, input map[string]any) agentToolResult {
				if err := ctx.Err(); err != nil {
					return agentToolResult{Text: err.Error(), IsError: true}
				}
				cmd, _ := input["command"].(string)
				cmd = strings.TrimSpace(cmd)
				if cmd == "" {
					return agentToolResult{Text: "(empty command)", IsError: true}
				}
				if len(cmd) > maxShellAgentCommandBytes {
					return agentToolResult{Text: "command is too large", IsError: true}
				}
				guard.send("action", "$ "+cmd)
				s.mgr.ExtendIfExpiring(id, 2*time.Minute)
				return agentToolResult{Text: runGuestCommand(ctx, console, sub, cmd, 30*time.Second)}
			},
		},
		Say: func(text string) {
			guard.send("say", text)
			if match := portRe.FindStringSubmatch(text); match != nil {
				if port, _ := strconv.Atoi(match[1]); port > 0 && port < 65536 {
					guard.send("preview", match[1])
				}
			}
		},
	})
	if runErr == nil {
		guard.send("done", "")
	} else if errors.Is(runErr, errAgentStepLimit) {
		guard.send("done", errAgentStepLimit.Error())
	} else if !errors.Is(runErr, context.Canceled) {
		guard.send("error", runErr.Error())
	}
}

// writeConsoleChunked writes to the guest serial in small pieces with brief
// pauses so the guest tty input buffer keeps up (a large single write overflows
// it and garbles the command).
func writeConsoleChunked(ctx context.Context, console *Console, s string) error {
	const chunk = 128
	b := []byte(s)
	for i := 0; i < len(b); i += chunk {
		if err := ctx.Err(); err != nil {
			return err
		}
		end := i + chunk
		if end > len(b) {
			end = len(b)
		}
		if _, err := console.Write(b[i:end]); err != nil {
			return err
		}
		if end < len(b) {
			timer := time.NewTimer(15 * time.Millisecond)
			select {
			case <-ctx.Done():
				if !timer.Stop() {
					select {
					case <-timer.C:
					default:
					}
				}
				return ctx.Err()
			case <-timer.C:
			}
		}
	}
	return nil
}

func interruptGuestCommand(console *Console) {
	_, _ = console.Write([]byte{0x03})
}

// runGuestCommand types a command into the guest console and returns its output,
// captured by watching for the shell prompt to reappear.
func runGuestCommand(ctx context.Context, console *Console, sub *consoleSub, cmd string, timeout time.Duration) string {
	// Drain anything buffered so we only read this command's output.
	for {
		select {
		case <-sub.ch:
			continue
		default:
		}
		break
	}
	// Write in small chunks with brief pauses: the guest tty input buffer
	// overflows on a large single write (garbling big commands), which makes the
	// agent fall back to many tiny appends and burn its step budget. Chunking lets
	// it write a whole file in one command.
	if err := writeConsoleChunked(ctx, console, cmd+"\n"); err != nil {
		if ctx.Err() != nil {
			interruptGuestCommand(console)
			return finalizeOutput("", cmd) + "\n[canceled]"
		}
		return "[the terminal is gone]"
	}
	var buf bytes.Buffer
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	for {
		select {
		case <-ctx.Done():
			interruptGuestCommand(console)
			return finalizeOutput(buf.String(), cmd) + "\n[canceled]"
		case chunk, ok := <-sub.ch:
			if !ok {
				return finalizeOutput(buf.String(), cmd)
			}
			buf.Write(chunk)
			// The prompt reappears once the command finishes.
			if promptRe.MatchString(stripANSI(buf.String())) {
				// Small grace period for any trailing bytes.
				time.Sleep(60 * time.Millisecond)
				for {
					select {
					case c2, ok2 := <-sub.ch:
						if ok2 {
							buf.Write(c2)
							continue
						}
					default:
					}
					break
				}
				return finalizeOutput(buf.String(), cmd)
			}
		case <-deadline.C:
			interruptGuestCommand(console)
			return finalizeOutput(buf.String(), cmd) + "\n[still running — moved on]"
		}
	}
}

// finalizeOutput strips the echoed command line and the trailing prompt, leaving
// just the command's output (capped so a huge dump doesn't blow the context).
func finalizeOutput(raw, cmd string) string {
	s := stripANSI(raw)
	// Drop the trailing prompt line.
	if loc := promptRe.FindStringIndex(s); loc != nil {
		s = s[:loc[0]]
	}
	// Drop the first line if it's the echoed command.
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		first := strings.TrimSpace(s[:i])
		if first == strings.TrimSpace(cmd) || strings.HasSuffix(first, cmd) {
			s = s[i+1:]
		}
	}
	s = strings.Trim(s, "\r\n")
	if len(s) > 6000 {
		s = s[:6000] + "\n…(truncated)"
	}
	if s == "" {
		return "(no output)"
	}
	return s
}

func userTextMessage(text string) json.RawMessage {
	b, _ := json.Marshal(map[string]any{"role": "user", "content": text})
	return b
}

func textToolResult(id, content string, isErr bool) json.RawMessage {
	m := map[string]any{"type": "tool_result", "tool_use_id": id, "content": content}
	if isErr {
		m["is_error"] = true
	}
	b, _ := json.Marshal(m)
	return b
}
