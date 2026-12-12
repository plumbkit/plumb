package history

// prune_race_test.go — a prune runs beside the daemon's writer, which keeps
// committing rows while it deletes. Every row the prune deletes must be marked, or a
// reader would call a write that was pruned "outside plumb".

import (
	"database/sql"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	pruneRigRoot = "/race/ws"
	// lateTS0 is the first stamp a rig's writer uses: after every seeded row and
	// before pruneCutoff, so a row it lands is always in a prune's scope.
	lateTS0     = int64(1_000_000)
	pruneCutoff = int64(1) << 40
)

// pruneRig is a history.db with seeded rows in one workspace, a connection for the
// prune and another standing in for the daemon's writer.
type pruneRig struct {
	t      *testing.T
	path   string
	prune  *sql.DB
	writer *sql.DB
	landed int64 // rows the writer has landed, which also numbers the next stamp
}

// newPruneRig seeds rows stamped 1..seeded ms.
func newPruneRig(t *testing.T, seeded int) *pruneRig {
	t.Helper()
	p := filepath.Join(t.TempDir(), "h.db")
	pdb, err := openSecondWriter(p, "prune")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pdb.Close() })
	r := &pruneRig{t: t, path: p, prune: pdb, writer: openRaw(t, p)}
	if _, err := r.writer.Exec(`INSERT INTO workspaces(id, root) VALUES (1, ?)`, pruneRigRoot); err != nil {
		t.Fatal(err)
	}
	if _, err := r.writer.Exec(`INSERT INTO paths(id, workspace_id, path) VALUES (1, 1, 'f')`); err != nil {
		t.Fatal(err)
	}
	_, err = r.writer.Exec(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < ?)
		INSERT INTO changes(ts_ms, call_id, workspace_id, path_id, op, tool, content)
		SELECT i, 'seed', 1, 1, 'update', 'edit_file', 'none' FROM n`, seeded)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// tryLand commits one row from the writer, stamped after everything before it. Only
// the goroutine that owns the writer may call it.
func (r *pruneRig) tryLand() (int64, error) {
	ts := lateTS0 + r.landed
	_, err := r.writer.Exec(`INSERT INTO changes(ts_ms, call_id, workspace_id, path_id, op, tool, content)
		VALUES (?, 'late', 1, 1, 'update', 'edit_file', 'none')`, ts)
	if err == nil {
		r.landed++
	}
	return ts, err
}

// land is tryLand that must succeed.
func (r *pruneRig) land() int64 {
	r.t.Helper()
	ts, err := r.tryLand()
	if err != nil {
		r.t.Fatalf("writer: %v", err)
	}
	return ts
}

// newestDeletedLate is the newest row the writer landed that is no longer there, or
// 0 if the prune never reached one.
func (r *pruneRig) newestDeletedLate() int64 {
	r.t.Helper()
	have := map[int64]bool{}
	rows, err := r.writer.Query(`SELECT ts_ms FROM changes WHERE ts_ms >= ?`, lateTS0)
	if err != nil {
		r.t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var ts int64
		if err := rows.Scan(&ts); err != nil {
			r.t.Fatal(err)
		}
		have[ts] = true
	}
	if err := rows.Err(); err != nil {
		r.t.Fatal(err)
	}
	var newest int64
	for i := range r.landed {
		if ts := lateTS0 + i; !have[ts] {
			newest = ts
		}
	}
	return newest
}

// watermark is what the prune left for the rig's workspace.
func (r *pruneRig) watermark() int64 {
	r.t.Helper()
	return coverageOf(r.t, r.path, pruneRigRoot).PrunedThrough.UnixMilli()
}

// A row a writer commits between two chunks is in scope for the next one and is
// deleted by it. Marking the scope once, before the first chunk, would stop the
// watermark at the newest row that existed then, and a write the prune removed would
// read as an outside change. Landing the row after every chunk, with the hook,
// reaches that without depending on how the two connections happen to interleave.
func TestPruneMarksRowsLandedBetweenChunks(t *testing.T) {
	rig := newPruneRig(t, 500)
	hooks := pruneHooks{after: func() {
		if rig.landed < 20 {
			rig.land()
		}
	}}
	res, err := pruneWith(t.Context(), rig.prune, time.UnixMilli(pruneCutoff), "", 50, hooks)
	if err != nil {
		t.Fatal(err)
	}
	newest := rig.newestDeletedLate()
	if res.Changes <= 500 || newest == 0 {
		t.Fatalf("setup: the prune deleted %d rows and none of the %d landed meanwhile (newest gone: %d)", res.Changes, rig.landed, newest)
	}
	if got := rig.watermark(); got != newest {
		t.Errorf("PrunedThrough = %d, want %d, the newest row the prune deleted (the seed ends at 500): "+
			"a row deleted but never marked reads as an outside change", got, newest)
	}
}

// Between a chunk's mark and its delete no other writer can commit: the two run in
// one transaction that holds the write lock from the first statement. A mark made
// in a transaction of its own would leave a window in which a row could land in
// scope, be deleted, and never be marked.
func TestPruneChunkHoldsTheWriteLockFromMarkToDelete(t *testing.T) {
	rig := newPruneRig(t, 120)
	if _, err := rig.writer.Exec(`PRAGMA busy_timeout = 20`); err != nil {
		t.Fatal(err)
	}
	var tried, got int
	hooks := pruneHooks{mid: func() {
		tried++
		_, err := rig.tryLand()
		switch {
		case err == nil:
			got++
		case !strings.Contains(strings.ToLower(err.Error()), "locked"):
			t.Errorf("the writer was refused for a reason other than the held lock: %v", err)
		}
	}}
	if _, err := pruneWith(t.Context(), rig.prune, time.UnixMilli(pruneCutoff), "", 50, hooks); err != nil {
		t.Fatal(err)
	}
	if tried != 3 { // 50 + 50 + 20
		t.Fatalf("the hook ran %d times, want once per chunk (3)", tried)
	}
	if got != 0 {
		t.Errorf("a writer committed %d rows between a chunk's mark and its delete", got)
	}
	// Control: with the prune finished the same insert goes through, so a refusal
	// above was the held lock and not a broken writer. (The prune collected the
	// workspace and path the rows pointed at, so they are put back first.)
	for _, q := range []string{
		`INSERT INTO workspaces(id, root) VALUES (1, '` + pruneRigRoot + `')`,
		`INSERT INTO paths(id, workspace_id, path) VALUES (1, 1, 'f')`,
	} {
		if _, err := rig.writer.Exec(q); err != nil {
			t.Fatalf("control setup: %v", err)
		}
	}
	if _, err := rig.tryLand(); err != nil {
		t.Errorf("control: the writer could not commit after the prune: %v", err)
	}
}

// A writer that commits rows continuously while a prune runs is what the daemon
// does. It gets some of its rows deleted by the prune, in chunks after the ones the
// prune began with, and every one of them must be at or under the watermark. Whether
// the two interleave is down to the scheduler (the race detector's slowdown makes it
// reliable), so the two tests above pin the same property deterministically.
func TestPruneMarksTheRowsAWriterLandsWhileItRuns(t *testing.T) {
	rig := newPruneRig(t, 5000)
	var (
		wg      sync.WaitGroup
		stop    = make(chan struct{})
		started = make(chan struct{})
		once    sync.Once
	)
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
			}
			if _, err := rig.tryLand(); err == nil {
				once.Do(func() { close(started) })
			} // a busy timeout under load: that row was simply not landed
			// The daemon's writer commits in batches, not back to back; a writer that
			// never let go of the lock would starve the prune instead of racing it.
			time.Sleep(200 * time.Microsecond)
		}
	}()
	<-started // the writer is landing rows before the prune begins

	res, err := prune(t.Context(), rig.prune, time.UnixMilli(pruneCutoff), "", 50)
	close(stop)
	wg.Wait()
	if err != nil {
		t.Fatal(err)
	}
	if res.Changes < 5000 {
		t.Fatalf("prune removed %d rows, want at least the 5000 seeded", res.Changes)
	}
	newest := rig.newestDeletedLate()
	if newest == 0 {
		t.Fatal("setup: the prune deleted none of the rows the writer landed, so nothing was raced")
	}
	if got := rig.watermark(); got != newest {
		t.Errorf("PrunedThrough = %d, want %d, the newest row the prune deleted (the seed ends at 5000): "+
			"a row deleted but never marked reads as an outside change", got, newest)
	}
}
