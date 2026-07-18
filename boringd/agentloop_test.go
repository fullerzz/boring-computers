package main

import (
	"context"
	"errors"
	"net"
	"strings"
	"testing"
	"time"
)

func TestExecuteActionRejectsOversizedText(t *testing.T) {
	_, errText := executeAction(context.Background(), nil, map[string]any{
		"action": "type",
		"text":   strings.Repeat("x", 1025),
	})
	if errText != "text is too large" {
		t.Fatalf("executeAction() error = %q, want text is too large", errText)
	}
}

func TestComputerInputSchemaCapsText(t *testing.T) {
	properties := computerInputSchema()["properties"].(map[string]any)
	textSchema := properties["text"].(map[string]any)
	if got := textSchema["maxLength"]; got != maxComputerTypeRunes {
		t.Fatalf("text maxLength = %v, want %d", got, maxComputerTypeRunes)
	}
}

func TestRFBTypeHonorsCanceledContext(t *testing.T) {
	client, server := net.Pipe()
	defer client.Close()
	defer server.Close()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	start := time.Now()
	err := (&rfbClient{conn: client}).Type(ctx, "x")
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Type() error = %v, want context.Canceled", err)
	}
	if elapsed := time.Since(start); elapsed > 100*time.Millisecond {
		t.Fatalf("Type() took %v after cancellation", elapsed)
	}
}
