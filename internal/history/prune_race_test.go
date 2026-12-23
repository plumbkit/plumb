package history

// prune_race_test.go — a prune runs beside the daemon's writer, which keeps
// committing rows while it deletes. Every row the prune deletes must be marked, or a
// reader would call a write that was pruned "outside plumb".

import (
	"database/sql"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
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
// prune began with, and every one of them must be at or under the watermark. The first
// chunk is followed by a wait for the writer's next row, so at least one is raced; how
// the rest interleave is down to the scheduler, and the two tests above pin the same
// property at exact points.
func TestPruneMarksTheRowsAWriterLandsWhileItRuns(t *testing.T) {
	rig := newPruneRig(t, 5000)
	var (
		wg      sync.WaitGroup
		commits atomic.Int64 // rows the writer has landed, readable while it runs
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
			begin := time.Now()
			if _, err := rig.tryLand(); err == nil {
				commits.Add(1)
				once.Do(func() { close(started) })
			} // a busy timeout under load: that row was simply not landed
			// The daemon's writer commits in batches, not back to back. This one rests
			// nine times as long as its commit took, up to a second, so the prune finds
			// the lock free most of the time however slow the machine is. A fixed rest is
			// nothing beside a commit that load has stretched to milliseconds: the writer
			// then all but owns the lock, and the prune's busy timeout runs out.
			select {
			case <-stop:
			case <-time.After(min(max(200*time.Microsecond, 9*time.Since(begin)), time.Second)):
			}
		}
	}()
	<-started // the writer is landing rows before the prune begins

	atStart := commits.Load()
	waited := false
	hooks := pruneHooks{after: func() {
		for n := commits.Load(); !waited && commits.Load() == n; {
			time.Sleep(time.Millisecond) // no lock is held here, so the writer gets its turn
		}
		waited = true
	}}
	res, err := pruneWith(t.Context(), rig.prune, time.UnixMilli(pruneCutoff), "", 50, hooks)
	close(stop)
	wg.Wait()
	if err != nil {
		t.Fatal(err)
	}
	if res.Changes < 5000 {
		t.Fatalf("prune removed %d rows, want at least the 5000 seeded", res.Changes)
	}
	newest := rig.newestDeletedLate()
	if newest < lateTS0+atStart {
		t.Fatalf("setup: the prune deleted none of the rows landed after it began (newest gone: %d), so nothing was raced", newest)
	}
	if got := rig.watermark(); got != newest {
		t.Errorf("PrunedThrough = %d, want %d, the newest row the prune deleted (the seed ends at 5000): "+
			"a row deleted but never marked reads as an outside change", got, newest)
	}
}

// Another writer can hold the lock for longer than the prune's busy timeout, and the
// prune then fails part-way. What it had deleted by then was marked in the same
// transactions, so nothing is gone unmarked, and the next prune takes up the rest.
func TestPruneRefusedTheLockPartWayIsMarkedAsFarAsItDeleted(t *testing.T) {
	rig := newPruneRig(t, 120) // chunks of 50
	if _, err := rig.prune.Exec(`PRAGMA busy_timeout = 20`); err != nil {
		t.Fatal(err)
	}
	hog, err := rig.writer.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	hooks := pruneHooks{after: func() { // the first chunk has committed
		if _, err := hog.ExecContext(t.Context(), `BEGIN IMMEDIATE`); err != nil {
			t.Errorf("setup: the other writer could not take the lock: %v", err)
		}
	}}
	res, err := pruneWith(t.Context(), rig.prune, time.UnixMilli(pruneCutoff), "", 50, hooks)
	if err == nil || !strings.Contains(err.Error(), "locked") {
		t.Fatalf("err = %v, want the held lock reported", err)
	}
	if _, err := hog.ExecContext(t.Context(), `ROLLBACK`); err != nil {
		t.Fatal(err)
	}
	if err := hog.Close(); err != nil {
		t.Fatal(err)
	}
	if res.Changes != 50 || rig.rows() != 70 {
		t.Errorf("removed %d with %d left, want the first chunk only: 50 removed, 70 left", res.Changes, rig.rows())
	}
	if got := rig.watermark(); got != 50 {
		t.Errorf("PrunedThrough = %d, want 50, the newest row the first chunk deleted", got)
	}

	res, err = prune(t.Context(), rig.prune, time.UnixMilli(pruneCutoff), "", 50)
	if err != nil {
		t.Fatalf("the prune after the lock was let go: %v", err)
	}
	if got := rig.watermark(); res.Changes != 70 || rig.rows() != 0 || got != 120 {
		t.Errorf("the next prune removed %d, left %d and marked %d; want 70, 0 and 120", res.Changes, rig.rows(), got)
	}
}
