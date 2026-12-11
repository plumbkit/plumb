package sessionstate

// agents.go — queries about the LOGICAL AGENTS multiplexed over one proxy
// session, as opposed to the session's own pins and reads in db.go.
//
// A connection's agent set is durable evidence: it is what lets a reconnecting
// daemon know a connection was shared before it restarted, and therefore keep
// the fail-closed ceiling armed from the first call rather than the second
// declaration.

import (
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// RecordLogicalAgent durably notes that logicalAgentID was observed on this
// connection, whichever channel declared it: an attach-time session_id, a
// per-call _meta stamp, or session_start's own argument.
//
// It exists because the obvious durable source — a pinned_workspace row — is
// written only when an agent's own session_start NAMED a workspace. A subagent
// that stamps its calls and inherits the connection's pin never wrote one, so
// reading pins alone made the common topology (a coordinator that named a
// workspace, a subagent that did not) come back from a restart looking
// single-agent. nil-safe; blank ids are dropped, since the connection-level
// agent is not a logical agent.
//
// It also COMMITS the identity: the row's committed flag is the durable copy of
// the connection's identity set, which only grows, so a reconnecting connection
// is shared again exactly when it was shared before (see LoadRoutingState). A
// row created by another writer (a roster name) is not committed until this
// runs for it.
func (s *Store) RecordLogicalAgent(proxySessionID, logicalAgentID string) error {
	if s == nil || proxySessionID == "" || logicalAgentID == "" {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.Exec(
		`INSERT INTO logical_agent (proxy_session_id, logical_agent_id, updated_at, committed)
		 VALUES (?, ?, ?, 1)
		 ON CONFLICT(proxy_session_id, logical_agent_id)
		 DO UPDATE SET updated_at=excluded.updated_at, committed=1`,
		proxySessionID, logicalAgentID, time.Now().UnixMilli(),
	)
	if err != nil {
		return fmt.Errorf("sessionstate: record logical agent: %w", err)
	}
	return nil
}

// RosterIdentity is the session row one logical agent holds on a shared
// connection: the name peers address it by and the session ID its mail is bound
// to.
type RosterIdentity struct {
	// Name and SessionID are both set on any identity this package returns.
	Name      string
	SessionID string
}

// RecordRosterIdentity durably notes the name and session ID the agent
// logicalAgentID holds on this connection, so a reconnecting proxy (the same
// proxySessionID) can give it back to that agent and nobody else (#526).
//
// An upsert on the same key RecordLogicalAgent uses, so it fills the columns on
// a row that was already observed and creates the row when it was not.
// nil-safe; a blank key or identity is dropped, because a half-recorded identity
// would reserve a name no session could ever claim.
func (s *Store) RecordRosterIdentity(proxySessionID, logicalAgentID, name, sessionID string) error {
	if s == nil || proxySessionID == "" || logicalAgentID == "" || name == "" || sessionID == "" {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.Exec(
		`INSERT INTO logical_agent (proxy_session_id, logical_agent_id, updated_at, roster_name, roster_session_id)
		 VALUES (?, ?, ?, ?, ?)
		 ON CONFLICT(proxy_session_id, logical_agent_id)
		 DO UPDATE SET updated_at=excluded.updated_at,
		               roster_name=excluded.roster_name,
		               roster_session_id=excluded.roster_session_id`,
		proxySessionID, logicalAgentID, time.Now().UnixMilli(), name, sessionID,
	)
	if err != nil {
		return fmt.Errorf("sessionstate: record roster identity: %w", err)
	}
	return nil
}

// RosterIdentityFor returns the identity logicalAgentID held under THIS proxy
// session, and false when none was recorded. nil-safe.
//
// Both halves of the key are required and are the whole authorisation: the proxy
// session ID is the secret only the serve process holds, so a different proxy
// session stamping the same agent id finds nothing here. The agent id alone is a
// string a model can type, and selects nothing.
func (s *Store) RosterIdentityFor(proxySessionID, logicalAgentID string) (RosterIdentity, bool, error) {
	if s == nil || proxySessionID == "" || logicalAgentID == "" {
		return RosterIdentity{}, false, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var r RosterIdentity
	err := s.db.QueryRow(
		`SELECT roster_name, roster_session_id FROM logical_agent
		   WHERE proxy_session_id=? AND logical_agent_id=? AND roster_name<>'' AND roster_session_id<>''`,
		proxySessionID, logicalAgentID,
	).Scan(&r.Name, &r.SessionID)
	if errors.Is(err, sql.ErrNoRows) {
		return RosterIdentity{}, false, nil
	}
	if err != nil {
		return RosterIdentity{}, false, fmt.Errorf("sessionstate: load roster identity: %w", err)
	}
	return r, true, nil
}

// BackdateLogicalAgents ages every declaration under a proxy session, for tests
// that need to distinguish history from concurrency without sleeping.
func (s *Store) BackdateLogicalAgents(proxySessionID string, to time.Time) error {
	if s == nil || proxySessionID == "" {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, err := s.db.Exec(`UPDATE logical_agent SET updated_at=? WHERE proxy_session_id=?`, to.UnixMilli(), proxySessionID); err != nil {
		return fmt.Errorf("sessionstate: backdate logical agents: %w", err)
	}
	if _, err := s.db.Exec(`UPDATE pinned_workspace SET updated_at=? WHERE proxy_session_id=?`, to.UnixMilli(), proxySessionID); err != nil {
		return fmt.Errorf("sessionstate: backdate pins: %w", err)
	}
	if _, err := s.db.Exec(`UPDATE declared_linkage SET updated_at=? WHERE proxy_session_id=?`, to.UnixMilli(), proxySessionID); err != nil {
		return fmt.Errorf("sessionstate: backdate declarations: %w", err)
	}
	return nil
}

// LogicalAgentIDsFor returns the distinct logical-agent IDs that have recorded
// a pin under proxySessionID — the durable evidence of how many agents were
// multiplexed over this connection before a restart.
//
// The connection-level agent (logical_agent_id = ”) is excluded: it is not a
// logical agent, and counting it would make a single-agent connection read as
// shared. nil-safe; an empty result means "no evidence", never "not shared".
func (s *Store) LogicalAgentIDsFor(proxySessionID string, since time.Time) ([]string, error) {
	if s == nil || proxySessionID == "" {
		return nil, nil
	}
	cutoff := since.UnixMilli()
	s.mu.Lock()
	defer s.mu.Unlock()
	// Both sources, unioned: logical_agent is the declaration record and
	// pinned_workspace the pin record, and a database written before v8 has
	// only the latter. Reading just one of them under-counts — which, for a
	// gate that fails closed, means failing OPEN.
	rows, err := s.db.Query(
		`SELECT logical_agent_id FROM logical_agent
		   WHERE proxy_session_id=? AND logical_agent_id<>'' AND updated_at>=?
		 UNION
		 SELECT logical_agent_id FROM pinned_workspace
		   WHERE proxy_session_id=? AND logical_agent_id<>'' AND updated_at>=?`,
		proxySessionID, cutoff, proxySessionID, cutoff,
	)
	if err != nil {
		return nil, fmt.Errorf("sessionstate: list logical agents: %w", err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("sessionstate: scan logical agent: %w", err)
		}
		out = append(out, id)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("sessionstate: list logical agents: %w", err)
	}
	return out, nil
}

// RecordDeclaredLinkage durably notes that the conversation linkage declared
// itself on this connection through session_start (issue #513). It is the
// evidence that lets a reconnecting daemon keep admitting that conversation's
// stamped writes instead of refusing them as undeclared. Refreshed on every
// declaration, so a conversation that re-orients keeps its row young against
// Prune. nil-safe; blank values are dropped.
func (s *Store) RecordDeclaredLinkage(proxySessionID, linkage string) error {
	if s == nil || proxySessionID == "" || linkage == "" {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.Exec(
		`INSERT INTO declared_linkage (proxy_session_id, linkage, updated_at)
		 VALUES (?, ?, ?)
		 ON CONFLICT(proxy_session_id, linkage)
		 DO UPDATE SET updated_at=excluded.updated_at`,
		proxySessionID, linkage, time.Now().UnixMilli(),
	)
	if err != nil {
		return fmt.Errorf("sessionstate: record declared linkage: %w", err)
	}
	return nil
}

// TouchDeclaredLinkage refreshes an EXISTING declaration's timestamp, so a
// conversation that keeps working stays ahead of Prune. It never inserts: an
// admitted call is not a declaration, and a row Prune already reclaimed stays
// gone until session_start declares again. nil-safe.
func (s *Store) TouchDeclaredLinkage(proxySessionID, linkage string) error {
	if s == nil || proxySessionID == "" || linkage == "" {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, err := s.db.Exec(`UPDATE declared_linkage SET updated_at=? WHERE proxy_session_id=? AND linkage=?`,
		time.Now().UnixMilli(), proxySessionID, linkage); err != nil {
		return fmt.Errorf("sessionstate: touch declared linkage: %w", err)
	}
	return nil
}

// DeclaredLinkagesFor returns every linkage declared under proxySessionID that
// Prune has not yet reclaimed. nil-safe; an empty result means "no evidence".
func (s *Store) DeclaredLinkagesFor(proxySessionID string) ([]string, error) {
	if s == nil || proxySessionID == "" {
		return nil, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	rows, err := s.db.Query(
		`SELECT linkage FROM declared_linkage WHERE proxy_session_id=? AND linkage<>''`,
		proxySessionID,
	)
	if err != nil {
		return nil, fmt.Errorf("sessionstate: list declared linkages: %w", err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var l string
		if err := rows.Scan(&l); err != nil {
			return nil, fmt.Errorf("sessionstate: scan declared linkage: %w", err)
		}
		out = append(out, l)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("sessionstate: list declared linkages: %w", err)
	}
	return out, nil
}
