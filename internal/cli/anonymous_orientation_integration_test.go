//go:build integration

package cli

import (
	"path/filepath"
	"strings"
	"testing"
)

// TestAnonymousSessionStartOnASharedConnectionSeesNoProject: a session_start
// with no identity on a connection two conversations share cannot be attributed
// to either, so it is refused with the remedy (identify yourself) and is shown
// nothing of the project the connection is pinned to: not its path, not its name.
// That holds for a bare orientation and for a re-pin the daemon refuses. The
// controls: each identified conversation is oriented on its own project, and an
// anonymous call before the connection is shared is oriented as before.
func TestAnonymousSessionStartOnASharedConnectionSeesNoProject(t *testing.T) {
	c := newStampedConn(t)
	wsA, wsB, wsC := auditProject(t), auditProject(t), auditProject(t)
	if text, isErr := c.call(t, "conv-a", "session_start", map[string]any{"workspace": wsA, "session_id": "conv-a"}); isErr {
		t.Fatalf("setup: conv-a: %s", text)
	}
	if text, isErr := c.call(t, "", "session_start", map[string]any{}); isErr || !strings.Contains(text, wsA) {
		t.Errorf("control: before the connection is shared an anonymous session_start is oriented on %s (isError=%v):\n%s", wsA, isErr, text)
	}
	if text, isErr := c.call(t, "conv-b", "session_start", map[string]any{"workspace": wsB, "session_id": "conv-b"}); isErr {
		t.Fatalf("setup: conv-b: %s", text)
	}

	leaks := func(text string) bool {
		return strings.Contains(text, wsA) || strings.Contains(text, filepath.Base(wsA))
	}
	for name, args := range map[string]map[string]any{
		"bare orientation": {},
		"unforced re-pin":  {"workspace": wsC},
		"forced re-pin":    {"workspace": wsC, "force": true},
	} {
		text, isErr := c.call(t, "", "session_start", args)
		if !isErr {
			t.Errorf("%s: an anonymous session_start on a shared connection was not refused:\n%s", name, text)
		}
		if leaks(text) {
			t.Errorf("%s: an anonymous session_start was shown conv-a's project %s:\n%s", name, wsA, text)
		}
		if !strings.Contains(text, "session_id") {
			t.Errorf("%s: the refusal does not name the remedy (session_id):\n%s", name, text)
		}
	}
	if got := c.s.workspace(); got != wsA {
		t.Errorf("connection pin = %q after refused anonymous calls, want %q", got, wsA)
	}

	for agent, want := range map[string]string{"conv-a": wsA, "conv-b": wsB} {
		if text, isErr := c.call(t, agent, "session_start", map[string]any{}); isErr || !strings.Contains(text, "# Workspace: "+want) {
			t.Errorf("control: %s is not oriented on its own project %s (isError=%v):\n%s", agent, want, isErr, text)
		}
	}
}
