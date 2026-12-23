package cli

// conn_logical_agent_seed.go — rebuilding a connection's routing from its rows
// when it re-attaches after a daemon restart.
//
// Every fact that decides where a call on this connection resolves, or whether
// it is refused, is written to session_state.db at the moment it changes
// (conn_routing_state.go), keyed by the serve's proxy session ID. The rows are the
// record; memory only caches them. So a reconnecting connection rebuilds its
// routing from those rows alone, and the result is the state the connection had
// when the daemon stopped, however long ago each row was written.
//
// What it replaces: the identities a connection had seen were guessed back from
// the rows written in the last six hours. A conversation that sat idle past that
// window while another worked dropped out of the evidence, the restarted
// connection read as unshared, and the working conversation's calls were routed
// onto the idle one's pin. No routing decision now depends on a row's age.

import (
	"slices"
	"strings"
	"time"

	"github.com/plumbkit/plumb/internal/sessionstate"
	"github.com/plumbkit/plumb/internal/stats"
)

// restoreRoutingState rebuilds this connection's routing from the rows recorded
// under proxySessionID: the identities committed to it (so a connection that was
// shared is shared again from its first call, the anonymous-write gate included),
// the conversations declared through session_start, which agents chose a root of
// their own, every refused declaration, and the contested latch. The connection
// pin, who chose it and whether it arrived unverified are read where the pin is
// attached (attachOnInit), and each agent's own pin where its shard is built
// (seedShardRootLocked).
//
// Additive, like everything it restores into: re-running it (a converged
// degraded recovery, retryRestoreIdentity) cannot loosen anything.
//
// A store that cannot be read leaves the connection under the shared-connection
// rules (multiplexesConversations) rather than under rules guessed without its
// rows: an identified agent then works only on a workspace it names itself, so
// nothing it does lands in another conversation's project. A call with no
// identity is not covered: the serve's replayed pin comes back with no record
// of who chose it, and no identities are restored to arm the anonymous-write
// gate, so such a call resolves against that pin and may write there, as it did
// before the routing state was durable. A store that could not even be
// opened at daemon start (the daemon then runs with none) is the same case, and
// the commoner one: persistence is configured, a serve presents its proxy
// session, and the rows that say how it routed are out of reach. It also marks
// the serve as connected, which is what retention keys on.
func (s *connSession) restoreRoutingState(proxySessionID string) {
	if proxySessionID == "" || !s.view().session.PersistState {
		return
	}
	if s.sessionState == nil {
		s.log().Warn("daemon: the session state database is not open, so this connection's routing cannot be restored; applying the shared-connection rules, so every agent must name its own workspace")
		s.logicalAgents.multiplexed.Store(true)
		return
	}
	if !s.namePersistEnabled(s.view()) {
		return
	}
	s.markServeSeen(proxySessionID)
	st, err := s.sessionState.LoadRoutingState(proxySessionID)
	if err != nil {
		s.log().Warn("daemon: the connection's routing state could not be read; applying the shared-connection rules, so every agent must name its own workspace", "err", err)
		s.logicalAgents.multiplexed.Store(true)
		return
	}
	s.logicalAgents.restoreRows(st)
	// The identity record's linkage is a declaration too: the record is never
	// pruned, and the connection was linked to that conversation by a session_start.
	if ext := s.view().persistedIdentity.ExternalID; ext != "" {
		s.logicalAgents.declare(ext)
	}
	for id, a := range st.Agents {
		if a.Refusal != nil {
			s.cacheDeclarationRefused(id, a.Refusal.Requested, a.Refusal.SittingOn)
		}
	}
	if st.Contested {
		s.pinContest.restoreContested()
	}
	if s.logicalAgents.count() > 1 {
		s.markSharedConnectionDetected()
	}
}

// restoreRows caches the identity facts of st: every agent the rows record is
// seen, every declared linkage is declared,
// and every agent that chose its own root is remembered as having chosen.
//
// It only ADDS, preserving the documented monotonicity of seen and declared:
// this connection may already have observed more than the rows say (an identity
// committed while the write was failing), and a narrower view must never shrink
// what is holding. Blank ids are dropped, so the connection-level agent cannot
// pose as a second identity and make a single-agent connection read as shared.
func (l *logicalAgentState) restoreRows(st sessionstate.RoutingState) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for id, a := range st.Agents {
		if strings.TrimSpace(id) == "" {
			continue
		}
		// Every agent the rows know of is an identity this connection saw, the
		// committed flag or not: an older binary writing to this database records
		// an identity without it, and under-counting would route one agent onto
		// another's pin where over-counting only isolates.
		l.seenLocked(id)
		if a.ChoseRoot {
			l.noteChoseRootLocked(id)
		}
	}
	for _, linkage := range st.Declared {
		l.declareLocked(linkage)
	}
}

// seenLocked commits id to seen. Caller holds l.mu.
func (l *logicalAgentState) seenLocked(id string) {
	if l.seen == nil {
		l.seen = make(map[string]struct{})
	}
	l.seen[id] = struct{}{}
	if l.from.IsZero() {
		l.first, l.from = id, time.Now().Truncate(time.Millisecond) // as history stores times
	}
	if l.sharedAt.IsZero() && len(l.seen) > 1 {
		l.sharedAt = time.Now()
	}
}

// blankRow says whose a history row without an agent id is, written on this connection
// at t: the caller's, another agent's, or unclear. ids are the caller's own, and owner
// says that the connection is the caller's. firstID is when the first row with an id was
// recorded, the zero time for never.
//
// Being the connection's owner is not enough: a subagent can be the first to write on it.
func (l *logicalAgentState) blankRow(t, firstID time.Time, ids []string, owner bool) (mine, unclear bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	isFirst := slices.Contains(ids, stats.SanitiseAgentID(l.first))
	switch {
	case !l.from.IsZero() && !t.Before(l.from) && (l.sharedAt.IsZero() || t.Before(l.sharedAt)):
		return isFirst, false
	case l.sharedAt.IsZero() && firstID.IsZero() && owner && (isFirst || l.first == ""):
		return true, false // nobody else was ever here
	}
	return false, true
}

// count reports how many distinct identities this connection has committed.
func (l *logicalAgentState) count() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.seen)
}
