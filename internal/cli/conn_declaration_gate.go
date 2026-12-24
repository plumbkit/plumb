package cli

// conn_declaration_gate.go — when a shard workspace pin cannot move, and what
// the daemon does about it.
//
// Split from conn_agent_shard.go (same package, no API change) to keep each file
// under the ~600-line cap. Three concerns live here: the two RULES that decide
// whether a seeded shard may be corrected (correctsSeededRoot) or has settled on
// its root (confirmShardPin), and the MARKER a per-agent refusal leaves behind
// (connSession.pendingDecl), which is what stops a refused agent
// resolving path-bearing calls inside a root it never chose.

import (
	"github.com/plumbkit/plumb/internal/identity"
	"github.com/plumbkit/plumb/internal/paths"
	"github.com/plumbkit/plumb/internal/sessionstate"
)

// markDeclarationRefused records that agentID's explicit declaration of
// requested was refused while its shard still sat on sittingOn, in memory and in
// its row, so the refusal survives a daemon restart (restoreRoutingState). The
// marker only tightens, so memory keeps it whether or not the row lands.
func (s *connSession) markDeclarationRefused(agentID, requested, sittingOn string) {
	if agentID == "" || requested == "" {
		return
	}
	r := sessionstate.DeclarationRefusal{Requested: requested, SittingOn: sittingOn}
	s.pendingDecl.Set(agentID, r)
	if v := s.view(); s.namePersistEnabled(v) {
		if err := s.sessionState.RecordDeclarationRefusal(v.proxySessionID, agentID, r); err != nil {
			s.log().Warn("daemon: recording a refused declaration failed", "agent", identity.Label(agentID), "err", err)
		}
	}
}

// clearDeclarationRefused drops agentID's pending marker. Called wherever the
// agent's workspace question is actually SETTLED — its declaration lands (at
// either scope), or its shard is re-seeded onto the very root it asked for. A
// marker that outlived its cause would refuse calls that are safe again, so
// every settling path clears it rather than leaving it to expire.
//
// The row goes first. If it cannot be deleted the marker stays in memory too:
// the agent keeps being refused with the remedy, rather than being admitted now
// and refused again after the next restart by a row nobody cleared.
func (s *connSession) clearDeclarationRefused(agentID string) {
	if _, ok := s.pendingDecl.For(agentID); !ok {
		return
	}
	if v := s.view(); s.namePersistEnabled(v) {
		if err := s.sessionState.ClearDeclarationRefusal(v.proxySessionID, agentID); err != nil {
			s.log().Warn("daemon: clearing a refused declaration failed; keeping it", "agent", identity.Label(agentID), "err", err)
			return
		}
	}
	s.pendingDecl.Clear(agentID)
}

// correctsSeededRoot reports whether a re-pin from prev to root is an agent
// CORRECTING a workspace it never chose, rather than drifting off one it did.
//
// Two conditions, and both are load-bearing. The shard must not be self-pinned:
// a root the agent actually named is its own choice, and moving off one still
// takes force: true. And the two roots must be the same tree — one contains the
// other — which is the reported shape, a git worktree at .claude/worktrees/<name>
// inside its parent checkout. That containment is also why the drift was SILENT:
// the same relative path exists in both roots, so a workspace-relative call
// resolving against the wrong one returned a plausible file rather than a
// boundary error. An unrelated workspace has neither property and is refused.
//
// Called with sh.mu held, hence the plain bool rather than a shard method.
//
// Both roots are canonical by the time they reach repinAgent — Detect and
// SynthesiseRoot resolve symlinks (issue #263), and a shard's root came through
// the same lane — so the lexical prefix test in paths.Within is sound here.
func correctsSeededRoot(selfPinned bool, prev, root string) bool {
	if selfPinned {
		return false
	}
	return paths.Within(root, prev) || paths.Within(prev, root)
}

// confirmShardPin records that this agent deliberately named the root its shard
// already holds. The per-agent counterpart of attachOrRepinTo's same-root
// promotion branch: no root moves, so the read/write/undo state and the pin
// itself stand, and only the ownership facts are upgraded — the shard stops
// following the connection, and the guard above starts protecting it.
//
// Persisted before it is set, because a shard is otherwise only written down
// when repinAgent MOVES it: a choice held in memory alone would evaporate on the
// next daemon restart, when the shard re-seeds and the agent is back where it
// started. A write that fails is returned, and the shard is left as it was.
//
// Only an explicit session_start confirms: no other origin reaches repinAgent
// with an identified caller today, and gating it here keeps that true if one
// ever does. Called with sh.mu held, so the persist runs in the documented lock
// order (sh.mu outside, s.mu innermost) exactly as the move path's does.
func (s *connSession) confirmShardPin(sh *agentShard, root, language string, origin sessionstate.PinSource) error {
	if origin != sessionstate.PinSourceSessionStart || sh.selfPinned {
		return nil
	}
	if err := s.persistChosenPinForAgent(sh.id, root, language, origin); err != nil {
		return err
	}
	sh.selfPinned = true
	sh.pinOrigin = origin
	// Rebuilt so a boundary refusal quotes the upgraded label, as the connection's
	// same-root promotion rebuilds its own policy.
	sh.prov = confirmedProvenance(sh.prov, origin)
	sh.policy = s.buildAgentPolicy(root, language, sh.prov)
	return nil
}
