package cli

// conn_stickypin_g5_test.go — the two G5 claims that had no named test: a
// `scope: "connection"` move still needs force, and once a second identity has
// been seen the chooser's own unforced move no longer moves the connection pin
// (its shard's own sticky pin refuses it). Both are assertions about the merged
// sole-agent exemption, so they are pinned here rather than only probed.

import (
	"testing"

	"github.com/plumbkit/plumb/internal/testkit"
)

// TestStickyPin_ConnectionScopeStillNeedsForce: the sole-agent exemption is an
// agent-scope move. A connection-scoped move resets every peer's workspace, read
// tracking and undo state, so it keeps requiring force even from the pin's own
// chooser.
func TestStickyPin_ConnectionScopeStillNeedsForce(t *testing.T) {
	store, ss := newOriginStore(t)
	rootA, other := testkit.TempDir(t), testkit.TempDir(t)
	testkit.GitDir(t, rootA)
	testkit.GitDir(t, other)

	s := newPersistSession(t, store, ss, "proxyConnScope")
	defer s.close()
	s.recordLogicalAgentAttach("conv-a")
	if _, err := s.repinWorkspace(idCtx("conv-a"), rootA, "", false, false); err != nil {
		t.Fatalf("first explicit pin: %v", err)
	}

	if _, err := s.repinWorkspace(idCtx("conv-a"), other, "", false, true); err == nil {
		t.Fatal("scope: connection without force must be refused, even for the pin's own chooser")
	}
	if got := s.workspace(); got != rootA {
		t.Fatalf("the refused connection-scoped move still moved the pin: got %q, want %q", got, rootA)
	}

	if _, err := s.repinWorkspace(idCtx("conv-a"), other, "", true, true); err != nil {
		t.Fatalf("a forced connection-scoped move must land: %v", err)
	}
	if got := s.workspace(); got != other {
		t.Fatalf("after the forced move the connection is at %q, want %q", got, other)
	}
}

// TestStickyPin_ChooserOnASharedConnectionCannotMoveTheConnectionPin: once the
// connection has carried a second identity, the sole-agent exemption is gone.
// The chooser's unforced move is routed to its own shard, whose own sticky pin
// refuses it; the connection pin does not move.
func TestStickyPin_ChooserOnASharedConnectionCannotMoveTheConnectionPin(t *testing.T) {
	store, ss := newOriginStore(t)
	rootA, other := testkit.TempDir(t), testkit.TempDir(t)
	testkit.GitDir(t, rootA)
	testkit.GitDir(t, other)

	s := newPersistSession(t, store, ss, "proxyChooserShared")
	defer s.close()
	s.recordLogicalAgentAttach("conv-a")
	if _, err := s.repinWorkspace(idCtx("conv-a"), rootA, "", false, false); err != nil {
		t.Fatalf("first explicit pin: %v", err)
	}
	s.recordLogicalAgentAttach("conv-b") // the connection has carried a second identity

	if _, err := s.repinWorkspace(idCtx("conv-a"), other, "", false, false); err == nil {
		t.Fatal("with a second identity seen, the chooser's unforced move must be refused by its shard's sticky pin")
	}
	if got := s.workspace(); got != rootA {
		t.Fatalf("the connection pin moved to %q, want %q", got, rootA)
	}
	if got := s.workspaceFor(idCtx("conv-a")); got != rootA {
		t.Fatalf("conv-a resolves to %q after the refusal, want %q", got, rootA)
	}
}
