package topology

import (
	"context"
	"database/sql"
	"log/slog"

	"github.com/plumbkit/plumb/internal/sqlitex"
	"github.com/plumbkit/plumb/internal/textfmt"
)

// compact.go — giving the index's free space back to the file system.
//
// SQLite reuses the pages of deleted rows but never shortens the file, so an index
// that was once large stays that large on disk for good: after a tree is excluded, a
// branch with a vendored copy is left, or a schema bump drops every table. The index
// is compacted at the two moments that free pages in bulk: a schema rebuild
// (ensureSchemaVersion), when there is next to nothing left to copy, and a completed
// full resync, whose prune is what removes a whole tree.

const (
	// compactMinFreeBytes is the least free space worth a rewrite. Below it the
	// saving does not pay for copying the live data.
	compactMinFreeBytes = 64 << 20
	// compactMinFreeShare is the least share of the file that must be free. An index
	// in steady use keeps a few per cent free from ordinary re-indexing and reuses
	// it; a quarter only builds up when rows leave and do not come back.
	compactMinFreeShare = 0.25
)

// worthCompacting reports whether s has enough free space, both in bytes and as a
// share of the file, to pay for a rewrite.
func worthCompacting(s sqlitex.Space, minFree int64) bool {
	return s.FreeBytes >= minFree && float64(s.FreeBytes) >= compactMinFreeShare*float64(s.TotalBytes)
}

// compactIfSparse compacts db when worthCompacting says so, and reports whether it
// did. Compaction is maintenance: a failure (a full disk, a lock another process
// holds) is logged, leaves the index usable, and is tried again after the next full
// resync. log names the index.
func compactIfSparse(ctx context.Context, db *sql.DB, log *slog.Logger, minFree int64) bool {
	before, err := sqlitex.SpaceOf(ctx, db)
	if err != nil {
		log.Warn("topology: could not measure the index's free space", "err", err)
		return false
	}
	if !worthCompacting(before, minFree) {
		return false
	}
	shrunk, err := sqlitex.Compact(ctx, db)
	if err != nil {
		log.Warn("topology: compacting the index did not finish", "err", err)
		return false
	}
	log.Info("topology: compacted the index", "was", textfmt.HumanBytes(before.TotalBytes),
		"free", textfmt.HumanBytes(before.FreeBytes), "file_shrunk", shrunk)
	return true
}
