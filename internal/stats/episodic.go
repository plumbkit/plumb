package stats

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"
)

// Episodic is a rule-based summary of one agent's activity, generated when its
// connection goes idle and surfaced in the next session_start for the workspace.
type Episodic struct {
	Namespace string // "" is the default namespace
	Workspace string
	// SessionID is the producer: the ID the agent that did the work answers to
	// (its mailbox ID), so a reader can tell its own summary from a peer's. Work
	// no agent can claim is filed under a producer no agent answers to, one per
	// connection that recorded it, so the connection can tell whether it has
	// summarised that work since it last made a call.
	SessionID    string
	SessionName  string
	GeneratedAt  time.Time
	Summary      string // redacted, bounded
	TouchedFiles []string
	ReadCount    int
	WriteCount   int
}

// recordEpisodic inserts one episodic summary. Mutex-guarded like the other
// writes; called only from the writer goroutine via Writer.RecordEpisodic.
func (d *DB) recordEpisodic(e Episodic) error {
	if d == nil || e.Workspace == "" {
		return nil
	}
	touched, _ := json.Marshal(e.TouchedFiles)
	d.mu.Lock()
	defer d.mu.Unlock()
	_, err := d.db.Exec(`
		INSERT INTO episodic_memories
		  (workspace, session_id, session_name, generated_at, summary, touched_files, read_count, write_count, namespace)
		VALUES (?,?,?,?,?,?,?,?,?)`,
		e.Workspace, e.SessionID, e.SessionName, e.GeneratedAt.UnixMilli(),
		capString(e.Summary), string(touched), e.ReadCount, e.WriteCount, e.Namespace)
	if err != nil {
		return fmt.Errorf("stats: insert episodic: %w", err)
	}
	return nil
}

// LatestEpisodic returns the most recent episodic summary for workspace, or
// ok=false when none exists. Read path — like the db_query.go readers it takes
// no mutex: database/sql + SetMaxOpenConns(1) already serialises the single
// connection, and in practice this runs on the SharedReadOnly handle. d.mu
// guards only the writer's critical sections.
//
// namespace scopes it: a namespace sees only its own sessions' summaries.
func (d *DB) LatestEpisodic(workspace, namespace string) (Episodic, bool, error) {
	return d.latestEpisodic(workspace, namespace, nil)
}

// LatestEpisodicBy is LatestEpisodic limited to the summaries recorded under one
// of producers, the IDs one agent answers to. A blank ID is dropped rather than
// matched, so a summary recorded without a producer is never anybody's.
// ok=false when none was recorded, or producers holds no usable ID.
func (d *DB) LatestEpisodicBy(workspace, namespace string, producers []string) (Episodic, bool, error) {
	claimable := slices.DeleteFunc(slices.Clone(producers), func(id string) bool { return id == "" })
	if len(claimable) == 0 {
		return Episodic{}, false, nil
	}
	return d.latestEpisodic(workspace, namespace, claimable)
}

// LastEpisodicAt is when the newest summary recorded under producer was
// generated, ok=false when none was. It asks whether an author has been
// summarised since, so it is keyed by the one producer. namespace scopes it as it
// does LatestEpisodic.
func (d *DB) LastEpisodicAt(workspace, namespace, producer string) (time.Time, bool, error) {
	e, ok, err := d.latestEpisodic(workspace, namespace, []string{producer})
	return e.GeneratedAt, ok, err
}

// latestEpisodicSQL builds the newest-summary query: the workspace and namespace
// scope, narrowed to producers when there are any. Split out so the plan the
// narrowing gets is testable. Every added predicate is a bound placeholder, so
// the concatenation carries no caller text.
func latestEpisodicSQL(workspace, namespace string, producers []string) (string, []any) {
	where, args := "workspace = ? AND namespace = ?", []any{workspace, namespace}
	if len(producers) > 0 {
		in, inArgs := inClause(producers)
		where += " AND session_id IN (" + in + ")"
		args = append(args, inArgs...)
	}
	return `SELECT workspace, session_id, session_name, generated_at, summary, touched_files, read_count, write_count
		FROM episodic_memories
		WHERE ` + where + `
		ORDER BY generated_at DESC, id DESC
		LIMIT 1`, args
}

func (d *DB) latestEpisodic(workspace, namespace string, producers []string) (Episodic, bool, error) {
	if d == nil || workspace == "" {
		return Episodic{}, false, nil
	}
	var (
		e       Episodic
		genMS   int64
		touched string
	)
	query, args := latestEpisodicSQL(workspace, namespace, producers)
	row := d.db.QueryRow(query, args...)
	err := row.Scan(&e.Workspace, &e.SessionID, &e.SessionName, &genMS, &e.Summary,
		&touched, &e.ReadCount, &e.WriteCount)
	if errors.Is(err, sql.ErrNoRows) {
		return Episodic{}, false, nil // genuinely absent
	}
	if err != nil {
		// A real read error (schema/driver mismatch, corruption) is not "absent":
		// surface it so it is diagnosable rather than masquerading as no summary.
		return Episodic{}, false, fmt.Errorf("stats: latest episodic: %w", err)
	}
	e.GeneratedAt = time.UnixMilli(genMS)
	_ = json.Unmarshal([]byte(touched), &e.TouchedFiles)
	return e, true, nil
}

// ToolCallsForSession returns the calls a session made in workspace since the
// given time, oldest first. Used by the episodic generator to derive a summary.
// Only the fields the generator needs are populated, LogicalAgent among them:
// a connection several agents share records them all under one session ID, and
// the agent id is what tells their calls apart. Read path — no mutex, for the
// same reason as LatestEpisodic.
func (d *DB) ToolCallsForSession(workspace, sessionID string, since time.Time) ([]Call, error) {
	if d == nil || workspace == "" || sessionID == "" {
		return nil, nil
	}
	rows, err := d.db.Query(`
		SELECT tool, called_at, success, input_json, logical_agent
		FROM tool_calls
		WHERE workspace = ? AND session_id = ? AND called_at >= ?
		ORDER BY called_at`,
		workspace, sessionID, since.UnixMilli())
	if err != nil {
		return nil, fmt.Errorf("stats: tool calls for session: %w", err)
	}
	defer rows.Close()
	var out []Call
	for rows.Next() {
		var (
			c       Call
			calledM int64
			success int
		)
		if err := rows.Scan(&c.Tool, &calledM, &success, &c.InputJSON, &c.LogicalAgent); err != nil {
			continue
		}
		c.Workspace = workspace
		c.SessionID = sessionID
		c.CalledAt = time.UnixMilli(calledM)
		c.Success = success != 0
		out = append(out, c)
	}
	return out, rows.Err()
}

// firstAgentCallSQL is keyed by idx_tc_ws_session (workspace, session_id): the
// agent predicate only filters the one connection's rows.
const firstAgentCallSQL = `SELECT MIN(called_at)
	FROM tool_calls
	WHERE workspace = ? AND session_id = ? AND logical_agent <> ''`

// FirstAgentCallAt is when the connection sessionID first recorded a call
// under a logical-agent id in workspace, ok=false when it never did.
//
// Agent ids are stored only once several agents share a connection (see
// Call.LogicalAgent), so this is when it turned shared. A call recorded before
// then carries no id although one agent made it, and a call recorded after it
// that carries none could not be attributed; the row alone cannot tell the two
// apart, but its time against this can. Unbounded in time on purpose: bounded to
// a window it would mistake the window's start for the moment the connection
// turned shared.
func (d *DB) FirstAgentCallAt(workspace, sessionID string) (time.Time, bool, error) {
	if d == nil || workspace == "" || sessionID == "" {
		return time.Time{}, false, nil
	}
	var first sql.NullInt64
	err := d.db.QueryRow(firstAgentCallSQL, workspace, sessionID).Scan(&first)
	if err != nil {
		return time.Time{}, false, fmt.Errorf("stats: first agent call: %w", err)
	}
	if !first.Valid {
		return time.Time{}, false, nil
	}
	return time.UnixMilli(first.Int64), true, nil
}

// PurgeNamespace deletes every tool-call row and episodic summary of namespace
// ns and reports how many tool-call rows went. The default namespace
// ("") is refused: nothing purges it.
func (d *DB) PurgeNamespace(ns string) (int64, error) {
	if d == nil {
		return 0, nil
	}
	if ns == "" {
		return 0, errors.New("stats: refusing to purge the default namespace")
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	res, err := d.db.Exec(`DELETE FROM tool_calls WHERE namespace = ?`, ns)
	if err != nil {
		return 0, fmt.Errorf("stats: purge namespace calls: %w", err)
	}
	n, _ := res.RowsAffected()
	if _, err := d.db.Exec(`DELETE FROM episodic_memories WHERE namespace = ?`, ns); err != nil {
		return n, fmt.Errorf("stats: purge namespace summaries: %w", err)
	}
	return n, nil
}
