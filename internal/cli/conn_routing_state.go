package cli

// conn_routing_state.go — writing the connection's routing facts at the moment
// they change, so the rows, not memory, are the record a restart rebuilds from
// (restoreRoutingState).
//
// The facts and where each is written:
//
//   - the identities committed to the connection: persistLogicalAgent, on every
//     identified call;
//   - the conversations declared through session_start: declareLogicalAgent;
//   - an agent's chosen root, and that it chose one: persistChosenPinForAgent,
//     before its shard moves;
//   - a refused declaration and its clearing: markDeclarationRefused and
//     clearDeclarationRefused;
//   - the contested latch: persistContested;
//   - the connection pin, and whether it arrived as an unverified claim:
//     persistPin; who chose it: setPinChooserLocked;
//   - that the serve is connected: markServeSeen, which retention keys on.
//
// A write that fails refuses the change it records wherever the change can be
// refused, and the change is then not made in memory either: a live explicit pin
// of the connection or of an agent, a declaration, the clearing of a refusal, and
// who chose the pin. A fact that only ever tightens routing (an identity, a
// refusal, the contested latch) is kept in memory when its write fails and the
// failure is logged: loosening the live connection to match a missing row would
// be the very misroute the row exists to prevent.

import (
	"context"
	"fmt"
	"time"

	"github.com/plumbkit/plumb/internal/sessionstate"
	"github.com/plumbkit/plumb/internal/toolerror"
	"github.com/plumbkit/plumb/internal/tools"
)

// unverifiedClaimKey marks a pin attach whose root arrived as an unauthenticated
// claim (issue #318): the serve's replayed initialize _meta pin, or a restored
// row that recorded one. The mark rides the attach's ctx, so the pin is recorded
// unverified in the same write that records it, and the view carries the mark
// from the same mutation that sets the pin.
type unverifiedClaimKey struct{}

// withUnverifiedClaim marks ctx's pin attach as an unverified claim.
func withUnverifiedClaim(ctx context.Context) context.Context {
	return context.WithValue(ctx, unverifiedClaimKey{}, true)
}

// unverifiedClaim reports whether ctx's pin attach is an unverified claim.
func unverifiedClaim(ctx context.Context) bool {
	v, _ := ctx.Value(unverifiedClaimKey{}).(bool)
	return v
}

// pinNotRecordedErr refuses an explicit pin whose row could not be written: the
// rows are what a restarted daemon routes from, and a pin they do not hold would
// come back as an older one.
func pinNotRecordedErr(scope string, err error) error {
	return toolerror.Wrap(
		fmt.Errorf("refusing this re-pin: plumb could not record the new workspace in its session state (%w), and a pin it has not recorded would not survive a daemon restart. Nothing moved; retry the call, and run `plumb doctor` if it keeps failing", err),
		toolerror.KindPinRefused,
		toolerror.ClassRetryAfterWait,
		toolerror.WithTool("session_start"),
		toolerror.WithDetail("scope", scope),
		toolerror.WithDetail("reason", "pin_not_recorded"),
	)
}

// persistChosenPinForAgent records the root agent id chose, and that it chose
// one, before its shard moves. An error refuses the move: a choice the rows do
// not hold comes back after a restart as whatever the agent was seeded with.
// With persistence off there are no rows to lose and nothing to restore, so the
// shard in memory is the only record, as it always was.
func (s *connSession) persistChosenPinForAgent(id, root, language string, origin sessionstate.PinSource) error {
	if id == "" || root == "" || origin == sessionstate.PinSourceUnknown {
		return nil
	}
	v := s.view()
	if !s.namePersistEnabled(v) {
		return nil
	}
	pin := sessionstate.PinRow{Workspace: root, Language: language, Source: origin}
	if err := s.sessionState.UpsertChosenPinForAgent(v.proxySessionID, id, pin); err != nil {
		s.log().Warn("daemon: recording an agent's chosen workspace failed; not moving it", "agent", logicalAgentLabel(id), "root", root, "err", err)
		return pinNotRecordedErr("agent", err)
	}
	s.logicalAgents.noteChoseRoot(id)
	return nil
}

// persistContested records the contested latch the moment it fires. The latch
// only tightens, so memory keeps it whether or not the row lands.
func (s *connSession) persistContested(v *sessionView) {
	if s.sessionState == nil || !v.session.PersistState || v.proxySessionID == "" {
		return
	}
	if err := s.sessionState.MarkContested(v.proxySessionID); err != nil {
		s.log().Warn("daemon: recording the contested connection pin failed", "err", err)
	}
}

// markServeSeen records that this connection's serve is connected now. Retention
// keys on it (sessionstate.Prune): a serve's rows are reclaimed only once it has
// been gone for the whole TTL, and then all together.
func (s *connSession) markServeSeen(proxySessionID string) {
	if s.sessionState == nil || proxySessionID == "" {
		return
	}
	if err := s.sessionState.MarkConnected(proxySessionID, time.Now()); err != nil {
		s.log().Debug("daemon: recording that the serve is connected failed", "err", err)
	}
}

// markServeGone stamps the serve's last-seen time as the connection closes, so
// the TTL runs from when it left rather than from the reaper's last pass.
func (s *connSession) markServeGone() {
	if v := s.view(); s.namePersistEnabled(v) {
		s.markServeSeen(v.proxySessionID)
	}
}

// noteChoseRoot caches that agent id chose a root of its own.
func (l *logicalAgentState) noteChoseRoot(id string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.noteChoseRootLocked(id)
}

// noteChoseRootLocked is noteChoseRoot for a caller holding l.mu.
func (l *logicalAgentState) noteChoseRootLocked(id string) {
	if id == "" {
		return
	}
	if l.choseRoot == nil {
		l.choseRoot = make(map[string]struct{})
	}
	l.choseRoot[id] = struct{}{}
}

// choseRootOf reports whether agent id chose a root of its own.
func (l *logicalAgentState) choseRootOf(id string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	_, ok := l.choseRoot[id]
	return ok
}

// refuseLostChoiceLocked leaves a NEW shard sh with no workspace, so its
// path-bearing calls are refused with the remedy (unpinnedAgentErr), when its
// agent, or the conversation a subagent belongs to, chose a root that no row now
// restores: the row was deleted, or its root no longer resolves to itself (a
// removed worktree). The seed it would otherwise keep is the connection's pin or
// nothing anybody chose for it, and resolving the agent there is the misroute a
// refusal prevents; its next session_start lands, as an agent's first does.
//
// Runs last in seedShardRootLocked, after the restores it judges. Caller holds
// s.shardsMu.
func (s *connSession) refuseLostChoiceLocked(sh *agentShard) {
	if sh.restored || sh.parentSeeded || (sh.detached && sh.root == "") || !s.namePersistEnabled(s.view()) {
		return
	}
	lost := s.logicalAgents.choseRootOf(sh.id)
	if linkage := linkageIDOf(sh.id); !lost && linkage != sh.id {
		lost = s.logicalAgents.choseRootOf(linkage) && !s.parentHoldsChoiceLocked(linkage)
	}
	if !lost {
		return
	}
	sh.detached = true
	sh.root, sh.language = "", ""
	sh.pinOrigin = sessionstate.PinSourceUnknown
	sh.prov = tools.PinProvenance{}
}

// parentHoldsChoiceLocked reports whether conversation linkage's shard is in
// memory holding a root it chose or restored, which seedFromParentLocked has
// then handed on. Caller holds s.shardsMu; the parent's mu is taken beneath it.
func (s *connSession) parentHoldsChoiceLocked(linkage string) bool {
	parent, ok := s.shards[linkage]
	if !ok {
		return false
	}
	parent.mu.RLock()
	defer parent.mu.RUnlock()
	return (parent.selfPinned || parent.restored) && parent.root != ""
}
