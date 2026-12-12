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

// prune is Prune on an open, initialised database, deleting changes chunk rows
// per autocommit statement. It raises the removed roots' watermark first
// (markPruned), so history that was pruned reads as unknown rather than as a
// record of everything that happened.
func prune(db *sql.DB, before time.Time, workspace string, chunk int) (PruneResult, error) {
	var res PruneResult
	where, args := pruneScope(before, workspace)
	if err := markPruned(db, where, args); err != nil {
		return res, err
	}
	//nolint:gosec // G202: where is one of two fixed fragments from pruneScope; values are bound
	q := `DELETE FROM changes WHERE seq IN (SELECT seq FROM changes WHERE ` + where + ` ORDER BY seq LIMIT ?)`
	args = append(args, chunk)
	for {
		r, err := db.Exec(q, args...)
		if err != nil {
			return res, fmt.Errorf("history: prune: %w", err)
		}
		n, _ := r.RowsAffected()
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
