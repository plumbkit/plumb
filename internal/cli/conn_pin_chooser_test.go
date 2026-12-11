package cli

import (
	"context"
	"strings"
	"testing"

	"github.com/plumbkit/plumb/internal/sessionstate"
	"github.com/plumbkit/plumb/internal/toolerror"
	"github.com/plumbkit/plumb/internal/tools"
)

// chooserRow is the chooser persisted for the connection's current pin.
func chooserRow(t *testing.T, s *connSession, ss *sessionstate.Store, proxy string) string {
	t.Helper()
	got, err := ss.LoadPinChooser(proxy, s.workspace())
	if err != nil {
		t.Fatalf("LoadPinChooser: %v", err)
	}
	return got
}

// TestAnonymousPinIsNoConversations is the audit's first-stamped-conversation
// finding at the daemon API: a pin set by an explicit session_start with no
// identity belongs to nobody, so the first stamped conversation, though it is the
// only identity the connection has seen, starts unpinned instead of inheriting it.
// The control is the same sequence with the conversation pinning: it works there.
func TestAnonymousPinIsNoConversations(t *testing.T) {
	store, ss := newOriginStore(t)
	r := gitRoots(t, 1)

	s := newPersistSession(t, store, ss, "proxy-anon-chooser")
	if _, err := s.repinWorkspace(context.Background(), r[0], "", false, false); err != nil {
		t.Fatalf("anonymous pin: %v", err)
	}
	if got := chooserRow(t, s, ss, "proxy-anon-chooser"); got != sessionstate.PinChooserAnonymous {
		t.Errorf("persisted chooser = %q, want %q", got, sessionstate.PinChooserAnonymous)
	}
	s.recordLogicalAgentCall("conv-a")
	if got := s.workspaceFor(ctxOf("conv-a")); got != "" {
		t.Errorf("the first stamped conversation inherited an anonymous pin: resolves to %q", got)
	}

	control := newPersistSession(t, store, ss, "proxy-own-chooser")
	pinConnAs(t, control, "conv-a", r[0])
	if got := chooserRow(t, control, ss, "proxy-own-chooser"); got != "conv-a" {
		t.Errorf("control: persisted chooser = %q, want conv-a", got)
	}
	if got := control.workspaceFor(ctxOf("conv-a")); got != r[0] {
		t.Errorf("control: the conversation that pinned resolves to %q, want %q", got, r[0])
	}
	if got := control.workspaceFor(ctxOf("conv-a/sub")); got != r[0] {
		t.Errorf("control: its subagent resolves to %q, want %q", got, r[0])
	}
}

// TestRootsPinIsAdoptedAndTheAdoptionPersists: on a client that does not
// multiplex conversations a roots pin belongs to the one conversation using it,
// recorded in session_state.db; after a restart a different conversation calling
// first does not take it.
func TestRootsPinIsAdoptedAndTheAdoptionPersists(t *testing.T) {
	store, ss := newOriginStore(t)
	r := gitRoots(t, 1)
	const proxy = "proxy-adopt"

	first := newPersistSession(t, store, ss, proxy)
	first.attachWorkspace(context.Background(), "file://"+r[0])
	if got := chooserRow(t, first, ss, proxy); got != "" {
		t.Fatalf("precondition: a roots pin is chosen by %q before anyone uses it", got)
	}
	first.recordLogicalAgentCall("conv-a")
	if got := chooserRow(t, first, ss, proxy); got != "conv-a" {
		t.Fatalf("the sole conversation did not adopt the roots pin: chooser = %q", got)
	}
	if got := first.workspaceFor(ctxOf("conv-a")); got != r[0] {
		t.Errorf("the adopting conversation resolves to %q, want %q", got, r[0])
	}
	first.close()

	second := newPersistSession(t, store, ss, proxy)
	second.attachWorkspace(context.Background(), "file://"+r[0])
	second.recordLogicalAgentCall("conv-b")
	if got := second.workspaceFor(ctxOf("conv-b")); got != "" {
		t.Errorf("after a restart a different conversation calling first took conv-a's adopted pin: resolves to %q", got)
	}
	if got := second.workspaceFor(ctxOf("conv-a")); got != r[0] {
		t.Errorf("after a restart conv-a resolves to %q, want its adopted pin %q", got, r[0])
	}
}

// TestMultiplexingClientNeverAdopts: Claude desktop's connector serves several
// conversations over one serve, so its roots are no conversation's and the first
// stamped conversation starts unpinned. The non-multiplexing twin above adopts.
func TestMultiplexingClientNeverAdopts(t *testing.T) {
	s := newUnpersistedConn(t)
	s.onClientInfo(localAgentModeClientPrefix+"plumb", "1")
	r := gitRoots(t, 1)
	s.attachWorkspace(context.Background(), "file://"+r[0])
	s.recordLogicalAgentCall("conv-a")
	if got := s.workspaceFor(ctxOf("conv-a")); got != "" {
		t.Errorf("a conversation on a multiplexing client inherited the client's roots: resolves to %q", got)
	}
	if got := s.view().pinChooser; got != "" {
		t.Errorf("a multiplexing client's roots were adopted by %q", got)
	}
}

// TestAnonymousMoveOffAChosenPinIsRefused: while a conversation that chose the
// connection's pin is the only identity there, an anonymous explicit move of it
// is refused, forced or not. Controls: the conversation itself moves it, and an
// anonymous move off a pin the conversation only adopted (the roots) lands.
func TestAnonymousMoveOffAChosenPinIsRefused(t *testing.T) {
	r := gitRoots(t, 3)
	s := newUnpersistedConn(t)
	pinConnAs(t, s, "conv-a", r[0])
	for _, force := range []bool{false, true} {
		if _, err := s.repinWorkspace(context.Background(), r[1], "", force, false); err == nil {
			t.Errorf("an anonymous move (force=%v) took conv-a's chosen pin", force)
		}
		if got := s.workspace(); got != r[0] {
			t.Fatalf("connection pin = %q, want %q", got, r[0])
		}
	}
	if _, err := s.repinWorkspace(ctxOf("conv-a"), r[1], "", true, false); err != nil {
		t.Errorf("control: the chooser's own forced move: %v", err)
	}

	adopted := newUnpersistedConn(t)
	adopted.attachWorkspace(context.Background(), "file://"+r[0])
	adopted.recordLogicalAgentCall("conv-a")
	if got := adopted.view().pinChooser; got != "conv-a" {
		t.Fatalf("precondition: roots pin adopted by %q", got)
	}
	if _, err := adopted.repinWorkspace(context.Background(), r[2], "", false, false); err != nil {
		t.Errorf("control: an anonymous move off an adopted roots pin was refused: %v", err)
	}
}

// TestConnectionScopeMoveKeepsOtherConversations is the audit's connection-scope
// finding: another conversation's move of the connection leaves an agent where
// it works, durably (a PinSourceKept row restores it after a restart), while the
// mover's own conversation follows.
func TestConnectionScopeMoveKeepsOtherConversations(t *testing.T) {
	store, ss := newOriginStore(t)
	r := gitRoots(t, 2)
	wsA, wsB := r[0], r[1]
	const proxy = "proxy-keep"

	s := newPersistSession(t, store, ss, proxy)
	pinConnAs(t, s, "conv-a", wsA)
	s.recordLogicalAgentCall("conv-b")
	s.recordLogicalAgentCall("conv-b/sub")
	if _, err := s.repinWorkspace(ctxOf("conv-b"), wsB, "", true, true); err != nil {
		t.Fatalf("conv-b's connection-scoped move: %v", err)
	}
	if got := s.workspace(); got != wsB {
		t.Fatalf("precondition: connection pin = %q, want %q", got, wsB)
	}
	if got := s.workspaceFor(ctxOf("conv-a")); got != wsA {
		t.Errorf("conv-b's move dragged conv-a to %q, want it kept at %q", got, wsA)
	}
	if got := s.workspaceFor(ctxOf("conv-b/sub")); got != wsB {
		t.Errorf("the mover's own subagent resolves to %q, want %q", got, wsB)
	}
	// conv-a named wsA, so its own row (written when it pinned) says so.
	root, _, origin, ok, err := ss.LoadPinForAgent(proxy, "conv-a")
	if err != nil || !ok || root != wsA || origin != sessionstate.PinSourceSessionStart {
		t.Errorf("conv-a's pin row = (%q, %q, %v, %v), want (%q, session_start)", root, origin, ok, err, wsA)
	}
}

// TestKeptAgentReportsItsOwnRoot: a kept agent no longer follows the connection,
// so when it later moves the connection itself, session_start reports the root it
// still resolves against, not the connection's new one. Its root came from the
// client's roots, so only the keep makes it stop following.
func TestKeptAgentReportsItsOwnRoot(t *testing.T) {
	r := gitRoots(t, 3)
	s := newUnpersistedConn(t)
	s.attachWorkspace(context.Background(), "file://"+r[0])
	s.recordLogicalAgentCall("conv-a")
	s.recordLogicalAgentCall("conv-b")
	if got := s.workspaceFor(ctxOf("conv-a")); got != r[0] {
		t.Fatalf("precondition: conv-a resolves to %q, want %q", got, r[0])
	}
	if _, err := s.repinWorkspace(ctxOf("conv-b"), r[1], "", true, true); err != nil {
		t.Fatalf("conv-b's connection-scoped move: %v", err)
	}
	rep, err := s.repinWorkspace(ctxOf("conv-a"), r[2], "", true, true)
	if err != nil {
		t.Fatalf("conv-a's connection-scoped move: %v", err)
	}
	if got := s.workspaceFor(ctxOf("conv-a")); got != r[0] || rep.Effective != got {
		t.Errorf("conv-a resolves to %q and is told %q, want both its kept root %q", got, rep.Effective, r[0])
	}
}

// TestKeptAtNoRootIsTheUnpinnedRefusal: an agent of another conversation that
// held no root when a conversation made the connection's first pin is kept
// there, detached, so its calls get the per-agent remedy (agent_unpinned), not
// the connection's "no workspace is pinned" refusal, which is now false.
func TestKeptAtNoRootIsTheUnpinnedRefusal(t *testing.T) {
	r := gitRoots(t, 1)
	s := newUnpersistedConn(t)
	// conv-a's subagent has a shard of the connection's own conversation, at no
	// root: the connection is not pinned yet.
	s.recordLogicalAgentCall("conv-a")
	s.recordLogicalAgentCall("conv-a/sub")
	if got := s.workspaceFor(ctxOf("conv-a/sub")); got != "" {
		t.Fatalf("precondition: conv-a/sub resolves to %q", got)
	}
	s.recordLogicalAgentCall("conv-b")
	if _, err := s.repinWorkspace(ctxOf("conv-b"), r[0], "", false, true); err != nil {
		t.Fatalf("conv-b's connection-scoped first pin: %v", err)
	}
	err := s.checkBoundaryFor(ctxOf("conv-a/sub"), "rel.txt", tools.AccessRead)
	te, ok := toolerror.Classify(err)
	if err == nil || !ok || te.Details["reason"] != "agent_unpinned" {
		t.Errorf("conv-a/sub's call after another conversation's first pin: %v, want the agent_unpinned refusal", err)
	}
}

// TestADetachedShardDoesNotFollowAnAnonymousFirstPin: on a multiplexing client a
// conversation's shard sits at no workspace, and the connection's first pin, set
// by a caller with no identity, must not take it along. Control: the shard's own
// first session_start lands.
func TestADetachedShardDoesNotFollowAnAnonymousFirstPin(t *testing.T) {
	r := gitRoots(t, 2)
	s := newUnpersistedConn(t)
	s.onClientInfo(localAgentModeClientPrefix+"plumb", "1")
	s.recordLogicalAgentCall("conv-b")
	if got := s.workspaceFor(ctxOf("conv-b")); got != "" {
		t.Fatalf("precondition: conv-b resolves to %q on an unpinned connection", got)
	}
	if _, err := s.repinWorkspace(context.Background(), r[0], "", false, false); err != nil {
		t.Fatalf("anonymous first pin: %v", err)
	}
	if got := s.workspaceFor(ctxOf("conv-b")); got != "" {
		t.Errorf("an anonymous first pin took conv-b to %q", got)
	}
	if _, err := s.repinWorkspace(ctxOf("conv-b"), r[1], "", false, false); err != nil {
		t.Errorf("control: conv-b's own first pin: %v", err)
	}
	if got := s.workspaceFor(ctxOf("conv-b")); got != r[1] {
		t.Errorf("control: conv-b resolves to %q, want %q", got, r[1])
	}
}

// TestKeptRowForAnUnchosenRoot: a kept agent whose root came from the client's
// roots is persisted as PinSourceKept, which restores and is not sticky.
func TestKeptRowForAnUnchosenRoot(t *testing.T) {
	store, ss := newOriginStore(t)
	r := gitRoots(t, 3)
	const proxy = "proxy-kept-roots"

	s := newPersistSession(t, store, ss, proxy)
	s.attachWorkspace(context.Background(), "file://"+r[0])
	s.recordLogicalAgentCall("conv-a") // adopts the roots pin
	s.recordLogicalAgentCall("conv-b")
	if _, err := s.repinWorkspace(ctxOf("conv-b"), r[1], "", true, true); err != nil {
		t.Fatalf("conv-b's connection-scoped move: %v", err)
	}
	root, _, origin, ok, err := ss.LoadPinForAgent(proxy, "conv-a")
	if err != nil || !ok || root != r[0] || origin != sessionstate.PinSourceKept {
		t.Fatalf("conv-a's kept row = (%q, %q, %v, %v), want (%q, kept)", root, origin, ok, err, r[0])
	}
	s.close()

	second := newPersistSession(t, store, ss, proxy)
	second.attachWorkspace(context.Background(), "file://"+r[1])
	second.recordLogicalAgentCall("conv-a")
	second.recordLogicalAgentCall("conv-b")
	if got := second.workspaceFor(ctxOf("conv-a")); got != r[0] {
		t.Errorf("after a restart conv-a resolves to %q, want its kept root %q", got, r[0])
	}
	if _, err := second.repinWorkspace(ctxOf("conv-a"), r[2], "", false, false); err != nil {
		t.Errorf("a kept root is not one the agent named, so it must not be sticky: %v", err)
	}
}

// TestClearHandsAnUnlinkedConnectionToTheNewConversation: a CLI conversation
// that never passed a session_id adopted the connection's roots pin, so the
// connection was never linked. /clear's announcement still hands it over, by the
// pin's chooser, and the new conversation works in the project rather than
// starting unpinned. The control: with no announcement it is a second
// conversation, unpinned.
func TestClearHandsAnUnlinkedConnectionToTheNewConversation(t *testing.T) {
	r := gitRoots(t, 1)
	for _, announced := range []bool{true, false} {
		s := newUnpersistedConn(t)
		s.registry = newConnRegistry()
		s.attachWorkspace(context.Background(), "file://"+r[0])
		s.recordLogicalAgentCall("conv-old")
		if announced {
			s.registry.clears.mark("conv-new")
		}
		s.handOverOnClear("conv-new")
		s.recordLogicalAgentCall("conv-new")
		want := ""
		if announced {
			want = r[0]
		}
		if got := s.workspaceFor(ctxOf("conv-new")); got != want {
			t.Errorf("announced=%v: the new conversation resolves to %q, want %q", announced, got, want)
		}
	}
}

// TestAnonymousCallsOnASharedConnectionResolveNowhere is the audit's anonymous
// read finding: with two conversations on the connection an unidentified call
// resolves against nothing, while session_start still names the connection. The
// control is the same call before the connection is shared.
func TestAnonymousCallsOnASharedConnectionResolveNowhere(t *testing.T) {
	r := gitRoots(t, 1)
	s := newUnpersistedConn(t)
	pinConnAs(t, s, "conv-a", r[0])
	if got := s.workspaceFor(context.Background()); got != r[0] {
		t.Errorf("control: before the connection is shared an anonymous call resolves to %q, want %q", got, r[0])
	}
	s.recordLogicalAgentCall("conv-b")
	if got := s.workspaceFor(context.Background()); got != "" {
		t.Errorf("an anonymous call on a shared connection resolves to %q, want none", got)
	}
	if err := s.sessionStartUnpinnedErr(context.Background()); err == nil || strings.Contains(err.Error(), r[0]) {
		t.Errorf("an anonymous session_start on a shared connection must be refused without naming %q: %v", r[0], err)
	}
	if err := s.sessionStartUnpinnedErr(ctxOf("conv-a")); err != nil {
		t.Errorf("control: conv-a's session_start was refused: %v", err)
	}
	if got := s.workspaceFor(ctxOf("conv-a")); got != r[0] {
		t.Errorf("control: an identified call resolves to %q, want %q", got, r[0])
	}
}
