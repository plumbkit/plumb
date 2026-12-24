package testkit

import (
	"io"
	"os"
	"testing"

	tea "charm.land/bubbletea/v2"
)

// CaptureStdout returns what fn prints to os.Stdout.
func CaptureStdout(t *testing.T, fn func()) string {
	t.Helper()

	orig := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("Pipe: %v", err)
	}
	os.Stdout = w
	defer func() {
		os.Stdout = orig
	}()

	// Drained CONCURRENTLY with fn, not after it. A pipe holds ~64 KiB before the
	// writer blocks, so reading only once fn returns deadlocks the moment the
	// captured command prints more than that — the test hangs until the package
	// timeout and reports as "test timed out", naming no cause. `config show`
	// crosses that threshold on a full config.
	done := make(chan []byte, 1)
	go func() {
		out, _ := io.ReadAll(r)
		done <- out
	}()

	fn()

	if err := w.Close(); err != nil {
		t.Fatalf("closing stdout pipe: %v", err)
	}
	return string(<-done)
}

// KeyPress is the message Bubble Tea sends for a key: "enter", "up" or a character.
func KeyPress(s string) tea.KeyPressMsg {
	if s == "enter" {
		return tea.KeyPressMsg(tea.Key{Code: tea.KeyEnter})
	}
	if s == "up" {
		return tea.KeyPressMsg(tea.Key{Code: tea.KeyUp})
	}
	return tea.KeyPressMsg(tea.Key{Text: s, Code: []rune(s)[0]})
}
