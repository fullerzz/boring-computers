package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"time"
)

type nopWriteCloser struct{ io.Writer }

func (nopWriteCloser) Close() error { return nil }

func TestRunGuestCommandHonorsContext(t *testing.T) {
	var written bytes.Buffer
	console := newConsole(nopWriteCloser{Writer: &written})
	_, subscription := console.Subscribe()
	defer console.Unsubscribe(subscription)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	start := time.Now()
	output := runGuestCommand(ctx, console, subscription, "sleep 30", 30*time.Second)
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("runGuestCommand took %v after cancellation", elapsed)
	}
	if !strings.Contains(output, "canceled") {
		t.Fatalf("output = %q, want cancellation marker", output)
	}
	if !bytes.Equal(written.Bytes(), []byte{0x03}) {
		t.Fatalf("console bytes = %v, want Ctrl-C", written.Bytes())
	}
}

func TestWriteConsoleChunkedHonorsContext(t *testing.T) {
	console := newConsole(nopWriteCloser{Writer: io.Discard})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	err := writeConsoleChunked(ctx, console, strings.Repeat("x", shellAgentCommandLimit))
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("writeConsoleChunked error = %v, want context.Canceled", err)
	}
}
