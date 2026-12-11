package cli

// conn_repin_scope_keep.go — a connection-scoped move takes the mover's own
// conversation with it, and no other.
//
// session_start scope: "connection" moves the connection's pin on behalf of the
// identified agent that asked. It used to drag every shard that had not chosen a
// root of its own, so on a serve shared by two conversations one of them moving
// the connection retargeted the other's relative paths into its project, with
// that other conversation never having asked for anything.
//
// Now a shard of ANOTHER conversation that would have followed is KEPT where it
// is: it stops following the connection (restored), and its root is persisted as
// the agent's own row with origin sessionstate.PinSourceKept (not sticky), so a restarted
// daemon restores it there instead of seeding it from the moved pin. An agent of
// another conversation that has made calls but has no shard yet (it ran on the
// connection while it was the only identity) is given one first, at the root it
// was working in, so it is kept too. A shard at no root has nothing to keep; it
// is detached, as a new shard of another conversation would be
// (conn_agent_shard_unpinned.go). The mover's own conversation follows as before.
//
// A move with no identity behind it (the client's roots, an anonymous move a
// single-identity connection allows) keeps the old rule: every follower follows.

import (
	"context"

	"github.com/plumbkit/plumb/internal/sessionstate"
)

// connScopeMover is the conversation a connection move is made for: the
// conversation of the agent that authorised a scope: "connection" move, or ""
// for any other move of the connection.
func connScopeMover(ctx context.Context) string {
	return linkageIDOf(connScopeAgent(ctx))
}

// keepsOutOfMove reports whether a move made for mover leaves agent id where it
// is: the move is a conversation's, and id is of another one.
func keepsOutOfMove(mover, id string) bool {
	return mover != "" && linkageIDOf(id) != mover
}

// shardOtherConversations gives every agent of another conversation than mover
// that has been seen on this connection a shard, before the connection moves,
// so the move can keep it where it is working. Not with any lock held.
func (s *connSession) shardOtherConversations(mover string) {
	if mover == "" {
		return
	}
	for _, id := range s.logicalAgents.seenIDs() {
		if keepsOutOfMove(mover, id) {
			s.shardOf(id)
		}
	}
}

// keepShardLocked pins a shard that a move made for another conversation would
// have dragged to the root it holds, durably. Caller holds sh.mu, which orders
// the row against the agent's own re-pin exactly as forgetPinForAgent's is.
func (s *connSession) keepShardLocked(sh *agentShard) {
	if sh.root == "" {
		sh.detached = true
		return
	}
	sh.restored = true
	// Kept, not the shard's inherited origin: an agent that named its root has a
	// row of its own already and is never here (restored or selfPinned), so this
	// root is one it was only standing in, which must not restore sticky (#527).
	s.persistPinForAgentID(sh.id, sh.root, sh.language, sessionstate.PinSourceKept)
}

// rejoinsMoverLocked reports whether sh is an agent of the mover's conversation
// left detached at no root, because the connection's pin was not its
// conversation's when the shard was made. The mover's move makes the pin its
// conversation's, so the shard takes it as any shard of that conversation would.
// Caller holds sh.mu.
func rejoinsMoverLocked(sh *agentShard, mover string) bool {
	return mover != "" && linkageIDOf(sh.id) == mover && sh.detached && sh.root == "" &&
		!sh.selfPinned && !sh.restored && !sh.parentSeeded
}

// seenIDs is every identity committed on the connection.
func (l *logicalAgentState) seenIDs() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	ids := make([]string, 0, len(l.seen))
	for id := range l.seen {
		ids = append(ids, id)
	}
	return ids
}
