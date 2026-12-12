package history

import (
	"database/sql"
	"strconv"
	"time"
)

// Coverage is how far back history.db can speak for, as far as the file itself
// shows. A write before First, or one in a stretch the writer later dropped, left
// no row, so "no row" means nothing there.
type Coverage struct {
	// First is the time of the oldest change row; the zero Time when there is none.
	First time.Time
	// LastDrop is when the writer last dropped a row it could not keep (the queue
	// and its overflow were both full); the zero Time if it never has. The meta
	// table holds only the most recent drop, so an earlier one is not visible.
	LastDrop time.Time
	// Started and PrunedThrough belong to one project root (CoverageOf; Coverage
	// leaves them zero). Started is when history began recording for it, or began
	// again after it was switched off, so a write made before it left no row; the
	// zero Time when no start is recorded, which vouches for nothing.
	// PrunedThrough is the time of the newest row a prune removed from it, so a
	// write at or before it may have had a row that is gone; zero if none was.
	Started       time.Time
	PrunedThrough time.Time
}

// Empty reports that the file holds no change row, so it can vouch for nothing.
func (c Coverage) Empty() bool { return c.First.IsZero() }

// Coverage reads the span the history can vouch for, across every project. A nil
// or schema-less reader has no coverage, which is the same answer as an empty
// history.
func (r *Reader) Coverage() (Coverage, error) { return r.CoverageOf("") }

// CoverageOf is Coverage with the Started and PrunedThrough marks of root, a
// project root as the daemon attributes a write (a path is canonicalised the way
// the writer files it). The empty root asks for no marks.
func (r *Reader) CoverageOf(root string) (Coverage, error) {
	if r == nil || r.v == 0 {
		return Coverage{}, nil
	}
	var first sql.NullInt64
	if err := r.db.QueryRow(`SELECT MIN(ts_ms) FROM changes`).Scan(&first); err != nil {
		return Coverage{}, err
	}
	var c Coverage
	if first.Valid {
		c.First = time.UnixMilli(first.Int64)
	}
	meta, err := r.Meta()
	if err != nil {
		return Coverage{}, err
	}
	if ms, err := strconv.ParseInt(meta["last_drop_at_ms"], 10, 64); err == nil && ms > 0 {
		c.LastDrop = time.UnixMilli(ms)
	}
	if root != "" {
		if err := r.marks(root, &c); err != nil {
			return Coverage{}, err
		}
	}
	return c, nil
}
