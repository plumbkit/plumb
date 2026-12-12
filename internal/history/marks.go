package history

// marks.go — what history.db records about a project beyond its rows, because a
// row can only prove a write that was recorded and kept.
//
// "No row accounts for this change" means an outside writer only if history was
// recording when the change was made and nothing has been pruned since. A first-row
// bound cannot say so: it cannot tell "nothing written yet" from "recording began
// late", and would call every file's first change unknown. So two facts are kept per
// project root, apart from the rows:
//
//   - started_ms: when history began recording for the root, or began again after
//     it was switched off (zero while it is off);
//   - pruned_ms: the time of the newest row a prune removed from the root.
//
// Both live in one table that a prune does not touch, so a pruned root keeps its
// watermark after its last row is gone.

import (
	"database/sql"
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/plumbkit/plumb/internal/paths"
)

// marksDDL is additive (see additiveDDL): a file written before it is v1 all the same.
const marksDDL = `
CREATE TABLE IF NOT EXISTS marks (
  root       TEXT PRIMARY KEY,
  started_ms INTEGER NOT NULL DEFAULT 0,
  pruned_ms  INTEGER NOT NULL DEFAULT 0
);
`

// SetRecording records that history is recording for root (on) or is not (off) as
// of at. It is idempotent: turning on a root that is already recording keeps the
// time it began, so a daemon restart with history still on does not move it, while
// turning it off and on again restarts the clock. Like Prune it is a short second
// writer beside a running daemon.
//
// Turning off a project in a history.db that does not exist writes nothing, and
// does not create the file: a user who disabled history gets no database for it.
func SetRecording(path, root string, on bool, at time.Time) error {
	if !on {
		if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
			return nil
		}
	}
	db, err := openSecondWriter(path, "marks")
	if err != nil {
		return err
	}
	defer db.Close()
	root = paths.Canonical(root)
	if on {
		_, err = db.Exec(`INSERT INTO marks(root, started_ms) VALUES (?, ?)
			ON CONFLICT(root) DO UPDATE SET started_ms = excluded.started_ms WHERE marks.started_ms = 0`,
			root, at.UnixMilli())
	} else {
		_, err = db.Exec(`UPDATE marks SET started_ms = 0 WHERE root = ? AND started_ms <> 0`, root)
	}
	if err != nil {
		return fmt.Errorf("history: set recording for %s: %w", root, err)
	}
	return nil
}

// execer is the Exec both a *sql.DB and a *sql.Tx have.
type execer interface {
	Exec(query string, args ...any) (sql.Result, error)
}

// markPruned raises the watermark of every root the rows selected by where belong
// to, to the newest of those rows. It runs in the transaction that deletes the same
// rows (deleteChunk), so a row cannot be deleted without being marked, nor a row
// that arrives between the two be marked and not deleted. where and args are the
// delete's own, so the two cannot disagree about which rows go.
func markPruned(x execer, where string, args []any) error {
	_, err := x.Exec(markPrunedQuery(where), args...)
	if err != nil {
		return fmt.Errorf("history: mark the prune: %w", err)
	}
	return nil
}

// markPrunedQuery is the upsert markPruned runs, over the rows where selects. A
// separate function so a test can ask SQLite how it plans the same text.
func markPrunedQuery(where string) string {
	return `INSERT INTO marks(root, pruned_ms)
		SELECT w.root, MAX(c.ts_ms) FROM changes c JOIN workspaces w ON w.id = c.workspace_id
		WHERE ` + where + ` GROUP BY w.root
		ON CONFLICT(root) DO UPDATE SET pruned_ms = MAX(pruned_ms, excluded.pruned_ms)`
}

// marksQuery reads one root's marks.
const marksQuery = `SELECT started_ms, pruned_ms FROM marks WHERE root = ?`

// marks reads root's marks into c. A file that has no marks table yet (written by
// an earlier build and not opened read-write since) and a root with no mark both
// leave them zero, which a reader treats as "cannot vouch", never as "nothing lost".
func (r *Reader) marks(root string, c *Coverage) error {
	var have int
	err := r.db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = 'marks'`).Scan(&have)
	if err != nil || have == 0 {
		return err
	}
	var started, pruned int64
	err = r.db.QueryRow(marksQuery, paths.Canonical(root)).Scan(&started, &pruned)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if started > 0 {
		c.Started = time.UnixMilli(started)
	}
	if pruned > 0 {
		c.PrunedThrough = time.UnixMilli(pruned)
	}
	return nil
}
