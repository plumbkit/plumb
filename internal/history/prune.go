package history

import (
	"database/sql"
	"fmt"
	"time"

	"github.com/plumbkit/plumb/internal/paths"
	"github.com/plumbkit/plumb/internal/sqlitex"
)

// PruneResult counts what Prune removed.
type PruneResult struct{ Changes, Paths, Workspaces int64 }

// pruneChunk bounds how many changes one prune transaction deletes, so the
// daemon's writer — waiting on the same lock under its busy timeout — gets a
// turn between chunks instead of stalling behind one long DELETE.
const pruneChunk = 2000

// Prune deletes changes older than before (optionally one workspace's), then
// garbage-collects unreferenced paths (path_id AND from_path_id) and workspaces.
// It is a second writer beside a running daemon: short transactions under the
// sqlitex busy timeout are safe in WAL mode. It never VACUUMs (see Vacuum).
func Prune(path string, before time.Time, workspace string) (PruneResult, error) {
	db, err := openSecondWriter(path, "prune")
	if err != nil {
		return PruneResult{}, err
	}
	defer db.Close()
	return prune(db, before, workspace, pruneChunk)
}

// openSecondWriter opens history.db for one short job beside the daemon's own
// writer (a prune, a mark): its own connection, the schema ensured. The caller
// closes it.
func openSecondWriter(path, job string) (*sql.DB, error) {
	db, err := sqlitex.Open(path, sqlitex.Options{MaxOpenConns: 1, PrivateDir: true})
	if err != nil {
		return nil, fmt.Errorf("history: open for %s: %w", job, err)
	}
	if err := initSchema(db); err != nil {
		_ = db.Close()
		return nil, err
	}
	return db, nil
}

// pruneScope is the rows a prune removes: those older than before, optionally one
// workspace's. The watermark and the delete both read it.
func pruneScope(before time.Time, workspace string) (where string, args []any) {
	where, args = `ts_ms < ?`, []any{before.UnixMilli()}
	if workspace != "" {
		where += ` AND workspace_id = (SELECT id FROM workspaces WHERE root = ?)`
		args = append(args, paths.Canonical(workspace))
	}
	return where, args
}

// chunkScope selects the next chunk of the rows pruneScope describes, oldest
// first. Its one extra argument is the chunk size, after the scope's own. Ordering
// by (ts_ms, seq) is the order of idx_ch_ts_seq, so the chunk is an index range read
// that stops at its limit, never a walk of the whole table (which, with the
// watermark reading the chunk as well as the delete, would be paid twice).
func chunkScope(where string) string {
	return `seq IN (SELECT seq FROM changes WHERE ` + where + ` ORDER BY ts_ms, seq LIMIT ?)`
}

// pruneHooks are seams for tests that must act at an exact point of a chunk, which
// no amount of racing a real writer reaches reliably. The zero value, which is what
// Prune uses, does nothing.
type pruneHooks struct {
	mid   func() // inside a chunk's transaction, after its mark and before its delete
	after func() // after a chunk has committed, no lock held
}

// deleteChunk deletes up to chunk of the rows in scope and raises their roots'
// watermarks, in one transaction. Its first statement writes, so the write lock is
// held from the start and both statements see the same rows: a row stamped inside
// the scope that a writer commits meanwhile is either in this chunk, marked, or
// in the next one, marked then.
func deleteChunk(db *sql.DB, where string, args []any, chunk int, hooks pruneHooks) (int64, error) {
	tx, err := db.Begin()
	if err != nil {
		return 0, fmt.Errorf("history: prune: %w", err)
	}
	defer func() { _ = tx.Rollback() }() // after a Commit this is a no-op
	sel := chunkScope(where)
	args = append(append([]any(nil), args...), chunk)
	if err := markPruned(tx, sel, args); err != nil {
		return 0, err
	}
	if hooks.mid != nil {
		hooks.mid()
	}
	//nolint:gosec // G202: sel is a fixed fragment from chunkScope; values are bound
	r, err := tx.Exec(`DELETE FROM changes WHERE `+sel, args...)
	if err != nil {
		return 0, fmt.Errorf("history: prune: %w", err)
	}
	n, _ := r.RowsAffected()
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("history: prune: %w", err)
	}
	if hooks.after != nil {
		hooks.after()
	}
	return n, nil
}

// prune is Prune on an open, initialised database, deleting changes chunk rows
// per transaction (deleteChunk). Each chunk raises the removed roots' watermark as
// it goes, so history that was pruned reads as unknown rather than as a record of
// everything that happened, and a prune cut short is exactly as marked as it is
// deleted.
func prune(db *sql.DB, before time.Time, workspace string, chunk int) (PruneResult, error) {
	return pruneWith(db, before, workspace, chunk, pruneHooks{})
}

// pruneWith is prune with seams (pruneHooks).
func pruneWith(db *sql.DB, before time.Time, workspace string, chunk int, hooks pruneHooks) (PruneResult, error) {
	var res PruneResult
	where, args := pruneScope(before, workspace)
	for {
		n, err := deleteChunk(db, where, args, chunk, hooks)
		if err != nil {
			return res, err
		}
		res.Changes += n
		if n < int64(chunk) {
			break
		}
	}
	for _, step := range []struct {
		n   *int64
		sql string
	}{
		{&res.Paths, `DELETE FROM paths WHERE id NOT IN (SELECT path_id FROM changes
			UNION SELECT from_path_id FROM changes WHERE from_path_id IS NOT NULL)`},
		{&res.Workspaces, `DELETE FROM workspaces WHERE id NOT IN (SELECT workspace_id FROM paths)`},
	} {
		r, err := db.Exec(step.sql)
		if err != nil {
			return res, fmt.Errorf("history: prune: %w", err)
		}
		*step.n, _ = r.RowsAffected()
	}
	return res, nil
}

// Vacuum reclaims file space. It needs an exclusive lock: the caller must have
// established the daemon is not running.
func Vacuum(path string) error {
	db, err := sqlitex.Open(path, sqlitex.Options{MaxOpenConns: 1})
	if err != nil {
		return fmt.Errorf("history: open for vacuum: %w", err)
	}
	defer db.Close()
	if _, err := db.Exec(`VACUUM`); err != nil {
		return fmt.Errorf("history: vacuum: %w", err)
	}
	return nil
}
