//go:build integration

package cli

// multiagent_new_conversation_integration_test.go — a NEW top-level conversation
// on a connection another conversation already pinned (Claude desktop runs one
// plumb serve for every Code-tab session).
//
// The new conversation's shard used to be seeded from the CONNECTION's pin, which
// the first conversation had set to its own project. It then silently worked in
// that project: a relative path resolved there, its own session_start naming its
// project was refused as a move to an "unrelated workspace", and an absolute path
// into its own project was refused as "in a different project". It now starts
// unpinned, its path-bearing calls are refused with the remedy, and its first
// explicit session_start lands, exactly as on a fresh connection.

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/plumbkit/plumb/internal/testkit"
	"github.com/plumbkit/plumb/internal/tools"
)

// readFile runs the real read_file tool for agentID, wired the way
// registerAllTools wires it, and returns its output.
func (m *multiAgentConn) readFile(t *testing.T, agentID, path string) (string, error) {
	t.Helper()
	read := tools.NewReadFile(m.s.readTracker).
		WithReadsFor(m.s.readTrackerFor).
		WithBoundary(m.s.readBoundaryGuardFor).
		WithWorkspace(m.s.workspaceFor)
	var out string
	err := m.call(t, agentID, "read_file", map[string]any{"file_path": path}, func(ctx context.Context, raw json.RawMessage) (string, error) {
		var err error
		out, err = read.Execute(ctx, raw)
		return out, err
	})
	return out, err
}

// TestNewConversationOnSharedServeStartsUnpinned is the owner's report: conv-a
// pins project A, then conv-b, a different conversation on the same serve, works
// in project B.
func TestNewConversationOnSharedServeStartsUnpinned(t *testing.T) {
	m := newMultiAgentConn(t)
	wsA, wsB := testkit.TempDir(t), testkit.TempDir(t)
	testkit.GitDir(t, wsA)
	testkit.GitDir(t, wsB)
	const marker = "only-in-project-A"
	if err := os.WriteFile(filepath.Join(wsA, "notes.txt"), []byte(marker+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := m.sessionStart(t, map[string]any{"workspace": wsA, "session_id": "conv-a"}); err != nil {
		t.Fatalf("conv-a session_start: %v", err)
	}
	// conv-a's own calls are stamped, as the identity hook stamps them.
	if out, err := m.readFile(t, "conv-a", "notes.txt"); err != nil || !strings.Contains(out, marker) {
		t.Fatalf("control: conv-a's relative read in its own project: out=%q err=%v", out, err)
	}

	// (i) conv-b's first call, a relative read, must not resolve into A.
	out, err := m.readFile(t, "conv-b", "notes.txt")
	if err == nil || strings.Contains(out, marker) {
		t.Fatalf("conv-b's relative read resolved into conv-a's project: out=%q err=%v", out, err)
	}
	if !strings.Contains(err.Error(), "session_start") {
		t.Errorf("the refusal does not name the remedy (session_start): %v", err)
	}
	// Nor may an absolute path into A: conv-b never chose A.
	if out, err := m.readFile(t, "conv-b", filepath.Join(wsA, "notes.txt")); err == nil || strings.Contains(out, marker) {
		t.Fatalf("conv-b read conv-a's project by absolute path before choosing any: out=%q err=%v", out, err)
	}
	if got := m.s.workspaceFor(agentCtx("conv-b")); got != "" {
		t.Errorf("conv-b resolves against %q before choosing a workspace, want \"\"", got)
	}

	// (ii) conv-b's session_start naming B lands without force.
	if err := m.sessionStart(t, map[string]any{"workspace": wsB, "session_id": "conv-b"}); err != nil {
		t.Fatalf("conv-b's first session_start naming its own project was refused: %v", err)
	}
	if got := m.s.workspaceFor(agentCtx("conv-b")); got != wsB {
		t.Errorf("conv-b resolves against %q after its session_start, want %q", got, wsB)
	}
	if err := m.writeFile(t, "conv-b", filepath.Join(wsB, "b.txt"), "b\n"); err != nil {
		t.Errorf("conv-b cannot write in the project it chose: %v", err)
	}

	// (iii) conv-a is still pinned to A, and so is the connection.
	if got := m.s.workspaceFor(agentCtx("conv-a")); got != wsA {
		t.Errorf("conv-a resolves against %q after conv-b's session_start, want %q", got, wsA)
	}
	if out, err := m.readFile(t, "conv-a", "notes.txt"); err != nil || !strings.Contains(out, marker) {
		t.Errorf("conv-a's relative read after conv-b pinned: out=%q err=%v", out, err)
	}
	if got := m.s.workspace(); got != wsA {
		t.Errorf("connection pin = %q, want %q", got, wsA)
	}
}

// TestNewConversationControls are the controls in both directions.
func TestNewConversationControls(t *testing.T) {
	t.Run("SubagentOfThePinningConversationIsSeeded", func(t *testing.T) {
		m := newMultiAgentConn(t)
		wsA := testkit.TempDir(t)
		testkit.GitDir(t, wsA)
		if err := m.sessionStart(t, map[string]any{"workspace": wsA, "session_id": "conv-a"}); err != nil {
			t.Fatalf("conv-a session_start: %v", err)
		}
		if got := m.s.workspaceFor(agentCtx("conv-a/sub1")); got != wsA {
			t.Errorf("conv-a's subagent resolves against %q, want its conversation's %q", got, wsA)
		}
		if err := m.writeFile(t, "conv-a/sub1", filepath.Join(wsA, "s.txt"), "s\n"); err != nil {
			t.Errorf("conv-a's subagent cannot write in its conversation's project: %v", err)
		}
	})
	t.Run("SubagentOfTheNewConversationFollowsItsFirstPin", func(t *testing.T) {
		m := newMultiAgentConn(t)
		wsA, wsB := testkit.TempDir(t), testkit.TempDir(t)
		testkit.GitDir(t, wsA)
		testkit.GitDir(t, wsB)
		if err := m.sessionStart(t, map[string]any{"workspace": wsA, "session_id": "conv-a"}); err != nil {
			t.Fatalf("conv-a session_start: %v", err)
		}
		// conv-b's subagent makes a call before conv-b has chosen anything.
		if got := m.s.workspaceFor(agentCtx("conv-b/sub1")); got != "" {
			t.Fatalf("conv-b's subagent resolves against %q before its conversation chose, want \"\"", got)
		}
		if err := m.sessionStart(t, map[string]any{"workspace": wsB, "session_id": "conv-b"}); err != nil {
			t.Fatalf("conv-b session_start: %v", err)
		}
		if got := m.s.workspaceFor(agentCtx("conv-b/sub1")); got != wsB {
			t.Errorf("conv-b's subagent resolves against %q after its conversation chose %q", got, wsB)
		}
	})
	t.Run("AnonymousWriteStaysRefused", func(t *testing.T) {
		m := newMultiAgentConn(t)
		wsA, wsB := testkit.TempDir(t), testkit.TempDir(t)
		testkit.GitDir(t, wsA)
		testkit.GitDir(t, wsB)
		if err := m.sessionStart(t, map[string]any{"workspace": wsA, "session_id": "conv-a"}); err != nil {
			t.Fatalf("conv-a session_start: %v", err)
		}
		if err := m.sessionStart(t, map[string]any{"workspace": wsB, "session_id": "conv-b"}); err != nil {
			t.Fatalf("conv-b session_start: %v", err)
		}
		for _, p := range []string{filepath.Join(wsA, "anon.txt"), filepath.Join(wsB, "anon.txt")} {
			if err := m.writeFile(t, "", p, "x\n"); err == nil {
				t.Errorf("an anonymous write to %s on a shared connection was admitted", p)
			}
			if _, err := os.Stat(p); err == nil {
				t.Errorf("an anonymous write landed at %s", p)
			}
		}
	})
	t.Run("NewConversationCannotMoveThePinner", func(t *testing.T) {
		m := newMultiAgentConn(t)
		wsA, wsB, wsC := testkit.TempDir(t), testkit.TempDir(t), testkit.TempDir(t)
		testkit.GitDir(t, wsA)
		testkit.GitDir(t, wsB)
		testkit.GitDir(t, wsC)
		if err := m.sessionStart(t, map[string]any{"workspace": wsA, "session_id": "conv-a"}); err != nil {
			t.Fatalf("conv-a session_start: %v", err)
		}
		if err := m.sessionStart(t, map[string]any{"workspace": wsB, "session_id": "conv-b"}); err != nil {
			t.Fatalf("conv-b session_start: %v", err)
		}
		// conv-b's forced move lands on its own shard only.
		if err := m.sessionStart(t, map[string]any{"workspace": wsC, "session_id": "conv-b", "force": true}); err != nil {
			t.Fatalf("conv-b forced session_start: %v", err)
		}
		if got := m.s.workspaceFor(agentCtx("conv-b")); got != wsC {
			t.Errorf("conv-b resolves against %q, want %q", got, wsC)
		}
		if got := m.s.workspaceFor(agentCtx("conv-a")); got != wsA {
			t.Errorf("conv-b's forced pin dragged conv-a to %q, want %q", got, wsA)
		}
		if got := m.s.workspace(); got != wsA {
			t.Errorf("conv-b's forced pin moved the connection to %q, want %q", got, wsA)
		}
	})
}
