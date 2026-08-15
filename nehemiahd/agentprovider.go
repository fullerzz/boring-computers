package main

import (
	"context"
	"errors"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

var errAgentStepLimit = errors.New("reached the step limit")

type agentProvider interface {
	Run(context.Context, agentRun) error
}

type agentRun struct {
	Goal       string
	System     string
	Model      string
	Effort     string
	MaxSteps   int
	MaxTokens  int
	WorkingDir string
	InitialPNG []byte
	Tool       agentTool
	Say        func(string)
}

func (run agentRun) say(text string) {
	if run.Say != nil {
		run.Say(text)
	}
}

type agentToolKind string

const (
	agentToolShell    agentToolKind = "shell"
	agentToolComputer agentToolKind = "computer"
)

type agentTool struct {
	Kind          agentToolKind
	Name          string
	Description   string
	InputSchema   map[string]any
	DisplayWidth  int
	DisplayHeight int
	Call          func(context.Context, map[string]any) agentToolResult
}

type agentToolResult struct {
	Text    string
	PNG     []byte
	IsError bool
}

func newAgentProvider(cfg Config) agentProvider {
	if cfg.NehemiahMode {
		return nil
	}
	provider := strings.ToLower(strings.TrimSpace(cfg.AgentProvider))
	if provider == "" {
		provider = "auto"
	}
	if provider == "auto" {
		switch {
		case cfg.AnthropicKey != "":
			provider = "anthropic"
		case codexDetected(cfg):
			provider = "codex"
		default:
			return nil
		}
	}

	switch provider {
	case "anthropic":
		if cfg.AnthropicKey == "" {
			return nil
		}
		return newAnthropicProvider(cfg)
	case "codex":
		if !codexEndpointTrusted(cfg) {
			return nil
		}
		return newCodexProvider(cfg)
	default:
		return nil
	}
}

// codexDetected checks only local metadata. The Codex CLI owns authentication;
// nehemiahd never reads or copies the subscription credential.
func codexDetected(cfg Config) bool {
	if cfg.CodexBin == "" || cfg.CodexHome == "" || cfg.CodexWorkDir == "" || cfg.CodexUser == "" {
		return false
	}
	bin := cfg.CodexBin
	if !filepath.IsAbs(bin) {
		var err error
		bin, err = exec.LookPath(bin)
		if err != nil {
			return false
		}
	}
	if info, err := os.Stat(bin); err != nil || info.IsDir() || info.Mode().Perm()&0o111 == 0 {
		return false
	}
	if info, err := os.Stat(cfg.CodexWorkDir); err != nil || !info.IsDir() {
		return false
	}
	info, err := os.Stat(filepath.Join(cfg.CodexHome, "auth.json"))
	return err == nil && !info.IsDir()
}

// Subscription-backed agents need either API authentication or a loopback-only
// listener. This protects self-hosted subscriptions if setup is bypassed.
func codexEndpointTrusted(cfg Config) bool {
	if cfg.Token != "" {
		return true
	}
	host, _, err := net.SplitHostPort(cfg.Addr)
	if err != nil {
		return false
	}
	host = strings.Trim(host, "[]")
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}
