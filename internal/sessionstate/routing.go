package sessionstate

// routing.go — the durable record of every fact that decides where a call on a
// connection resolves, or whether it is refused.
//
// The daemon used to hold several of those facts only in memory and guess them
// back after a restart: which identities a connection had committed, whether an
// agent had chosen its own root, which agent set the connection's pin, and
// which declarations were refused. A guess is a routing decision nobody made,
// and one of them put a conversation onto another conversation's pin. Each fact
// is now written here at the moment it changes, keyed by (proxy session ID,
// logical agent ID), and memory may only cache it: a reconnecting connection
// rebuilds its routing from LoadRoutingState alone.
//
// The proxy session ID is the serve process's own unguessable secret, so the
// rows a connection reads back are the rows that connection wrote.

import (
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// PinRow is a persisted pin, the connection's own or one logical agent's.
type PinRow struct {
	Workspace string
	Language  string
	Source    PinSource
	// ChosenBy is who set the connection's pin (the conversation, or
	// PinChooserAnonymous), "" when nobody chose it; see SetPinChooser. Only the
	// connection-level row carries one. A move writes it with the pin, in the
	// same statement, so no reader sees a moved pin without its chooser. On a
	// read it is the chooser of THIS root only (chooserColumn).
	ChosenBy string
	// Unverified marks a pin that arrived over the serve proxy's unauthenticated
	// initialize _meta channel (issue #318). It keeps the pin's rank, and
	// withholds the home-containment exemption an explicit session_start gets.
	Unverified bool
}

// DeclarationRefusal is one logical agent's refused workspace declaration: the
// root it asked for, and the root its shard still held, one it never chose.
type DeclarationRefusal struct {
	Requested string
	SittingOn string
}

// AgentRouting is what the database holds about one logical agent.
type AgentRouting struct {
	// Committed: the identity was committed to the connection's identity set,
	// which only grows. Two committed identities make the connection shared.
	Committed bool
	// ChoseRoot: the agent chose its own root (a move or a confirmation through
	// its own explicit session_start). A shard whose agent chose is never
	// dragged by a move of the connection's pin, and an agent that chose a root
	// but has no pin row left must not be resolved against anybody else's.
	ChoseRoot bool
	// Pin is the agent's own pin row, nil when it has none.
	Pin *PinRow
	// Refusal is the agent's pending refused declaration, nil when none.
	Refusal *DeclarationRefusal
}

// RoutingState is everything the database holds about routing on one
// connection, read in one transaction so the parts agree with each other.
type RoutingState struct {
	// ConnectionPin is the connection-level pin row, nil when none.
	ConnectionPin *PinRow
	// Contested latches once the connection's pin has been force-taken between
	// projects repeatedly; it never decays.
	Contested bool
	// Agents is keyed by logical agent ID.
	Agents map[string]AgentRouting
	// Declared lists the conversation linkages that declared themselves through
	// session_start on this connection.
	Declared []string
}

// migrateV14 adds the durable routing state.
//
// Additive and forward-only, so an older binary reads the database it knows and
// ignores the rest. Idempotent in its own right (column checks and IF NOT
// EXISTS), not only through the version stamp, and run inside the step's
// transaction, so a failure part-way leaves none of it.
//
// The back-fills choose the direction that refuses rather than misroutes when
// the history cannot say:
//
//   - Every logical_agent row that exists is committed. Before this column the
//     table recorded every identity observed on the connection, so a row is an
//     identity that was committed; the rare row written only for a roster name
//     can at worst make a connection read as shared, which isolates and refuses,
//     where under-counting would route one agent onto another's pin.
//   - A per-agent pin row written before v8 is evidence of an agent too (it was
//     read UNION-ed with logical_agent until now), so it is folded in.
//   - An agent whose own pin row carries session_start origin chose its root:
//     only its own session_start writes such a row.
//   - A serve's last-seen time starts at its newest row, so retention at upgrade
//     is what it was.
//   - Every existing chooser is bound to the root its row holds (chosen_root):
//     until now nothing could tell them apart. From here a chooser counts only
//     for the root it was recorded with, so one an older binary left behind when
//     it moved the pin (it does not know chosen_by) is not read as the new
//     root's.
func migrateV14(tx *sql.Tx) error {
	adds := []struct{ table, column, decl string }{
		{"logical_agent", "committed", "INTEGER NOT NULL DEFAULT 0"},
		{"logical_agent", "chose_root", "INTEGER NOT NULL DEFAULT 0"},
		{"pinned_workspace", "unverified", "INTEGER NOT NULL DEFAULT 0"},
		{"pinned_workspace", "chosen_root", "TEXT NOT NULL DEFAULT ''"},
	}
	for _, a := range adds {
		have, err := columnExists(tx, a.table, a.column)
		if err != nil {
			return fmt.Errorf("sessionstate: migrate v14 (%s.%s): %w", a.table, a.column, err)
		}
		if have {
			continue
		}
		// table, column and decl come from the literal list above, never from a caller.
		if _, err := tx.Exec(`ALTER TABLE ` + a.table + ` ADD COLUMN ` + a.column + ` ` + a.decl); err != nil { //nolint:gosec // G202: identifiers are constants from the list above
			return fmt.Errorf("sessionstate: migrate v14 (%s.%s): %w", a.table, a.column, err)
		}
	}
	stmts := []string{
		`CREATE TABLE IF NOT EXISTS declaration_refusal (
    proxy_session_id TEXT    NOT NULL,
    logical_agent_id TEXT    NOT NULL,
    requested        TEXT    NOT NULL,
    sitting_on       TEXT    NOT NULL DEFAULT '',
    updated_at       INTEGER NOT NULL,
    PRIMARY KEY (proxy_session_id, logical_agent_id)
) WITHOUT ROWID`,
		`CREATE TABLE IF NOT EXISTS connection_state (
    proxy_session_id TEXT    NOT NULL PRIMARY KEY,
    contested        INTEGER NOT NULL DEFAULT 0,
    last_seen_at     INTEGER NOT NULL,
    updated_at       INTEGER NOT NULL
) WITHOUT ROWID`,
		`UPDATE pinned_workspace SET chosen_root = workspace WHERE chosen_root = ''`,
		`UPDATE logical_agent SET committed = 1`,
		`INSERT OR IGNORE INTO logical_agent (proxy_session_id, logical_agent_id, updated_at, committed)
    SELECT proxy_session_id, logical_agent_id, MAX(updated_at), 1 FROM pinned_workspace
     WHERE logical_agent_id <> '' GROUP BY proxy_session_id, logical_agent_id`,
		`UPDATE logical_agent SET chose_root = 1
  WHERE EXISTS (SELECT 1 FROM pinned_workspace p
                 WHERE p.proxy_session_id = logical_agent.proxy_session_id
                   AND p.logical_agent_id = logical_agent.logical_agent_id
                   AND p.source = 'session_start')`,
		`INSERT OR IGNORE INTO connection_state (proxy_session_id, last_seen_at, updated_at)
    SELECT proxy_session_id, MAX(at), MAX(at) FROM (` + lastActivityUnion + `) GROUP BY proxy_session_id`,
	}
	for _, q := range stmts {
		if _, err := tx.Exec(q); err != nil {
			return fmt.Errorf("sessionstate: migrate v14 (routing state): %w", err)
		}
	}
	return nil
}

// lastActivityUnion lists, for every expendable table, each proxy session's
// newest row as (proxy_session_id, at). connection_state is deliberately not in
// it: the migration seeds that table from this, and Prune adds it itself.
const lastActivityUnion = `
SELECT proxy_session_id, MAX(updated_at) AS at FROM read_tracking GROUP BY proxy_session_id
UNION ALL SELECT proxy_session_id, MAX(updated_at) FROM pinned_workspace GROUP BY proxy_session_id
UNION ALL SELECT proxy_session_id, MAX(updated_at) FROM logical_agent GROUP BY proxy_session_id
UNION ALL SELECT proxy_session_id, MAX(updated_at) FROM declared_linkage GROUP BY proxy_session_id`

// UpsertConnectionPin records the connection-level pin, whether it arrived
// unverified and who chose it (on a move, or on the same root when it had no
// chooser and this write names one; see upsertPinRow), all in one statement. A
// session_start pin whose chooser the caller cannot name (a replay restored with
// no row, or a move recorded without one) is recorded as the anonymous chooser's:
// a deliberate pin is somebody's, and a conversation that cannot show it was
// theirs must not adopt it as the pin nobody chose. nil-safe; a no-op without a
// proxy session ID or workspace.
func (s *Store) UpsertConnectionPin(proxySessionID string, pin PinRow) error {
	if s == nil || proxySessionID == "" || pin.Workspace == "" {
		return nil
	}
	named := pin.ChosenBy
	if pin.Source == PinSourceSessionStart && pin.ChosenBy == "" {
		pin.ChosenBy = PinChooserAnonymous
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := upsertPinRow(s.db, proxySessionID, "", pin, named); err != nil {
		return fmt.Errorf("sessionstate: upsert connection pin: %w", err)
	}
	return nil
}

// UpsertChosenPinForAgent records a root the agent chose itself: its pin row and
// the fact that it chose, in one transaction, so a reader never sees one without
// the other. The committed flag is left as it is. nil-safe; a no-op without a
// proxy session ID, agent ID or workspace.
func (s *Store) UpsertChosenPinForAgent(proxySessionID, logicalAgentID string, pin PinRow) error {
	if s == nil || proxySessionID == "" || logicalAgentID == "" || pin.Workspace == "" {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return withTx(s.db, "upsert chosen agent pin", func(tx *sql.Tx) error {
		if err := upsertPinRow(tx, proxySessionID, logicalAgentID, pin, ""); err != nil {
			return err
		}
		_, err := tx.Exec(
			`INSERT INTO logical_agent (proxy_session_id, logical_agent_id, updated_at, chose_root)
			 VALUES (?, ?, ?, 1)
			 ON CONFLICT(proxy_session_id, logical_agent_id)
			 DO UPDATE SET chose_root=1, updated_at=excluded.updated_at`,
			proxySessionID, logicalAgentID, time.Now().UnixMilli(),
		)
		return err
	})
}

// RecordDeclarationRefusal records that the agent's explicit declaration of
// requested was refused while its shard sat on sittingOn, replacing any earlier
// refusal of the same agent. nil-safe; blank keys or a blank request are
// dropped.
func (s *Store) RecordDeclarationRefusal(proxySessionID, logicalAgentID string, r DeclarationRefusal) error {
	if s == nil || proxySessionID == "" || logicalAgentID == "" || r.Requested == "" {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.Exec(
		`INSERT INTO declaration_refusal (proxy_session_id, logical_agent_id, requested, sitting_on, updated_at)
		 VALUES (?, ?, ?, ?, ?)
		 ON CONFLICT(proxy_session_id, logical_agent_id)
		 DO UPDATE SET requested=excluded.requested, sitting_on=excluded.sitting_on, updated_at=excluded.updated_at`,
		proxySessionID, logicalAgentID, r.Requested, r.SittingOn, time.Now().UnixMilli(),
	)
	if err != nil {
		return fmt.Errorf("sessionstate: record declaration refusal: %w", err)
	}
	return nil
}

// ClearDeclarationRefusal drops the agent's pending refusal once its workspace
// question is settled. nil-safe.
func (s *Store) ClearDeclarationRefusal(proxySessionID, logicalAgentID string) error {
	if s == nil || proxySessionID == "" || logicalAgentID == "" {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, err := s.db.Exec(`DELETE FROM declaration_refusal WHERE proxy_session_id=? AND logical_agent_id=?`,
		proxySessionID, logicalAgentID); err != nil {
		return fmt.Errorf("sessionstate: clear declaration refusal: %w", err)
	}
	return nil
}

// MarkContested latches the connection's contested verdict. nil-safe.
func (s *Store) MarkContested(proxySessionID string) error {
	if s == nil || proxySessionID == "" {
		return nil
	}
	now := time.Now().UnixMilli()
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, err := s.db.Exec(
		`INSERT INTO connection_state (proxy_session_id, contested, last_seen_at, updated_at)
		 VALUES (?, 1, ?, ?)
		 ON CONFLICT(proxy_session_id) DO UPDATE SET contested=1, updated_at=excluded.updated_at`,
		proxySessionID, now, now); err != nil {
		return fmt.Errorf("sessionstate: mark contested: %w", err)
	}
	return nil
}

// MarkConnected records that the serve holding proxySessionID was connected at
// at. Retention keys on it: a serve's rows are reclaimed only once it has not
// been seen for the TTL (see Prune). nil-safe.
func (s *Store) MarkConnected(proxySessionID string, at time.Time) error {
	if s == nil || proxySessionID == "" {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := markConnected(s.db, proxySessionID, at); err != nil {
		return fmt.Errorf("sessionstate: mark connected: %w", err)
	}
	return nil
}

// LoadRoutingState reads every routing fact recorded under proxySessionID in one
// transaction. nil-safe; an unknown proxy session reads as an empty state.
func (s *Store) LoadRoutingState(proxySessionID string) (RoutingState, error) {
	st := RoutingState{Agents: map[string]AgentRouting{}}
	if s == nil || proxySessionID == "" {
		return st, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	err := withTx(s.db, "load routing state", func(tx *sql.Tx) error {
		for _, load := range []func(*sql.Tx, string, *RoutingState) error{
			loadPinRows, loadAgentRows, loadRefusalRows, loadDeclaredRows, loadConnectionRow,
		} {
			if err := load(tx, proxySessionID, &st); err != nil {
				return err
			}
		}
		return nil
	})
	return st, err
}

type execer interface {
	Exec(query string, args ...any) (sql.Result, error)
}

// upsertPinRow writes one pin row. Who chose the pin is a fact about one root,
// written in the same statement as the pin:
//
//   - A move records pin.ChosenBy, bound to the new root.
//   - A write to the same root keeps the chooser bound to it, except where it has
//     none (empty, or bound to another root by an older binary) and the write
//     names one (named): a pin promoted from roots to session_start on the same
//     root is then recorded as chosen in the promotion's own write, never left
//     reading as nobody's until a second statement lands. A write that names
//     nobody (a restore) leaves the row's chooser as it is.
func upsertPinRow(db execer, proxySessionID, logicalAgentID string, pin PinRow, named string) error {
	_, err := db.Exec(
		`INSERT INTO pinned_workspace (proxy_session_id, logical_agent_id, workspace, language, source, unverified, chosen_by, chosen_root, updated_at)
		 VALUES (?1, ?2, ?3, ?4, ?5, ?6, ?7, ?3, ?8)
		 ON CONFLICT(proxy_session_id, logical_agent_id)
		 DO UPDATE SET chosen_by=CASE WHEN pinned_workspace.workspace<>excluded.workspace THEN excluded.chosen_by
		                              WHEN ?9<>'' AND (pinned_workspace.chosen_by='' OR pinned_workspace.chosen_root<>pinned_workspace.workspace) THEN ?9
		                              ELSE pinned_workspace.chosen_by END,
		               chosen_root=CASE WHEN pinned_workspace.workspace<>excluded.workspace THEN excluded.chosen_root
		                                WHEN ?9<>'' AND (pinned_workspace.chosen_by='' OR pinned_workspace.chosen_root<>pinned_workspace.workspace) THEN excluded.workspace
		                                ELSE pinned_workspace.chosen_root END,
		               workspace=excluded.workspace, language=excluded.language, source=excluded.source,
		               unverified=excluded.unverified, updated_at=excluded.updated_at`,
		proxySessionID, logicalAgentID, pin.Workspace, pin.Language, string(pin.Source), boolInt(pin.Unverified), pin.ChosenBy, time.Now().UnixMilli(), named,
	)
	return err
}

// chooserColumn reads chosen_by as the chooser of the row's CURRENT root. A
// chooser recorded for another root (an older binary moved the pin and left it)
// is unknown: for a session_start pin that is the anonymous chooser, since a
// deliberate pin is somebody's and no conversation can show it was theirs; for
// any other pin, nobody.
const chooserColumn = `CASE WHEN chosen_root = workspace THEN chosen_by
            WHEN source = 'session_start' THEN '` + PinChooserAnonymous + `' ELSE '' END`

func markConnected(db execer, proxySessionID string, at time.Time) error {
	_, err := db.Exec(
		`INSERT INTO connection_state (proxy_session_id, last_seen_at, updated_at) VALUES (?, ?, ?)
		 ON CONFLICT(proxy_session_id) DO UPDATE SET last_seen_at=MAX(last_seen_at, excluded.last_seen_at)`,
		proxySessionID, at.UnixMilli(), at.UnixMilli())
	return err
}

func withTx(db *sql.DB, what string, fn func(*sql.Tx) error) error {
	tx, err := db.Begin()
	if err != nil {
		return fmt.Errorf("sessionstate: %s: %w", what, err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := fn(tx); err != nil {
		return fmt.Errorf("sessionstate: %s: %w", what, err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("sessionstate: %s: %w", what, err)
	}
	return nil
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

func loadPinRows(tx *sql.Tx, proxy string, st *RoutingState) error {
	rows, err := tx.Query(`SELECT logical_agent_id, workspace, language, source, `+chooserColumn+`, unverified
	                         FROM pinned_workspace WHERE proxy_session_id=?`, proxy)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var agent, src string
		var unverified int
		p := PinRow{}
		if err := rows.Scan(&agent, &p.Workspace, &p.Language, &src, &p.ChosenBy, &unverified); err != nil {
			return err
		}
		p.Source, p.Unverified = PinSource(src), unverified != 0
		if agent == "" {
			st.ConnectionPin = &p
			continue
		}
		a := st.Agents[agent]
		a.Pin = &p
		st.Agents[agent] = a
	}
	return rows.Err()
}

func loadAgentRows(tx *sql.Tx, proxy string, st *RoutingState) error {
	rows, err := tx.Query(`SELECT logical_agent_id, committed, chose_root FROM logical_agent
	                         WHERE proxy_session_id=? AND logical_agent_id<>''`, proxy)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var agent string
		var committed, chose int
		if err := rows.Scan(&agent, &committed, &chose); err != nil {
			return err
		}
		a := st.Agents[agent]
		a.Committed, a.ChoseRoot = committed != 0, chose != 0
		st.Agents[agent] = a
	}
	return rows.Err()
}

func loadRefusalRows(tx *sql.Tx, proxy string, st *RoutingState) error {
	rows, err := tx.Query(`SELECT logical_agent_id, requested, sitting_on FROM declaration_refusal WHERE proxy_session_id=?`, proxy)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var agent string
		r := DeclarationRefusal{}
		if err := rows.Scan(&agent, &r.Requested, &r.SittingOn); err != nil {
			return err
		}
		a := st.Agents[agent]
		a.Refusal = &r
		st.Agents[agent] = a
	}
	return rows.Err()
}

func loadDeclaredRows(tx *sql.Tx, proxy string, st *RoutingState) error {
	rows, err := tx.Query(`SELECT linkage FROM declared_linkage WHERE proxy_session_id=? AND linkage<>'' ORDER BY linkage`, proxy)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var l string
		if err := rows.Scan(&l); err != nil {
			return err
		}
		st.Declared = append(st.Declared, l)
	}
	return rows.Err()
}

func loadConnectionRow(tx *sql.Tx, proxy string, st *RoutingState) error {
	var contested int
	err := tx.QueryRow(`SELECT contested FROM connection_state WHERE proxy_session_id=?`, proxy).Scan(&contested)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	st.Contested = contested != 0
	return err
}
