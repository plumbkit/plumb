package topology

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/plumbkit/plumb/internal/sqlitex"
)

func TestWorthCompacting(t *testing.T) {
	const mib = 1 << 20
	for _, tc := range []struct {
		name        string
		total, free int64
		want        bool
	}{
		{"nothing free", 500 * mib, 0, false},
		{"a large file with ordinary slack", 1000 * mib, 100 * mib, false},
		{"mostly free but small", 40 * mib, 30 * mib, false},
		{"just under the byte floor", 100 * mib, 64*mib - 1, false},
		{"at both floors", 256 * mib, 64 * mib, true},
		{"mostly free and large", 754 * mib, 473 * mib, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := worthCompacting(sqlitex.Space{TotalBytes: tc.total, FreeBytes: tc.free}, compactMinFreeBytes); got != tc.want {
				t.Errorf("worthCompacting(%d of %d free) = %v, want %v", tc.free, tc.total, got, tc.want)
			}
		})
	}
}

// fileSize is the size of the database file alone: what a user sees on disk.
func fileSize(t *testing.T, path string) int64 {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return info.Size()
}

func spaceOf(t *testing.T, db *sql.DB) sqlitex.Space {
	t.Helper()
	s, err := sqlitex.SpaceOf(context.Background(), db)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// bulkyTree is a workspace whose bulk/ directory dwarfs the rest of it.
func bulkyTree() map[string]string {
	files := map[string]string{"keep/kept.go": "package keep\n\nfunc KeptSymbol() {}\n"}
	for i := range 40 {
		var b strings.Builder
		b.WriteString("package bulk\n")
		for j := range 60 {
			fmt.Fprintf(&b, "\nfunc Bulk%02dN%02d() {}\n", i, j)
		}
		files[fmt.Sprintf("bulk/f%02d.go", i)] = b.String()
	}
	return files
}

// Excluding a tree must take its rows out of the index AND its bytes off the disk,
// and leave the FTS index still pointing at the right nodes: topology_fts finds a
// node by rowid, which a rewrite may only keep because the id is an INTEGER PRIMARY
// KEY.
func TestResync_ExcludingATreeShrinksTheIndex(t *testing.T) {
	dir := t.TempDir()
	writeIndexTree(t, dir, bulkyTree())
	idx, db := newTestIndexer(t, dir)
	idx.compactMinFree = 1
	path := DBPath(dir)

	idx.runQueueCycle(indexOp{kind: opResync})
	if n := countRows(t, db, "topology_nodes"); n < 2000 {
		t.Fatalf("setup: indexed %d nodes, want the bulk tree in the index", n)
	}
	if _, err := db.Exec(`PRAGMA wal_checkpoint(TRUNCATE)`); err != nil {
		t.Fatal(err)
	}
	before := fileSize(t, path)

	idx.excludePatterns = []string{"bulk/**"}
	idx.runQueueCycle(indexOp{kind: opResync})

	var bulk int
	if err := db.QueryRow(`SELECT COUNT(*) FROM topology_files WHERE path LIKE 'bulk/%'`).Scan(&bulk); err != nil {
		t.Fatal(err)
	}
	if bulk != 0 {
		t.Errorf("%d excluded files are still indexed", bulk)
	}
	if after := fileSize(t, path); after > before/2 {
		t.Errorf("the index file is %d bytes after the exclude, was %d: the space was not given back", after, before)
	}
	res, err := Search(context.Background(), db, "KeptSymbol", SearchOpts{Limit: 5})
	if err != nil {
		t.Fatal(err)
	}
	if len(res) == 0 || res[0].Node.Name != "KeptSymbol" {
		t.Errorf("search after compaction = %+v, want KeptSymbol", res)
	}
}

// An index in steady use must not be rewritten on every resync.
func TestCompactIfSparse_LeavesAFullIndexAlone(t *testing.T) {
	dir := t.TempDir()
	writeIndexTree(t, dir, bulkyTree())
	idx, db := newTestIndexer(t, dir)
	idx.runQueueCycle(indexOp{kind: opResync})
	if compactIfSparse(context.Background(), db, slog.Default(), 1) {
		t.Errorf("compacted an index with %+v", spaceOf(t, db))
	}
}

// A schema upgrade drops every table. It must not leave the old index's size behind
// as free pages.
func TestOpenDB_SchemaUpgradeGivesTheSpaceBack(t *testing.T) {
	path := filepath.Join(t.TempDir(), "topology.db")
	db, err := openDB(path)
	if err != nil {
		t.Fatal(err)
	}
	// One row per 1 MiB until the free space clears the production floor.
	if _, err := db.Exec(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i < ?)
		INSERT INTO topology_meta(key, value) SELECT 'bulk' || i, hex(zeroblob(524288)) FROM n`,
		compactMinFreeBytes>>20+8); err != nil {
		t.Fatal(err)
	}
	if err := sqlitex.StampVersion(db, SchemaVersion-1); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	before := fileSize(t, path)

	db, err = openDB(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if before < compactMinFreeBytes {
		t.Fatalf("setup: the old index is only %d bytes", before)
	}
	if after := fileSize(t, path); after > 1<<20 {
		t.Errorf("the index file is %d bytes after the upgrade, was %d", after, before)
	}
}
