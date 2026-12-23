package sqlitex

import (
	"context"
	"database/sql"
	"fmt"
)

// Space is how a database file's pages are used.
type Space struct {
	// TotalBytes is the size of the database: every page, used or free.
	TotalBytes int64
	// FreeBytes is the part of it on the freelist. SQLite keeps the pages of
	// deleted rows for reuse and never shortens the file by itself.
	FreeBytes int64
}

// SpaceOf reads how db's pages are used. It costs three header reads, whatever the
// size of the database.
func SpaceOf(ctx context.Context, db *sql.DB) (Space, error) {
	var pageSize, pages, free int64
	for _, q := range []struct {
		pragma string
		into   *int64
	}{
		{"PRAGMA page_size", &pageSize},
		{"PRAGMA page_count", &pages},
		{"PRAGMA freelist_count", &free},
	} {
		if err := db.QueryRowContext(ctx, q.pragma).Scan(q.into); err != nil {
			return Space{}, fmt.Errorf("sqlitex: %s: %w", q.pragma, err)
		}
	}
	return Space{TotalBytes: pages * pageSize, FreeBytes: free * pageSize}, nil
}

// Compact rewrites db without its free pages and gives the space back to the file
// system. It takes the write lock for as long as the rewrite lasts, so writers wait
// out their busy timeout; under WAL, readers carry on. It needs free disk space of up
// to twice the live data, and a failure leaves the database as it was.
//
// The rewrite goes through the WAL, so the file only shrinks at a checkpoint. Compact
// runs one, and shrunk reports whether it went through: a reader still on the old
// snapshot holds it back. That is not an error. The compacted pages are committed, the
// next checkpoint SQLite runs by itself (once the WAL is long enough) shortens the file,
// and walSizeLimit then shortens the WAL.
func Compact(ctx context.Context, db *sql.DB) (shrunk bool, err error) {
	if _, err := db.ExecContext(ctx, `VACUUM`); err != nil {
		return false, fmt.Errorf("sqlitex: vacuum: %w", err)
	}
	var busy, logged, checkpointed int
	if err := db.QueryRowContext(ctx, `PRAGMA wal_checkpoint(TRUNCATE)`).Scan(&busy, &logged, &checkpointed); err != nil {
		return false, fmt.Errorf("sqlitex: checkpoint after vacuum: %w", err)
	}
	return busy == 0, nil
}
