package cli

// conn_agent_shard_persist.go — a logical agent's pin on disk: the per-agent
// row under the proxy session that lets a shared connection's agent come back to
// the workspace it chose after a daemon restart.
//
// Split from conn_agent_shard.go, which owns creating and resolving a shard and
// was near the file-size cap.
//
// THE RULE for this file: a row records a root the agent itself DECLARED, and
// nothing else. Only repinAgent's move, confirmShardPin's confirmation and
// attributeConnectionPin's attribution of an explicit session_start write one;
// shardFor reads a row back as the agent's own choice and ranks it above the
// connection's current pin. A shard that was merely dragged along by the
// connection's move (followConnectionShards) holds a root nobody here chose, so
// it gets no row — and loses any it had (forgetPinForAgent), because the root
// that row names is no longer where the shard sits.

import (
	"time"

	"github.com/plumbkit/plumb/internal/identity"
	"github.com/plumbkit/plumb/internal/sessionstate"
	"github.com/plumbkit/plumb/internal/tools"
)

// persistPinForAgentID records a pin under (proxy session, agent) that the agent
// did not choose itself: a kept row (conn_repin_scope_keep.go), restored like a
// chosen one but never marked chosen. A chosen root is written with its mark by
// persistChosenPinForAgent (conn_routing_state.go).
func (s *connSession) persistPinForAgentID(id, root, language string, origin sessionstate.PinSource) {
	if id == "" || origin == sessionstate.PinSourceUnknown {
		return
	}
	v := s.view()
	if s.sessionState == nil || !v.session.PersistState || v.proxySessionID == "" || root == "" {
		return
	}
	if err := s.sessionState.UpsertPinForAgent(v.proxySessionID, id, root, language, origin); err != nil {
		s.log().Warn("daemon: persist agent pin failed", "agent", identity.Label(id), "err", err)
	}
}

// forgetPinForAgent deletes the logical agent's per-agent pin row, for a shard
// that followed the connection to a root it never chose (issue #527). Deleting
// rather than rewriting is the point: with no row a restarted shard is seeded
// from the connection's pin as it stands THEN, and keeps following it, instead of
// being restored sticky at a place the connection once took it.
//
// The caller holds the shard's mu, as persistPinForAgent's callers do: repinAgent
// writes the row under it, so a delete outside the lock could land after a re-pin
// and wipe the row of a root the agent had just chosen.
func (s *connSession) forgetPinForAgent(id string) {
	if id == "" {
		return
	}
	v := s.view()
	if s.sessionState == nil || !v.session.PersistState || v.proxySessionID == "" {
		return
	}
	if err := s.sessionState.DeletePinForAgent(v.proxySessionID, id); err != nil {
		s.log().Debug("daemon: forget agent pin failed", "err", err)
	}
}

// loadPinForAgent returns the pin a logical agent persisted under (proxy session,
// agent). ok=false when nothing is recorded, persistence is disabled, or the row
// is a legacy follower row.
//
// A row whose origin is PinSourceRoots is not returned. Nothing writes one now: a
// roots change never reaches an agent's shard, and the rule above lets only an
// agent's own session_start write a row. One with that origin was therefore
// written by a release whose followConnectionShards persisted the connection's
// root, and its roots origin with it, for a shard it had merely dragged along
// (#527). It names a root nobody chose, and restoring it would hold the agent
// where it was only ever taken to, so the agent follows the connection again, as
// it did before the row existed. This is the one reader of a row, so shardFor's
// restore and a subagent's seeding from its conversation's row skip it alike.
func (s *connSession) loadPinForAgent(id string) (root, language string, origin sessionstate.PinSource, ok bool) {
	v := s.view()
	if s.sessionState == nil || !v.session.PersistState || v.proxySessionID == "" {
		return "", "", sessionstate.PinSourceUnknown, false
	}
	root, language, origin, ok, err := s.sessionState.LoadPinForAgent(v.proxySessionID, id)
	if err != nil || !ok || root == "" || origin == sessionstate.PinSourceRoots {
		return "", "", sessionstate.PinSourceUnknown, false
	}
	return root, language, origin, true
}

// moveAgentShardLocked is repinAgent's move: the agent's choice is written to
// its row first, and only then applied to the shard. It reports whether the
// root moved (a same-root language switch does not). A failed write refuses the
// move with the shard untouched. Caller holds sh.mu.
func (s *connSession) moveAgentShardLocked(sh *agentShard, prev, root, language string, origin sessionstate.PinSource) (moved bool, err error) {
	if err := s.persistChosenPinForAgent(sh.id, root, language, origin); err != nil { // the row first
		return false, err
	}
	// The agent has CHOSEN this root (even back to the seeded one, via a
	// deliberate re-pin): from here the shard no longer follows the connection.
	sh.selfPinned = true
	sh.root = root
	sh.language = language
	sh.pinOrigin = origin
	// Not Forced, though force may have been passed: what a force overrides here is
	// this agent's OWN earlier pin, and Forced is the claim that someone else's
	// was displaced — it makes a refusal tell the caller another agent took its
	// pin, which an agent that moved itself did not suffer.
	sh.prov = tools.PinProvenance{Source: pinViaLabel(origin, pinTriggerLive), At: time.Now(), Previous: prev}
	sh.policy = s.buildAgentPolicy(root, language, sh.prov)
	// Read/write/undo state is workspace-relative, so only a MOVE invalidates
	// it. A same-root language switch changes no file — and it is reachable
	// without an override at all, since repinWorkspaceFrom passes Detect's
	// language, so a bare re-orienting session_start after `plumb enable-lsp`
	// used to wipe an agent's dirty-guard writes and undo history.
	// The connection path keeps them under the same rule.
	if root == prev {
		return false, nil
	}
	tools.ResetForWorkspaceMove(root, sh.readTracker, sh.writeTracker, sh.undoStore, sh.owedDiag)
	return true, nil
}
