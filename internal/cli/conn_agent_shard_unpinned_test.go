package cli

// conn_agent_shard_unpinned_test.go — a new conversation on a shared connection
// starts unpinned (conn_agent_shard_unpinned.go). The end-to-end replay through
// the real session_start and read_file tools is
// multiagent_new_conversation_integration_test.go; these pin each rule on its
// own, on a connection with no persistence wherever a persisted pin row would
// otherwise restore the root and hide the seeding rule under test.

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/plumbkit/plumb/internal/config"
	"github.com/plumbkit/plumb/internal/mcp"
	"github.com/plumbkit/plumb/internal/session"
	"github.com/plumbkit/plumb/internal/toolerror"
	"github.com/plumbkit/plumb/internal/tools"
)

// newUnpersistedConn is a connection with no session-state store, so no agent's
// pin row can restore and only the seeding rule decides where a shard starts.
func newUnpersistedConn(t *testing.T) *connSession {
	t.Helper()
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	s := newConnSession(context.Background(), detectTestPool(), nil, config.NewStore(config.Defaults()), nil, nil, newSharedBudgets())
	t.Cleanup(s.close)
	return s
}

func gitRoots(t *testing.T, n int) []string {
	t.Helper()
	out := make([]string, n)
	for i := range out {
		out[i] = freshTempDir(t)
		mustGitDir(t, out[i])
	}
	return out
}

func ctxOf(id string) context.Context { return mcp.WithLogicalAgent(context.Background(), id) }

// pinConnAs pins the connection for id while id is the only identity it has
// seen, which is how the conversation that WAS the connection pinned it.
func pinConnAs(t *testing.T, s *connSession, id, root string) {
	t.Helper()
	s.recordLogicalAgentAttach(id)
	if _, err := s.repinWorkspace(ctxOf(id), root, "", false, false); err != nil {
		t.Fatalf("%s pins the connection: %v", id, err)
	}
	if got := s.workspace(); got != root {
		t.Fatalf("precondition: connection pin = %q, want %q", got, root)
	}
}

// chooseAs records conv as the conversation that chose the connection's current
// pin, as its own session_start, or the restore of its pin row, does. A test that
// pins with no identity and links afterwards needs it: an anonymous pin is no
// conversation's, the one later linked included.
func chooseAs(s *connSession, conv string) {
	s.mutate(func(v *sessionView) { s.setPinChooserLocked(v, conv) })
}

// TestNewConversationStartsUnpinnedAndItsFirstPinLands is the defect, at the
// daemon API: conv-b resolves against nothing, its path-bearing calls are refused
// by name, its first session_start lands without force, and conv-a is untouched.
func TestNewConversationStartsUnpinnedAndItsFirstPinLands(t *testing.T) {
	s := newUnpersistedConn(t)
	r := gitRoots(t, 2)
	wsA, wsB := r[0], r[1]
	pinConnAs(t, s, "conv-a", wsA)
	s.recordLogicalAgentCall("conv-b")

	if got := s.workspaceFor(ctxOf("conv-b")); got != "" {
		t.Fatalf("conv-b resolves against %q before choosing, want \"\"", got)
	}
	for _, p := range []string{"rel.txt", filepath.Join(wsA, "x.txt"), filepath.Join(wsB, "x.txt")} {
		err := s.checkBoundaryFor(ctxOf("conv-b"), p, tools.AccessRead)
		if err == nil {
			t.Fatalf("conv-b's path %s was admitted before it chose a workspace", p)
		}
		te, ok := toolerror.Classify(err)
		if !ok || te.Details["reason"] != "agent_unpinned" || te.Details["scope"] != "agent" || te.Kind != toolerror.KindWorkspaceBoundary {
			t.Errorf("refusal for %s is not classified agent_unpinned at agent scope: %+v (classified=%v)", p, te, ok)
		}
		for _, want := range []string{`"conv-b"`, "session_start", "workspace"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("refusal for %s does not mention %s: %v", p, want, err)
			}
		}
	}
	// An empty path names no location and stays exempt.
	if err := s.checkBoundaryFor(ctxOf("conv-b"), "", tools.AccessRead); err != nil {
		t.Errorf("an empty path was refused: %v", err)
	}

	rep, err := s.repinWorkspace(ctxOf("conv-b"), wsB, "", false, false)
	if err != nil {
		t.Fatalf("conv-b's first session_start was refused: %v", err)
	}
	if rep.Effective != wsB {
		t.Errorf("session_start reports conv-b in %q, want %q", rep.Effective, wsB)
	}
	if got := s.workspaceFor(ctxOf("conv-b")); got != wsB {
		t.Errorf("conv-b resolves against %q, want %q", got, wsB)
	}
	if err := s.checkBoundaryFor(ctxOf("conv-b"), filepath.Join(wsB, "x.txt"), tools.AccessReadWrite); err != nil {
		t.Errorf("conv-b's own project is refused after it chose it: %v", err)
	}
	if err := s.checkBoundaryFor(ctxOf("conv-b"), filepath.Join(wsA, "x.txt"), tools.AccessRead); err == nil {
		t.Error("conv-b reaches conv-a's project after choosing its own")
	}
	if got := s.workspaceFor(ctxOf("conv-a")); got != wsA {
		t.Errorf("conv-a resolves against %q, want %q", got, wsA)
	}
	if got := s.workspace(); got != wsA {
		t.Errorf("connection pin = %q, want %q", got, wsA)
	}
}

// TestConnectionsOwnConversationKeepsTheConnectionPin is the control in the
// other direction: the conversation that was the connection (the origin, here
// with no linkage at all) and its subagents start at the connection's pin once
// the connection turns shared.
func TestConnectionsOwnConversationKeepsTheConnectionPin(t *testing.T) {
	s := newUnpersistedConn(t)
	wsA := gitRoots(t, 1)[0]
	pinConnAs(t, s, "conv-a", wsA)
	if s.externalID() != "" {
		t.Fatal("precondition: this connection must have no linkage, so only the origin can vouch for conv-a")
	}
	s.recordLogicalAgentCall("conv-b")
	for _, id := range []string{"conv-a", "conv-a/sub1"} {
		if got := s.workspaceFor(ctxOf(id)); got != wsA {
			t.Errorf("%s resolves against %q, want the connection's %q", id, got, wsA)
		}
		if err := s.checkBoundaryFor(ctxOf(id), filepath.Join(wsA, "x.txt"), tools.AccessReadWrite); err != nil {
			t.Errorf("%s is refused its own conversation's project: %v", id, err)
		}
	}
}

// TestLinkedConversationKeepsTheConnectionPin: the conversation the connection
// is LINKED to starts at its pin even when it is not the origin, which is what a
// /clear handover produces (the linkage moves to the new conversation id).
func TestLinkedConversationKeepsTheConnectionPin(t *testing.T) {
	s := newUnpersistedConn(t)
	wsA := gitRoots(t, 1)[0]
	pinConnAs(t, s, "conv-old", wsA)
	session.SetExternalID(s.sessionID(), "conv-old")
	// The handover a /clear or an unstamped relink does: the pin goes with it.
	s.relinkTo("conv-new")
	s.recordLogicalAgentCall("conv-new")
	s.recordLogicalAgentCall("conv-other")
	if got := s.workspaceFor(ctxOf("conv-new")); got != wsA {
		t.Errorf("the linked conversation resolves against %q, want %q", got, wsA)
	}
	if got := s.workspaceFor(ctxOf("conv-other")); got != "" {
		t.Errorf("an unlinked, non-origin conversation resolves against %q, want \"\"", got)
	}
}

// TestDetachedShardIsNotDraggedByAConnectionMove: a connection-scoped move by
// the connection's own conversation takes its followers but never a detached
// shard, pinned or not.
func TestDetachedShardIsNotDraggedByAConnectionMove(t *testing.T) {
	s := newUnpersistedConn(t)
	r := gitRoots(t, 3)
	wsA, wsB, wsC := r[0], r[1], r[2]
	pinConnAs(t, s, "conv-a", wsA)
	s.recordLogicalAgentCall("conv-b")
	s.recordLogicalAgentCall("conv-c")
	_ = s.workspaceFor(ctxOf("conv-c")) // created detached and unpinned
	if _, err := s.repinWorkspace(ctxOf("conv-b"), wsB, "", false, false); err != nil {
		t.Fatalf("conv-b's first pin: %v", err)
	}
	_ = s.workspaceFor(ctxOf("conv-a/sub1")) // a follower of the connection
	if _, err := s.repinWorkspace(ctxOf("conv-a"), wsC, "", true, true); err != nil {
		t.Fatalf("conv-a's connection-scoped move: %v", err)
	}
	if got := s.workspace(); got != wsC {
		t.Fatalf("precondition: connection pin = %q, want %q", got, wsC)
	}
	if got := s.workspaceFor(ctxOf("conv-c")); got != "" {
		t.Errorf("a connection move dragged an unpinned detached shard to %q", got)
	}
	if got := s.workspaceFor(ctxOf("conv-b")); got != wsB {
		t.Errorf("a connection move dragged conv-b off its own pin to %q", got)
	}
	if got := s.workspaceFor(ctxOf("conv-a/sub1")); got != wsC {
		t.Errorf("the connection's own subagent did not follow the move: %q, want %q", got, wsC)
	}
}

// TestDetachedCallerOfAConnectionMoveTakesItsRoot: a detached agent that moves
// the connection deliberately works in the root it named.
func TestDetachedCallerOfAConnectionMoveTakesItsRoot(t *testing.T) {
	s := newUnpersistedConn(t)
	r := gitRoots(t, 2)
	wsA, wsB := r[0], r[1]
	pinConnAs(t, s, "conv-a", wsA)
	s.recordLogicalAgentCall("conv-b")
	_ = s.workspaceFor(ctxOf("conv-b/sub1"))
	rep, err := s.repinWorkspace(ctxOf("conv-b"), wsB, "", true, true)
	if err != nil {
		t.Fatalf("conv-b's forced connection-scoped move: %v", err)
	}
	if rep.Effective != wsB {
		t.Errorf("session_start reports conv-b in %q, want %q", rep.Effective, wsB)
	}
	if got := s.workspaceFor(ctxOf("conv-b")); got != wsB {
		t.Errorf("conv-b resolves against %q after moving the connection to %q", got, wsB)
	}
	if got := s.workspaceFor(ctxOf("conv-b/sub1")); got != wsB {
		t.Errorf("conv-b's subagent resolves against %q, want its conversation's %q", got, wsB)
	}
}

// TestSubagentFollowsItsConversationsFirstPin: a subagent created before its
// detached conversation chose anything follows that first pin.
func TestSubagentFollowsItsConversationsFirstPin(t *testing.T) {
	s := newUnpersistedConn(t)
	r := gitRoots(t, 2)
	wsA, wsB := r[0], r[1]
	pinConnAs(t, s, "conv-a", wsA)
	s.recordLogicalAgentCall("conv-b/sub1")
	if got := s.workspaceFor(ctxOf("conv-b/sub1")); got != "" {
		t.Fatalf("conv-b's subagent resolves against %q before its conversation chose", got)
	}
	if _, err := s.repinWorkspace(ctxOf("conv-b"), wsB, "", false, false); err != nil {
		t.Fatalf("conv-b's first pin: %v", err)
	}
	if got := s.workspaceFor(ctxOf("conv-b/sub1")); got != wsB {
		t.Errorf("conv-b's subagent resolves against %q after its conversation chose %q", got, wsB)
	}
	if got := s.workspaceFor(ctxOf("conv-a")); got != wsA {
		t.Errorf("conv-a resolves against %q, want %q", got, wsA)
	}
}

// TestDetachedAgentsOwnPinRestores: an agent's own persisted pin still restores
// on a fresh connection that resumes the proxy session, detached or not.
func TestDetachedAgentsOwnPinRestores(t *testing.T) {
	store, ss := newOriginStore(t)
	r := gitRoots(t, 2)
	wsA, wsB := r[0], r[1]
	first := newPersistSession(t, store, ss, "proxy-unpinned-restore")
	pinConnAs(t, first, "conv-a", wsA)
	first.recordLogicalAgentCall("conv-b")
	if _, err := first.repinWorkspace(ctxOf("conv-b"), wsB, "", false, false); err != nil {
		t.Fatalf("conv-b's first pin: %v", err)
	}

	after := newPersistSession(t, store, ss, "proxy-unpinned-restore")
	after.recordLogicalAgentAttach("conv-a")
	after.recordLogicalAgentCall("conv-b")
	if got := after.workspaceFor(ctxOf("conv-b")); got != wsB {
		t.Errorf("conv-b's own persisted pin did not restore: %q, want %q", got, wsB)
	}
	if err := after.checkBoundaryFor(ctxOf("conv-b"), filepath.Join(wsB, "x.txt"), tools.AccessReadWrite); err != nil {
		t.Errorf("conv-b is refused its restored project: %v", err)
	}
}

// TestUnpinnedRefusalIsOnlyForADetachedShard: a shard of the connection's own
// conversation on an unpinned connection keeps the generic unattached refusal.
func TestUnpinnedRefusalIsOnlyForADetachedShard(t *testing.T) {
	s := newUnpersistedConn(t)
	s.recordLogicalAgentAttach("conv-a")
	s.recordLogicalAgentCall("conv-a/sub1")
	err := s.checkBoundaryFor(ctxOf("conv-a/sub1"), "rel.txt", tools.AccessRead)
	if err == nil {
		t.Fatal("a path on an unpinned connection was admitted")
	}
	if te, ok := toolerror.Classify(err); ok && te.Details["reason"] == "agent_unpinned" {
		t.Errorf("the connection's own subagent was told another conversation pinned the serve: %v", err)
	}
	if err := s.unpinnedAgentErr(context.Background()); err != nil {
		t.Errorf("an anonymous call got the per-agent refusal: %v", err)
	}
}

// TestOriginRules pins how the origin is decided: from durable evidence only.
// Which identity this process happened to see first decides nothing (it used to;
// a pin's owner is now its chooser, conn_pin_chooser.go).
func TestOriginRules(t *testing.T) {
	var l logicalAgentState
	l.record("conv-a/sub1")
	l.record("conv-b")
	if l.isOrigin("conv-a") || l.isOrigin("conv-b") || l.isOrigin("") {
		t.Errorf("first-seen decided an origin: origin=%q", l.origin)
	}

	var none logicalAgentState
	if none.isOrigin("") || none.isOrigin("conv-a") {
		t.Error("a connection that has seen no identity has an origin")
	}

	var one logicalAgentState
	one.record("conv-x")
	one.decideOriginFromEvidence([]string{"conv-a", "conv-a/sub1", ""})
	if !one.isOrigin("conv-a") || one.isOrigin("conv-x") || one.isOrigin("conv-a/sub1") {
		t.Errorf("evidence of one conversation must decide the origin: origin=%q", one.origin)
	}
	one.record("conv-y")
	if !one.isOrigin("conv-a") {
		t.Error("a later identity replaced a decided origin")
	}

	var two logicalAgentState
	two.decideOriginFromEvidence([]string{"conv-a", "conv-b/sub1"})
	two.record("conv-a")
	if two.isOrigin("conv-a") || two.isOrigin("conv-b") || two.isOrigin("") {
		t.Errorf("evidence of two conversations must leave no origin, even for first-seen: origin=%q", two.origin)
	}
}
