package history

// marks_test.go — the marks table: when history began for each project root, and the
// newest row a prune removed from it. Both are facts no row can show, so they are
// kept beside the rows and read back through Reader.CoverageOf.

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/plumbkit/plumb/internal/sqlitex"
)

// tableNames lists the tables of the database at db.
func tableNames(t *testing.T, db *sql.DB) []string {
	t.Helper()
	rows, err := db.Query(`SELECT name FROM sqlite_master WHERE type = 'table' ORDER BY name`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			t.Fatal(err)
		}
		out = append(out, n)
	}
	return out
}

func hasTable(t *testing.T, db *sql.DB, name string) bool {
	t.Helper()
	for _, n := range tableNames(t, db) {
		if n == name {
			return true
		}
	}
	return false
}

// openRaw opens path read-write without the schema step, as a second tool would.
func openRaw(t *testing.T, path string) *sql.DB {
	t.Helper()
	db, err := sqlitex.Open(path, sqlitex.Options{MaxOpenConns: 1})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

// coverageOf reads root's coverage from the file at path.
func coverageOf(t *testing.T, path, root string) Coverage {
	t.Helper()
	r, err := OpenReadOnlyAt(path)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	c, err := r.CoverageOf(root)
	if err != nil {
		t.Fatalf("CoverageOf(%q): %v", root, err)
	}
	return c
}

// A history.db written before the marks existed is a v1 file with the same tables
// minus one. A read-write open must add the table without moving the version (an
// older build refuses a newer file), and must keep what the file holds. The file is
// made by the current code and then taken back to that shape, the way
// TestReadWriteOpenAddsTheForeignKeyIndexes does.
func TestReadWriteOpenAddsTheMarksTable(t *testing.T) {
	ws := t.TempDir()
	p := filepath.Join(t.TempDir(), "h.db")
	s, err := Open(p, Options{})
	if err != nil {
		t.Fatal(err)
	}
	w := item(OpUpdate, filepath.Join(ws, "f"), []byte("a\n"), []byte("b\n"))
	w.Workspace, w.At = ws, time.UnixMilli(1000)
	s.Enqueue(w)
	if err := s.Close(context.Background()); err != nil {
		t.Fatal(err)
	}

	old := openRaw(t, p)
	if _, err := old.Exec(`DROP TABLE marks`); err != nil {
		t.Fatalf("a file from before the marks has no marks table to take away: %v", err)
	}
	if hasTable(t, old, "marks") {
		t.Fatal("setup: the file must be taken back to one without a marks table")
	}

	s, err = Open(p, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close(context.Background())
	if !hasTable(t, s.db, "marks") {
		t.Errorf("no marks table after a read-write open; have %v", tableNames(t, s.db))
	}
	if v, _ := sqlitex.Version(s.db); v != SchemaVersion {
		t.Errorf("user_version = %d, want %d: the marks table is additive and must not bump the version", v, SchemaVersion)
	}
	var n int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM changes`).Scan(&n); err != nil || n != 1 {
		t.Errorf("the upgrade lost the file's rows: %d, %v", n, err)
	}
}

// Every second writer opens through the same schema step, so a prune or a mark on a
// file from before the marks adds the table rather than failing on it.
func TestSecondWritersAddTheMarksTableToAnOlderFile(t *testing.T) {
	older := func(t *testing.T) string {
		t.Helper()
		p := filepath.Join(t.TempDir(), "h.db")
		s, err := Open(p, Options{})
		if err != nil {
			t.Fatal(err)
		}
		if err := s.Close(context.Background()); err != nil {
			t.Fatal(err)
		}
		if _, err := openRaw(t, p).Exec(`DROP TABLE marks`); err != nil {
			t.Fatal(err)
		}
		return p
	}
	root := t.TempDir()

	t.Run("a mark", func(t *testing.T) {
		p := older(t)
		if err := SetRecording(p, root, true, time.UnixMilli(5000)); err != nil {
			t.Fatal(err)
		}
		if got := coverageOf(t, p, root).Started; !got.Equal(time.UnixMilli(5000)) {
			t.Errorf("Started = %v, want 5000 ms", got)
		}
	})
	t.Run("a prune", func(t *testing.T) {
		p := older(t)
		if _, err := Prune(t.Context(), p, time.UnixMilli(5000), ""); err != nil {
			t.Fatalf("prune of a file from before the marks: %v", err)
		}
		if !hasTable(t, openRaw(t, p), "marks") {
			t.Error("a prune must leave the marks table in place")
		}
	})
}

// A reader never writes, so a file that has not been opened read-write since the
// marks arrived has no table for it to read. That is no marks, not an error: the
// answer stays "cannot vouch".
func TestACoverageReaderToleratesAFileWithoutMarks(t *testing.T) {
	p := filepath.Join(t.TempDir(), "h.db")
	s, err := Open(p, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := openRaw(t, p).Exec(`DROP TABLE marks`); err != nil {
		t.Fatal(err)
	}
	if c := coverageOf(t, p, t.TempDir()); !c.Started.IsZero() || !c.PrunedThrough.IsZero() {
		t.Errorf("marks from a file with no marks table: %+v", c)
	}
}

func TestSetRecording(t *testing.T) {
	root := t.TempDir()
	other := t.TempDir()
	start := func(t *testing.T) string {
		t.Helper()
		return filepath.Join(t.TempDir(), "h.db")
	}
	at := func(ms int64) time.Time { return time.UnixMilli(ms) }

	t.Run("turning on marks the start", func(t *testing.T) {
		p := start(t)
		if err := SetRecording(p, root, true, at(1000)); err != nil {
			t.Fatal(err)
		}
		if got := coverageOf(t, p, root).Started; !got.Equal(at(1000)) {
			t.Errorf("Started = %v, want 1000 ms", got)
		}
	})
	t.Run("turning on again keeps the first start", func(t *testing.T) {
		// A daemon restart with history still on must not move the start, or every
		// restart would call the whole earlier history unknown.
		p := start(t)
		for _, ms := range []int64{1000, 2000, 3000} {
			if err := SetRecording(p, root, true, at(ms)); err != nil {
				t.Fatal(err)
			}
		}
		if got := coverageOf(t, p, root).Started; !got.Equal(at(1000)) {
			t.Errorf("Started = %v, want the first start (1000 ms)", got)
		}
	})
	t.Run("turning off clears the start", func(t *testing.T) {
		p := start(t)
		for _, step := range []struct {
			on bool
			ms int64
		}{{true, 1000}, {false, 2000}} {
			if err := SetRecording(p, root, step.on, at(step.ms)); err != nil {
				t.Fatal(err)
			}
		}
		if got := coverageOf(t, p, root).Started; !got.IsZero() {
			t.Errorf("Started = %v, want none while history is off", got)
		}
	})
	t.Run("turning on again after off restarts the clock", func(t *testing.T) {
		p := start(t)
		for _, step := range []struct {
			on bool
			ms int64
		}{{true, 1000}, {false, 2000}, {true, 3000}} {
			if err := SetRecording(p, root, step.on, at(step.ms)); err != nil {
				t.Fatal(err)
			}
		}
		if got := coverageOf(t, p, root).Started; !got.Equal(at(3000)) {
			t.Errorf("Started = %v, want the re-enable (3000 ms): what was written while it was off has no row", got)
		}
	})
	t.Run("each root has its own start", func(t *testing.T) {
		p := start(t)
		if err := SetRecording(p, root, true, at(1000)); err != nil {
			t.Fatal(err)
		}
		if err := SetRecording(p, other, true, at(2000)); err != nil {
			t.Fatal(err)
		}
		if err := SetRecording(p, other, false, at(3000)); err != nil {
			t.Fatal(err)
		}
		if got := coverageOf(t, p, root).Started; !got.Equal(at(1000)) {
			t.Errorf("root: Started = %v, want 1000 ms", got)
		}
		if got := coverageOf(t, p, other).Started; !got.IsZero() {
			t.Errorf("other: Started = %v, want none", got)
		}
	})
	t.Run("a root is the same root spelt differently", func(t *testing.T) {
		p := start(t)
		sub := filepath.Join(root, "sub")
		if err := os.MkdirAll(sub, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := SetRecording(p, filepath.Join(sub, ".."), true, at(1000)); err != nil {
			t.Fatal(err)
		}
		if got := coverageOf(t, p, root).Started; !got.Equal(at(1000)) {
			t.Errorf("Started = %v, want the start marked under an equivalent spelling", got)
		}
	})
	t.Run("turning off creates no database", func(t *testing.T) {
		// A user who disabled history must not get a history.db for it.
		p := start(t)
		if err := SetRecording(p, root, false, at(1000)); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Errorf("turning history off created %s: %v", p, err)
		}
		// Control: turning it on does create it, so the check above can fail.
		if err := SetRecording(p, root, true, at(1000)); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(p); err != nil {
			t.Errorf("turning history on must create the database: %v", err)
		}
	})
	t.Run("a newer file is refused, not marked", func(t *testing.T) {
		p := start(t)
		if err := sqlitex.StampVersion(openRaw(t, p), SchemaVersion+1); err != nil {
			t.Fatal(err)
		}
		if err := SetRecording(p, root, true, at(1000)); err == nil || !strings.Contains(err.Error(), "newer") {
			t.Fatalf("SetRecording on a newer file = %v, want the newer-schema refusal", err)
		}
	})
}

// A prune raises the watermark of each root it removes rows from, to the newest of
// those rows, and the watermark outlives the rows and the root's workspace record.
func TestPruneMarksWhatItRemoved(t *testing.T) {
	wsA, wsB := t.TempDir(), t.TempDir()
	build := func(t *testing.T) string {
		t.Helper()
		p := filepath.Join(t.TempDir(), "h.db")
		s, err := Open(p, Options{})
		if err != nil {
			t.Fatal(err)
		}
		for _, w := range []struct {
			ws string
			ms int64
		}{{wsA, 1000}, {wsA, 2000}, {wsA, 9000}, {wsB, 3000}, {wsB, 8000}} {
			it := item(OpUpdate, filepath.Join(w.ws, "f"), []byte("a\n"), []byte("b\n"))
			it.Workspace, it.At = w.ws, time.UnixMilli(w.ms)
			s.Enqueue(it)
		}
		if err := s.Close(context.Background()); err != nil {
			t.Fatal(err)
		}
		return p
	}
	ms := func(c Coverage) int64 {
		if c.PrunedThrough.IsZero() {
			return 0
		}
		return c.PrunedThrough.UnixMilli()
	}

	t.Run("the newest removed row, per root", func(t *testing.T) {
		p := build(t)
		if res, err := Prune(t.Context(), p, time.UnixMilli(5000), ""); err != nil || res.Changes != 3 {
			t.Fatalf("Prune = %+v, %v; want 3 rows removed", res, err)
		}
		if got := ms(coverageOf(t, p, wsA)); got != 2000 {
			t.Errorf("A: PrunedThrough = %d, want 2000 (its newest removed row, not the cutoff)", got)
		}
		if got := ms(coverageOf(t, p, wsB)); got != 3000 {
			t.Errorf("B: PrunedThrough = %d, want 3000", got)
		}
	})
	t.Run("a prune scoped to one workspace marks only it", func(t *testing.T) {
		p := build(t)
		if _, err := Prune(t.Context(), p, time.UnixMilli(5000), wsA); err != nil {
			t.Fatal(err)
		}
		if got := ms(coverageOf(t, p, wsA)); got != 2000 {
			t.Errorf("A: PrunedThrough = %d, want 2000", got)
		}
		if got := ms(coverageOf(t, p, wsB)); got != 0 {
			t.Errorf("B: PrunedThrough = %d, want none: its rows were not pruned", got)
		}
	})
	t.Run("a prune that removes nothing marks nothing", func(t *testing.T) {
		p := build(t)
		if res, err := Prune(t.Context(), p, time.UnixMilli(500), ""); err != nil || res.Changes != 0 {
			t.Fatalf("Prune = %+v, %v; want nothing removed", res, err)
		}
		if got := ms(coverageOf(t, p, wsA)); got != 0 {
			t.Errorf("PrunedThrough = %d, want none after a prune that removed no row", got)
		}
	})
	t.Run("a later prune raises it", func(t *testing.T) {
		p := build(t)
		for _, step := range []struct {
			before time.Time
			want   int64
		}{
			{time.UnixMilli(5000), 2000},
			{time.UnixMilli(10000), 9000},
		} {
			if _, err := Prune(t.Context(), p, step.before, ""); err != nil {
				t.Fatal(err)
			}
			if got := ms(coverageOf(t, p, wsA)); got != step.want {
				t.Errorf("after pruning before %v: PrunedThrough = %d, want %d", step.before.UnixMilli(), got, step.want)
			}
		}
	})
	t.Run("a late row older than the watermark never lowers it", func(t *testing.T) {
		// A write stamped before the watermark can still reach history after the prune
		// (a slow writer, a clock step). Pruning it must not move the watermark back to
		// its own time: what the first prune removed is still gone.
		p := build(t)
		if _, err := Prune(t.Context(), p, time.UnixMilli(5000), ""); err != nil {
			t.Fatal(err)
		}
		s, err := Open(p, Options{})
		if err != nil {
			t.Fatal(err)
		}
		late := item(OpUpdate, filepath.Join(wsA, "f"), []byte("a\n"), []byte("b\n"))
		late.Workspace, late.At = wsA, time.UnixMilli(1500)
		s.Enqueue(late)
		if err := s.Close(context.Background()); err != nil {
			t.Fatal(err)
		}
		if res, err := Prune(t.Context(), p, time.UnixMilli(6000), ""); err != nil || res.Changes != 1 {
			t.Fatalf("Prune = %+v, %v; want only the late row removed", res, err)
		}
		if got := ms(coverageOf(t, p, wsA)); got != 2000 {
			t.Errorf("PrunedThrough = %d, want 2000: a prune never moves the watermark back", got)
		}
	})
	t.Run("the mark outlives the rows and the workspace record", func(t *testing.T) {
		p := build(t)
		if _, err := Prune(t.Context(), p, time.UnixMilli(100000), ""); err != nil {
			t.Fatal(err)
		}
		db := openRaw(t, p)
		var n int
		if err := db.QueryRow(`SELECT (SELECT COUNT(*) FROM changes) + (SELECT COUNT(*) FROM workspaces)`).Scan(&n); err != nil || n != 0 {
			t.Fatalf("setup: the prune must leave no change and no workspace: %d, %v", n, err)
		}
		if got := ms(coverageOf(t, p, wsA)); got != 9000 {
			t.Errorf("PrunedThrough = %d, want 9000 although nothing else of the root is left", got)
		}
	})
	t.Run("a prune leaves the start alone", func(t *testing.T) {
		p := build(t)
		if err := SetRecording(p, wsA, true, time.UnixMilli(500)); err != nil {
			t.Fatal(err)
		}
		if _, err := Prune(t.Context(), p, time.UnixMilli(5000), ""); err != nil {
			t.Fatal(err)
		}
		c := coverageOf(t, p, wsA)
		if !c.Started.Equal(time.UnixMilli(500)) || ms(c) != 2000 {
			t.Errorf("coverage = %+v, want both the start (500 ms) and the prune (2000 ms)", c)
		}
	})
	t.Run("a prune cut short is marked exactly as far as it deleted", func(t *testing.T) {
		// Each chunk marks what it removes in the transaction that removes it, so
		// stopping after any chunk leaves the watermark at that chunk's newest row:
		// neither short of what is gone nor ahead of what is still there.
		p := build(t)
		db, err := openSecondWriter(p, "test")
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		where, args := pruneScope(time.UnixMilli(5000), "")
		// In sequence order the scope holds A@1000, A@2000 and B@3000.
		for _, step := range []struct{ a, b int64 }{{1000, 0}, {2000, 0}, {2000, 3000}} {
			if n, err := deleteChunk(db, where, args, 1, pruneHooks{}); err != nil || n != 1 {
				t.Fatalf("deleteChunk = %d, %v; want one row", n, err)
			}
			if a, b := ms(coverageOf(t, p, wsA)), ms(coverageOf(t, p, wsB)); a != step.a || b != step.b {
				t.Errorf("watermarks (A, B) = (%d, %d), want (%d, %d)", a, b, step.a, step.b)
			}
		}
		if n, err := deleteChunk(db, where, args, 1, pruneHooks{}); err != nil || n != 0 {
			t.Fatalf("a chunk past the scope = %d, %v; want nothing", n, err)
		}
		if a, b := ms(coverageOf(t, p, wsA)), ms(coverageOf(t, p, wsB)); a != 2000 || b != 3000 {
			t.Errorf("an empty chunk moved the watermarks to (%d, %d), want (2000, 3000)", a, b)
		}
	})
}

// Coverage, which reads no root, leaves the marks unset.
func TestCoverageWithoutARootReadsNoMarks(t *testing.T) {
	root := t.TempDir()
	p := filepath.Join(t.TempDir(), "h.db")
	if err := SetRecording(p, root, true, time.UnixMilli(1000)); err != nil {
		t.Fatal(err)
	}
	r, err := OpenReadOnlyAt(p)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	c, err := r.Coverage()
	if err != nil {
		t.Fatal(err)
	}
	if !c.Started.IsZero() || !c.PrunedThrough.IsZero() {
		t.Errorf("Coverage() = %+v, want no marks: they belong to a root", c)
	}
	// Control: the same file with the root asked for does carry its start.
	if got := coverageOf(t, p, root).Started; got.IsZero() {
		t.Error("control: CoverageOf(root) must carry the start")
	}
}

// queryPlan is the plan SQLite chose for q, one line per step.
func queryPlan(t *testing.T, db *sql.DB, q string, args ...any) string {
	t.Helper()
	rows, err := db.Query(`EXPLAIN QUERY PLAN `+q, args...)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var lines []string
	for rows.Next() {
		var id, parent, unused int
		var detail string
		if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
			t.Fatal(err)
		}
		lines = append(lines, detail)
	}
	return strings.Join(lines, "\n")
}

// The prune watermark reads the chunk of rows the prune is about to delete; on a
// history of millions of rows it must neither scan them all nor scan them again for
// each chunk. Its scope is the delete's own (chunkScope), so the delete's index is
// the one it should use, and the chunk is then looked up by sequence number.
func TestMarkPrunedAndMarksReadUseAnIndex(t *testing.T) {
	p := filepath.Join(t.TempDir(), "h.db")
	s, err := Open(p, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close(context.Background())

	for _, tc := range []struct {
		name, workspace, index string
	}{
		{"every workspace", "", "idx_ch_ts_seq"},
		{"one workspace", t.TempDir(), "idx_ch_ws_ts"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			where, args := pruneScope(time.UnixMilli(5000), tc.workspace)
			plan := queryPlan(t, s.db, markPrunedQuery(chunkScope(where)), append(args, pruneChunk)...)
			t.Logf("plan:\n%s", plan)
			if strings.Contains(plan, "SCAN c") || strings.Contains(plan, "SCAN changes") {
				t.Errorf("the watermark scans every change:\n%s", plan)
			}
			if !strings.Contains(plan, tc.index) {
				t.Errorf("the watermark does not use %s:\n%s", tc.index, plan)
			}
		})
	}
	t.Run("a root's marks are a primary-key lookup", func(t *testing.T) {
		plan := queryPlan(t, s.db, marksQuery, "/root")
		t.Logf("plan:\n%s", plan)
		if !strings.Contains(plan, "SEARCH marks USING INDEX sqlite_autoindex_marks_1 (root=?)") {
			t.Errorf("the marks read is not an index lookup:\n%s", plan)
		}
	})
}
