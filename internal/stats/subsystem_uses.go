package stats

// subsystem_uses.go — how often the parts of plumb that are not MCP tools get
// used: the terminal dashboard, the web UI and the quality runner (PLAN-580).
// tool_calls records every tool call, minimal_diff_review included (the only
// way into internal/minchange), but these three had no row at all, so nothing
// could weigh what they cost to maintain against how much they are used.
//
// A row is a name, a time and the plumb version, nothing else: no workspace, no
// session, no content. The daemon is its only writer, through Writer, like
// every other row in this database.

import (
	"fmt"
	"slices"
	"time"
)

// subsystemUsesDDL is the subsystem_uses table (schema v24), shared by the
// baseline schema and the v23→v24 migration so the two cannot drift.
const subsystemUsesDDL = `CREATE TABLE IF NOT EXISTS subsystem_uses (
    id        INTEGER PRIMARY KEY AUTOINCREMENT,
    subsystem TEXT    NOT NULL,
    used_at   INTEGER NOT NULL,
    version   TEXT    NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS idx_su_subsystem ON subsystem_uses(subsystem, used_at);`

// Subsystem names a counted part of plumb. The set is closed: a row is a GROUP
// BY key, so an invented name would be a bucket nobody reads.
type Subsystem string

const (
	// SubsystemQuality is one quality runner started for a session (the
	// [quality] analysers run after writes).
	SubsystemQuality Subsystem = "quality"
	// SubsystemTUI is one launch of the terminal dashboard (bare `plumb`).
	SubsystemTUI Subsystem = "tui"
	// SubsystemWeb is one successful `plumb web` start of the web UI.
	SubsystemWeb Subsystem = "web"
)

var allSubsystems = []Subsystem{SubsystemQuality, SubsystemTUI, SubsystemWeb}

// AllSubsystems returns every counted subsystem in sorted order, as a copy.
func AllSubsystems() []Subsystem { return slices.Clone(allSubsystems) }

// Valid reports whether s is one of the counted subsystems.
func (s Subsystem) Valid() bool { return slices.Contains(allSubsystems, s) }

// recordSubsystemUse inserts one use. An unknown name is refused rather than
// stored.
func (d *DB) recordSubsystemUse(s Subsystem, at time.Time, version string) error {
	if d == nil {
		return nil
	}
	if !s.Valid() {
		return fmt.Errorf("stats: unknown subsystem %q", s)
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if _, err := d.db.Exec(`INSERT INTO subsystem_uses (subsystem, used_at, version) VALUES (?, ?, ?)`,
		string(s), at.UnixMilli(), version); err != nil {
		return fmt.Errorf("stats: insert subsystem use: %w", err)
	}
	return nil
}

// SubsystemUseCounts counts the uses of each subsystem since since (the zero
// time counts all of them). Every counted subsystem is in the map, at zero when
// unused, so a reader can tell "never used" from "not reported".
func (d *DB) SubsystemUseCounts(since time.Time) (map[Subsystem]int, error) {
	counts := make(map[Subsystem]int, len(allSubsystems))
	for _, s := range allSubsystems {
		counts[s] = 0
	}
	if d == nil {
		return counts, nil
	}
	var from int64
	if !since.IsZero() {
		from = since.UnixMilli()
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	rows, err := d.db.Query(`SELECT subsystem, COUNT(*) FROM subsystem_uses WHERE used_at >= ? GROUP BY subsystem`, from)
	if err != nil {
		return nil, fmt.Errorf("stats: subsystem use counts: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var name string
		var n int
		if err := rows.Scan(&name, &n); err != nil {
			return nil, fmt.Errorf("stats: subsystem use counts: %w", err)
		}
		if s := Subsystem(name); s.Valid() {
			counts[s] = n
		}
	}
	return counts, rows.Err()
}
