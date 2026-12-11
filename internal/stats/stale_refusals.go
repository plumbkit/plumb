package stats

// stale_refusals.go — the read behind `plumb stats collisions`: every refusal a
// write tool gave because the file changed since the caller read it (or, in
// strict mode, had not been read at all).

import (
	"encoding/json"
	"fmt"
	"time"

	"github.com/plumbkit/plumb/internal/toolerror"
)

// StaleRefusal is one recorded unread_or_stale refusal. It carries the refusal's
// text and who was refused, never the call's arguments: the old and new text of
// an edit is not this view's business.
type StaleRefusal struct {
	At           time.Time
	SessionID    string
	LogicalAgent string // "" unless plumb saw more than one identity on the connection
	Workspace    string
	Tool         string
	Message      string // error_msg: the refusal text as it was when recorded
	// PassedToken reports that the call carried an expected_mtime or expected_sha,
	// so the agent had opted in to the version check.
	PassedToken bool
}

// StaleRefusals returns the unread_or_stale refusals recorded at or after since
// (all of them when since is zero), oldest first.
func (d *DB) StaleRefusals(since time.Time) ([]StaleRefusal, error) {
	if d == nil {
		return nil, nil
	}
	rows, err := d.db.Query(`SELECT called_at, session_id, logical_agent, workspace, tool, error_msg, input_json
		FROM tool_calls WHERE error_kind = ? AND called_at >= ? ORDER BY called_at, id`,
		string(toolerror.KindUnreadOrStale), since.UnixMilli())
	if err != nil {
		return nil, fmt.Errorf("stats: stale refusals: %w", err)
	}
	defer rows.Close()
	var out []StaleRefusal
	for rows.Next() {
		var (
			r     StaleRefusal
			at    int64
			input string
		)
		if err := rows.Scan(&at, &r.SessionID, &r.LogicalAgent, &r.Workspace, &r.Tool, &r.Message, &input); err != nil {
			return nil, fmt.Errorf("stats: stale refusals: %w", err)
		}
		r.At = time.UnixMilli(at)
		r.PassedToken = carriesVersionToken(input)
		out = append(out, r)
	}
	return out, rows.Err()
}

// carriesVersionToken reports whether a recorded call's arguments held an
// expected_mtime or expected_sha. Unparseable input (a truncated record) counts
// as no token rather than guessing from its text.
func carriesVersionToken(input string) bool {
	var a struct {
		Mtime string `json:"expected_mtime"`
		SHA   string `json:"expected_sha"`
	}
	if json.Unmarshal([]byte(input), &a) != nil {
		return false
	}
	return a.Mtime != "" || a.SHA != ""
}
