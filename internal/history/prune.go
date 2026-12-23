package history

import (
	"context"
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

// pruneYield is how long a prune lets go of the lock between two chunks. Without
// it the next chunk's transaction begins the instant the last one commits, and a
// writer waiting under its busy timeout, which only retries on a growing sleep, is
// usually told the lock is taken: a continuously busy daemon could starve the prune
// into SQLITE_BUSY and the prune could hold the writer off for the whole run. A few
// milliseconds costs the prune little (one yield per pruneChunk rows) and leaves the
// lock free long enough for a waiter to take it.
const pruneYield = 5 * time.Millisecond

// Prune deletes changes older than before (optionally one workspace's), then
// garbage-collects unreferenced paths (path_id AND from_path_id) and workspaces.
// It is a second writer beside a running daemon: short transactions under the
// sqlitex busy timeout are safe in WAL mode. It never VACUUMs (see Vacuum).
//
// Cancelling ctx stops the prune between chunks and returns what it had removed so
// far with ctx's error; the paths and workspaces that removal orphaned are left for
// the next prune. Each chunk is marked and deleted together, so a stopped prune is
// marked exactly as far as it deleted.
func Prune(ctx context.Context, path string, before time.Time, workspace string) (PruneResult, error) {
	db, err := openSecondWriter(path, "prune")
	if err != nil {
		return PruneResult{}, err
	}
	defer db.Close()
	return prune(ctx, db, before, workspace, pruneChunk)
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

// pruneHooks are seams for tests that must act at an exact point of a prune, which
// no amount of racing a real writer reaches reliably. The zero value, which is what
// Prune uses, does nothing but sleep for real.
type pruneHooks struct {
	mid   func() // inside a chunk's transaction, after its mark and before its delete
	after func() // after a chunk has committed, no lock held
	// sleep is the yield between chunks (sleepCtx when nil). A test replaces it to see
	// how long it is asked for, and what the prune does when it is cut short.
	sleep func(ctx context.Context, d time.Duration) error
}

// sleepCtx waits d, or until ctx is done, whichever is first, and returns ctx's
// error in the second case.
func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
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
func prune(ctx context.Context, db *sql.DB, before time.Time, workspace string, chunk int) (PruneResult, error) {
	return pruneWith(ctx, db, before, workspace, chunk, pruneHooks{})
}

// pruneWith is prune with seams (pruneHooks). Between two chunks, with no lock held,
// it yields for pruneYield (see there); it does not yield after the last.
func pruneWith(ctx context.Context, db *sql.DB, before time.Time, workspace string, chunk int, hooks pruneHooks) (PruneResult, error) {
	var res PruneResult
	if err := ctx.Err(); err != nil {
		return res, fmt.Errorf("history: prune: %w", err)
	}
	sleep := hooks.sleep
	if sleep == nil {
		sleep = sleepCtx
	}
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
		if err := sleep(ctx, pruneYield); err != nil {
			return res, fmt.Errorf("history: prune: %w", err)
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
	if _, err := sqlitex.Compact(context.Background(), db); err != nil {
		return fmt.Errorf("history: %w", err)
	}
	return nil
}
