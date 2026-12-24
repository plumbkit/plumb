package cli

// conn_stickypin_sole_test.go — the sticky-pin guard when the connection
// carries ONE conversation (issue #182, narrowed).
//
// The guard is peer protection: a pin another agent may be working in must not
// move without force. A connection that has only ever carried the conversation
// whose own session_start chose the pin has no peer, and the shared-connection
// refusal is false for it. A DSH conversation's per-agent `plumb serve` is
// declared automatically at the directory it was LAUNCHED in, so an agent
// working in a git worktree met exactly that refusal on its own declaration —
// its worktree could never register, and relative paths silently landed in the
// parent checkout. These tests pin the narrowed rule and the controls that keep
// the guard for everyone else.

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/plumbkit/plumb/internal/sessionstate"
	"github.com/plumbkit/plumb/internal/testkit"
)

// TestStickyPin_SoleAgentMovesItsOwnPinWithoutForce is the DSH regression. A
// per-agent `plumb serve` is declared automatically at the conversation's launch
// directory (the session cwd); the agent then declares the git worktree it
// actually works in. One connection, one identity, and that identity chose the
// pin — there is no peer to displace, so the agent's own declaration must land
// without force. Before this it was refused as a shared-connection steal, with a
// remedy (run one plumb serve per agent) the client had already applied.
func TestStickyPin_SoleAgentMovesItsOwnPinWithoutForce(t *testing.T) {
	store, ss := newOriginStore(t)
	rootLaunch, worktree := testkit.TempDir(t), testkit.TempDir(t)
	testkit.GitDir(t, rootLaunch)
	testkit.GitDir(t, worktree)

	s := newPersistSession(t, store, ss, "proxySole")
	defer s.close()
	s.recordLogicalAgentAttach("conv-a") // the connection's one identity
	if _, err := s.repinWorkspace(idCtx("conv-a"), rootLaunch, "", false, false); err != nil {
		t.Fatalf("the automatic declaration: %v", err)
	}
	if got := s.view().pinChooser; got != "conv-a" {
		t.Fatalf("precondition: pin chooser = %q, want conv-a", got)
	}

	rep, err := s.repinWorkspace(idCtx("conv-a"), worktree, "", false, false)
	if err != nil {
		t.Fatalf("the connection's sole agent must move its own pin without force: %v", err)
	}
	if rep.Root != worktree || s.workspace() != worktree {
		t.Fatalf("own-pin move: resolved %q, workspace %q; want %q", rep.Root, s.workspace(), worktree)
	}
	if got := s.view().pinChooser; got != "conv-a" {
		t.Errorf("pin chooser after the move = %q, want conv-a", got)
	}
	if health, _ := sessionHealth(t, s.sessID); health != "" {
		t.Errorf("health = %q, want clear — the owner's own move is not a steal", health)
	}
}

// TestStickyPin_SoleAgentDeclarationThroughToolSurface is the same regression
// over the real MCP call the model makes: the `session_id` argument is turned
// into the per-call context by the same WithDeclaredAgent wiring the CLI
// registers, and the worktree declaration must land and report the move.
func TestStickyPin_SoleAgentDeclarationThroughToolSurface(t *testing.T) {
	store, ss := newOriginStore(t)
	rootLaunch, worktree := testkit.TempDir(t), testkit.TempDir(t)
	testkit.GitDir(t, rootLaunch)
	testkit.GitDir(t, worktree)

	s := newPersistSession(t, store, ss, "proxySoleTool")
	defer s.close()
	s.recordLogicalAgentAttach("conv-a")
	if _, err := s.repinWorkspace(idCtx("conv-a"), rootLaunch, "", false, false); err != nil {
		t.Fatalf("automatic declaration: %v", err)
	}

	out, err := newSessionStartTool(s).WithDeclaredAgent(s.declaredAgentCtx).
		Execute(context.Background(), json.RawMessage(`{"workspace":"`+worktree+`","session_id":"conv-a"}`))
	if err != nil {
		t.Fatalf("the agent's worktree declaration must land: %v", err)
	}
	if !strings.Contains(out, "Re-pinned") {
		t.Errorf("a moved pin should say so\n%s", out)
	}
	if got := s.workspace(); got != worktree {
		t.Fatalf("workspace = %q, want %q", got, worktree)
	}
}

// TestStickyPin_AnonymousCallerStillCannotMoveASoleAgentsPin: being the only
// identity on the connection does not make an identity-less caller its owner.
func TestStickyPin_AnonymousCallerStillCannotMoveASoleAgentsPin(t *testing.T) {
	store, ss := newOriginStore(t)
	rootLaunch, other := testkit.TempDir(t), testkit.TempDir(t)
	testkit.GitDir(t, rootLaunch)
	testkit.GitDir(t, other)

	s := newPersistSession(t, store, ss, "proxyAnon")
	defer s.close()
	s.recordLogicalAgentAttach("conv-a")
	if _, err := s.repinWorkspace(idCtx("conv-a"), rootLaunch, "", false, false); err != nil {
		t.Fatalf("first explicit pin: %v", err)
	}
	if _, err := s.repinWorkspace(context.Background(), other, "", false, false); err == nil {
		t.Fatal("an anonymous caller must not move the sole agent's pin")
	}
	if got := s.workspace(); got != rootLaunch {
		t.Fatalf("the refused move still moved the pin: got %q, want %q", got, rootLaunch)
	}
}

// TestStickyPin_CallerThatDidNotChooseTheConnectionPinMovesOnlyItsOwn:
// ownership, not the identity count, decides whether the CONNECTION's pin moves.
// When an anonymous session_start chose it, an identified agent is not its
// owner: the agent gets a pin of its own (G7) and the connection keeps the
// anonymous pin it never chose.
func TestStickyPin_CallerThatDidNotChooseTheConnectionPinMovesOnlyItsOwn(t *testing.T) {
	store, ss := newOriginStore(t)
	rootLaunch, other := testkit.TempDir(t), testkit.TempDir(t)
	testkit.GitDir(t, rootLaunch)
	testkit.GitDir(t, other)

	s := newPersistSession(t, store, ss, "proxyUnchosen")
	defer s.close()
	s.recordLogicalAgentAttach("conv-a")
	// No identity: the chooser is anonymous, and the pin is still explicit.
	if _, err := s.repinWorkspace(context.Background(), rootLaunch, "", false, false); err != nil {
		t.Fatalf("anonymous explicit pin: %v", err)
	}
	if got := s.view().pinChooser; got != sessionstate.PinChooserAnonymous {
		t.Fatalf("precondition: chooser = %q, want anonymous", got)
	}
	if _, err := s.repinWorkspace(idCtx("conv-a"), other, "", false, false); err != nil {
		t.Fatalf("an agent that did not choose the connection pin gets its own: %v", err)
	}
	if got := s.workspace(); got != rootLaunch {
		t.Errorf("the connection pin moved to %q; a caller that did not choose it must not move it", got)
	}
	if got := s.workspaceFor(idCtx("conv-a")); got != other {
		t.Errorf("conv-a resolves to %q, want its own %q", got, other)
	}
}

// TestStickyPin_PeerOnASharedConnectionCannotMoveTheConnectionPin: the exemption
// is for a connection carrying ONE conversation. A peer's unforced re-pin lands
// on its own shard and leaves the connection's pin where it was.
func TestStickyPin_PeerOnASharedConnectionCannotMoveTheConnectionPin(t *testing.T) {
	store, ss := newOriginStore(t)
	rootMain, other := testkit.TempDir(t), testkit.TempDir(t)
	testkit.GitDir(t, rootMain)
	testkit.GitDir(t, other)

	s := newPersistSession(t, store, ss, "proxyPeer")
	defer s.close()
	newSharedConn(t, s, rootMain, "conv-a", "conv-b")

	if _, err := s.repinWorkspace(idCtx("conv-b"), other, "", false, false); err != nil {
		t.Fatalf("a peer's first pin on its own shard should land: %v", err)
	}
	if got := s.workspaceFor(idCtx("conv-b")); got != other {
		t.Errorf("conv-b resolves to %q, want its own %q", got, other)
	}
	if got := s.workspace(); got != rootMain {
		t.Errorf("a peer's unforced re-pin moved the connection pin to %q, want %q", got, rootMain)
	}
}

// TestPinOwnedBySoleAgent_RequiresOwnershipAndAlone pins the predicate the
// guard decides on, not only the guard's reachable path: a second identity
// routes to its own shard before the guard ever runs, so without this the
// ownership and "no identified peer" conjuncts are mutation-dead (deleting
// either one left every TestStickyPin_ green).
func TestPinOwnedBySoleAgent_RequiresOwnershipAndAlone(t *testing.T) {
	store, ss := newOriginStore(t)
	rootA := testkit.TempDir(t)
	testkit.GitDir(t, rootA)

	pinned := func(t *testing.T, proxy string) *connSession {
		t.Helper()
		s := newPersistSession(t, store, ss, proxy)
		t.Cleanup(s.close)
		if _, err := s.repinWorkspace(idCtx("conv-a"), rootA, "", false, false); err != nil {
			t.Fatalf("pin: %v", err)
		}
		return s
	}

	t.Run("the chooser, alone", func(t *testing.T) {
		s := pinned(t, "proxyOwnAlone")
		s.recordLogicalAgentAttach("conv-a") // the real alone state: seen = {conv-a}
		v := s.view()
		if !s.pinOwnedBySoleAgent(idCtx("conv-a"), &v) {
			t.Error("the chooser, alone on the connection, must own the exemption")
		}
	})
	t.Run("no identity recorded yet", func(t *testing.T) {
		s := pinned(t, "proxyOwnUnseen")
		v := s.view()
		if !s.pinOwnedBySoleAgent(idCtx("conv-a"), &v) {
			t.Error("an empty seen set is benign: ownership still binds the move to the recorded chooser")
		}
	})
	t.Run("a different conversation", func(t *testing.T) {
		s := pinned(t, "proxyOwnOther")
		v := s.view()
		if s.pinOwnedBySoleAgent(idCtx("conv-b"), &v) {
			t.Error("a caller that did not choose the pin must not own the exemption")
		}
	})
	t.Run("no identity", func(t *testing.T) {
		s := pinned(t, "proxyOwnAnon")
		v := s.view()
		if s.pinOwnedBySoleAgent(context.Background(), &v) {
			t.Error("an identity-less caller must not own the exemption")
		}
	})
	t.Run("an identified peer has been seen", func(t *testing.T) {
		s := pinned(t, "proxyOwnPeer")
		s.recordLogicalAgentAttach("conv-b")
		v := s.view()
		if s.pinOwnedBySoleAgent(idCtx("conv-a"), &v) {
			t.Error("a connection that has seen another identity must not treat its chooser as alone")
		}
	})
}
