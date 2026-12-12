package history

// prune_race_test.go — a prune runs beside the daemon's writer, which keeps
// committing rows while it deletes. Every row the prune deletes must be marked, or a
// reader would call a write that was pruned "outside plumb".

import (
	"database/sql"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

// insertChanges adds n rows to workspace ws, path pth, stamped 1..n ms.
func insertChanges(t *testing.T, db *sql.DB, ws, pth int64, n int) {
	t.Helper()
	_, err := db.Exec(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < ?)
		INSERT INTO changes(ts_ms, call_id, workspace_id, path_id, op, tool, content)
		SELECT i, 'seed', ?, ?, 'update', 'edit_file', 'none' FROM n`, n, ws, pth)
	if err != nil {
		t.Fatal(err)
	}
}

// A writer that commits rows while a prune runs gets some of them deleted by it, in
// the chunks after the ones the prune had planned for. Marking the rows once, before
// the first chunk, would leave those without a mark: the watermark would stop at the
// newest row that existed when the prune began, and a write the prune then removed
// would read as an outside change.
//
// The writer stamps its rows after every seeded one and before the cutoff, so every
// row it lands before the prune ends is in scope; whatever it lands is either deleted
// (and must be at or under the watermark) or survives (a row after the last chunk).
func TestPruneMarksTheRowsAWriterLandsWhileItRuns(t *testing.T) {
	const (
		seeded  = 5000
		chunk   = 50
		cutoff  = int64(1) << 40
		wsRoot  = "/race/ws"
		lateTS0 = int64(1_000_000)
	)
	p := filepath.Join(t.TempDir(), "h.db")
	pdb, err := openSecondWriter(p, "prune")
	if err != nil {
		t.Fatal(err)
	}
	defer pdb.Close()
	wdb := openRaw(t, p)

	if _, err := wdb.Exec(`INSERT INTO workspaces(id, root) VALUES (1, ?)`, wsRoot); err != nil {
		t.Fatal(err)
	}
	if _, err := wdb.Exec(`INSERT INTO paths(id, workspace_id, path) VALUES (1, 1, 'f')`); err != nil {
		t.Fatal(err)
	}
	insertChanges(t, wdb, 1, 1, seeded)

	var (
		wg       sync.WaitGroup
		landed   []int64 // ts of every row the writer committed; read after wg.Wait
		stop     = make(chan struct{})
		started  = make(chan struct{})
		startOne sync.Once
	)
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := int64(0); ; i++ {
			select {
			case <-stop:
				return
			default:
			}
			ts := lateTS0 + i
			if _, err := wdb.Exec(`INSERT INTO changes(ts_ms, call_id, workspace_id, path_id, op, tool, content)
				VALUES (?, 'late', 1, 1, 'update', 'edit_file', 'none')`, ts); err != nil {
				continue // a busy timeout under load: that row simply was not landed
			}
			landed = append(landed, ts)
			startOne.Do(func() { close(started) })
		}
	}()
	<-started // the writer is landing rows before the prune begins

	res, err := prune(pdb, time.UnixMilli(cutoff), "", chunk)
	close(stop)
	wg.Wait()
	if err != nil {
		t.Fatal(err)
	}
	if res.Changes < seeded {
		t.Fatalf("prune removed %d rows, want at least the %d seeded", res.Changes, seeded)
	}

	// The rows the writer landed that the prune did not get to are the survivors.
	surviving := map[int64]bool{}
	rows, err := wdb.Query(`SELECT ts_ms FROM changes WHERE ts_ms >= ?`, lateTS0)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var ts int64
		if err := rows.Scan(&ts); err != nil {
			t.Fatal(err)
		}
		surviving[ts] = true
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	_ = rows.Close()
	var newestDeleted int64
	for _, ts := range landed {
		if !surviving[ts] && ts > newestDeleted {
			newestDeleted = ts
		}
	}
	if newestDeleted == 0 {
		t.Fatal("setup: the prune deleted none of the rows the writer landed, so nothing was raced")
	}
	if got := coverageOf(t, p, wsRoot).PrunedThrough.UnixMilli(); got != newestDeleted {
		t.Errorf("PrunedThrough = %d, want %d, the newest row the prune deleted (the seed ends at %d): "+
			"a row deleted but never marked reads as an outside change", got, newestDeleted, seeded)
	}
}
