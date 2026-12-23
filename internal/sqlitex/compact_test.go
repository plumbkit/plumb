package sqlitex

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

// A reader on an old snapshot keeps Compact from shortening the file. It must say so,
// and the file and its WAL must still shrink on their own once the reader is gone.
func TestCompact_BlockedByAReaderHealsOnALaterWrite(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "x.db")
	db, err := Open(path, Options{BusyTimeout: 1}) // do not wait for the reader
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	const rows = 40
	for _, q := range []string{
		`CREATE TABLE keep(v BLOB)`, `CREATE TABLE bulk(v BLOB)`,
		`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i < 40)
		 INSERT INTO keep SELECT zeroblob(1048576) FROM n`,
		`INSERT INTO bulk SELECT v FROM keep`,
		`DELETE FROM bulk`,
		`PRAGMA wal_checkpoint(TRUNCATE)`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	size := func(p string) int64 {
		info, err := os.Stat(p)
		if err != nil {
			t.Fatal(err)
		}
		return info.Size()
	}
	before := size(path)

	reader, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var n int
	if _, err := reader.ExecContext(ctx, `BEGIN`); err != nil {
		t.Fatal(err)
	}
	if err := reader.QueryRowContext(ctx, `SELECT COUNT(*) FROM keep`).Scan(&n); err != nil || n != rows {
		t.Fatalf("reader sees %d rows, %v", n, err)
	}
	shrunk, err := Compact(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	if shrunk || size(path) != before {
		t.Fatalf("Compact reported shrunk=%v with the file at %d of %d bytes, under a reader", shrunk, size(path), before)
	}
	if wal := size(path + "-wal"); wal <= walSizeLimit {
		t.Fatalf("setup: the WAL is only %d bytes", wal)
	}
	if _, err := reader.ExecContext(ctx, `COMMIT`); err != nil {
		t.Fatal(err)
	}
	reader.Close()

	for range 3 { // one write checkpoints, the next starts the WAL again
		if _, err := db.Exec(`INSERT INTO bulk VALUES (1)`); err != nil {
			t.Fatal(err)
		}
	}
	if after := size(path); after > before*2/3 {
		t.Errorf("the file is still %d bytes, was %d", after, before)
	}
	if wal := size(path + "-wal"); wal > walSizeLimit {
		t.Errorf("the WAL is still %d bytes, want at most %d", wal, walSizeLimit)
	}

	if shrunk, err := Compact(ctx, db); err != nil || !shrunk {
		t.Errorf("Compact with no reader = %v, %v; want the file shrunk", shrunk, err)
	}
}
