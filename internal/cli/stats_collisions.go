package cli

// stats_collisions.go — `plumb stats collisions`: how often a write was refused
// because the file changed under the agent, and who changed it.

import (
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/plumbkit/plumb/internal/history"
	"github.com/plumbkit/plumb/internal/stats"
	"github.com/plumbkit/plumb/internal/textfmt"
)

var (
	collisionsFlagSince     string
	collisionsFlagStatsDB   string
	collisionsFlagHistoryDB string
)

var statsCollisionsCmd = &cobra.Command{
	Use:   "collisions",
	Short: "Show how often a write was refused because the file changed, and who changed it",
	Long: `Count the stale-read refusals in the stats database and say who changed each
file, from the change history.

Two answers are given, because they differ. The windowed one asks whether
history.db recorded a write to the file in the six hours before the refusal, by
another agent, only by the refused agent, or by nobody. It is a guess about when.
The chain one compares the file's content at the refusal (its sha256, which the
refusal text records) with what the newest recorded write left behind: equal, and
that write is on disk, so the file was changed through plumb and the row says by
whom; different, and something plumb did not record changed it (an editor, a
formatter, git or a native tool). A refusal the history cannot speak for, because
it predates the first recorded change or history was off, is unknown and never
counted as outside plumb.

Run it with --stats-db and --history-db to read copies of the databases.`,
	Args: cobra.NoArgs,
	RunE: runStatsCollisions,
}

func init() {
	f := statsCollisionsCmd.Flags()
	f.StringVar(&collisionsFlagSince, "since", "", "only count refusals since this date (2026-10-01, UTC), RFC 3339 time or age (7d, 2w); default: all recorded refusals")
	f.StringVar(&collisionsFlagStatsDB, "stats-db", "", "stats database to read (default: the daemon's stats.db)")
	f.StringVar(&collisionsFlagHistoryDB, "history-db", "", "history database to read (default: the daemon's history.db)")
	statsCmd.AddCommand(statsCollisionsCmd)
}

// parseCollisionsSince reads --since as a calendar date (UTC midnight, the day a
// report is usually quoted from), an RFC 3339 time, or an age as `plumb stats
// --since` takes. Empty is no lower bound.
func parseCollisionsSince(s string, now time.Time) (time.Time, error) {
	if s == "" {
		return time.Time{}, nil
	}
	if t, err := time.Parse(time.DateOnly, s); err == nil {
		return t, nil
	}
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t, nil
	}
	age, err := parseAge(s)
	if err != nil {
		return time.Time{}, fmt.Errorf("--since %q: expected a date like 2026-10-01, an RFC 3339 time, or an age like 7d or 2w", s)
	}
	return now.Add(-age), nil
}

// openCollisionHistory opens history.db read-only. A missing file is an empty
// history, not an error: a machine that never recorded history has no peer
// writes to find, and the report says so.
func openCollisionHistory(path string) (*history.Reader, error) {
	if _, err := os.Stat(path); os.IsNotExist(err) {
		return nil, nil
	}
	return history.OpenReadOnlyAt(path)
}

func runStatsCollisions(cmd *cobra.Command, _ []string) error {
	since, err := parseCollisionsSince(collisionsFlagSince, time.Now())
	if err != nil {
		return err
	}
	statsPath, historyPath := collisionsFlagStatsDB, collisionsFlagHistoryDB
	if statsPath == "" {
		statsPath = stats.DBPathFor()
	}
	if historyPath == "" {
		historyPath = history.DBPath()
	}
	out := cmd.OutOrStdout()

	db, err := stats.OpenReadOnlyAt(statsPath)
	if err != nil {
		return fmt.Errorf("opening stats db: %w", err)
	}
	if db == nil {
		return fmt.Errorf("no stats database at %s", statsPath)
	}
	defer db.Close()
	hist, err := openCollisionHistory(historyPath)
	if err != nil {
		return fmt.Errorf("opening history db: %w", err)
	}
	defer hist.Close()

	refs, err := db.StaleRefusals(since)
	if err != nil {
		return err
	}
	rep, err := buildCollisionReport(refs, hist)
	if err != nil {
		return err
	}
	rep.Since = since
	renderCollisions(out, rep, collisionSources{stats: statsPath, history: historyPath, historyFound: hist != nil})
	return nil
}

// collisionSources names the files the report was read from, so a figure can
// always be traced to its database.
type collisionSources struct {
	stats, history string
	historyFound   bool
}

func pct(n, of int) string {
	if of == 0 {
		return "   -"
	}
	return fmt.Sprintf("%3.0f%%", 100*float64(n)/float64(of))
}

func renderCollisions(w io.Writer, rep collisionReport, src collisionSources) {
	renderCollisionsHeader(w, rep, src)
	if rep.Stale == 0 {
		fmt.Fprintln(w, "\nNo stale-read refusals in this window.")
		return
	}
	renderCollisionsWindowed(w, rep)
	renderCollisionsChain(w, rep)
	renderCollisionsRecorded(w, rep)
}

func renderCollisionsHeader(w io.Writer, rep collisionReport, src collisionSources) {
	window := "all recorded refusals"
	if !rep.Since.IsZero() {
		window = "since " + rep.Since.UTC().Format(time.DateOnly)
	}
	fmt.Fprintf(w, "Stale-read collisions, %s\n", window)
	fmt.Fprintf(w, "  stats.db    %s\n", src.stats)
	switch {
	case !src.historyFound:
		fmt.Fprintf(w, "  history.db  %s (not found: no recorded writes, so every refusal is unknown)\n", src.history)
	case rep.Coverage.Empty():
		fmt.Fprintf(w, "  history.db  %s (holds no changes: every refusal is unknown)\n", src.history)
	default:
		fmt.Fprintf(w, "  history.db  %s (changes recorded since %s)\n", src.history, rep.Coverage.First.UTC().Format(time.DateTime+" UTC"))
	}
	fmt.Fprintf(w, "\nRefusals           %4d\n", rep.Total)
	fmt.Fprintf(w, "  stale            %4d  the file changed after the agent read it\n", rep.Stale)
	fmt.Fprintf(w, "  unread           %4d  strict mode: the agent never read it\n", rep.Unread)
	if rep.Other > 0 {
		fmt.Fprintf(w, "  other            %4d  worded neither way (not classified)\n", rep.Other)
	}
	if rep.Stale > 0 {
		fmt.Fprintf(w, "Of the %d stale, %d passed expected_mtime or expected_sha (%s).\n", rep.Stale, rep.PassedToken, strings.TrimSpace(pct(rep.PassedToken, rep.Stale)))
	}
}

// renderCollisionsWindowed prints the plan's baseline.
func renderCollisionsWindowed(w io.Writer, rep collisionReport) {
	fmt.Fprintf(w, "\nWho changed it, by the %d h window before each refusal (a guess about when)\n", int(collisionWindow/time.Hour))
	rows := []struct {
		group windowGroup
		label string
	}{
		{groupPeer, "another agent's recorded write"},
		{groupOwn, "only the agent's own recorded writes"},
		{groupNone, "no recorded write"},
	}
	for _, r := range rows {
		n := rep.GroupTotal(r.group)
		fmt.Fprintf(w, "  %-44s %4d  %s\n", r.label, n, pct(n, rep.Stale))
	}
	if n := rep.GroupTotal(groupNoHistory); n > 0 {
		fmt.Fprintf(w, "  %-44s %4d  %s\n", "outside history's coverage (not classified)", n, pct(n, rep.Stale))
	}
	if p := rep.Peer; rep.GroupTotal(groupPeer) > 0 {
		fmt.Fprintf(w, "  peer-caused: %d on another connection, %d a parent or sub-agent on the same connection; on %s; median %s before the refusal, max %s\n",
			p.OtherConnection, p.SameConnection, fmt.Sprintf("%d %s", p.Days, textfmt.Plural(p.Days, "day", "days")), shortAge(p.MedianAge), shortAge(p.MaxAge))
	}
	if rep.Truncated > 0 {
		fmt.Fprintf(w, "  %d refusals had a window that filled the %d-row page; those were classified from the newest rows only\n", rep.Truncated, collisionPageLimit)
	}
}

func shortAge(d time.Duration) string {
	if d < time.Hour {
		return fmt.Sprintf("%.0f min", d.Minutes())
	}
	return fmt.Sprintf("%.1f h", d.Hours())
}

// renderCollisionsChain prints the cross-tab: what the sha chain says is on disk,
// against the window's guess.
func renderCollisionsChain(w io.Writer, rep collisionReport) {
	fmt.Fprintf(w, "\nWhat is on disk, by the sha chain (the file's content at the refusal against the newest recorded write)\n")
	fmt.Fprintf(w, "  %-46s %11s %9s %9s %11s %5s\n", "", "peer window", "own only", "no write", "no history", "all")
	verdicts := []struct {
		v     chainVerdict
		label string
	}{
		{verdictSelf, "proven self (the agent's own recorded write)"},
		{verdictPeer, "another agent's recorded write"},
		{verdictOutside, "outside plumb (no recorded write made it)"},
		{verdictUnproven, "unproven (refusal text has no current sha)"},
		{verdictUnknown, "unknown (history cannot vouch)"},
	}
	for _, vr := range verdicts {
		var row [numGroups]int
		all := 0
		for g := range numGroups {
			row[g] = rep.Cells[g][vr.v]
			all += row[g]
		}
		fmt.Fprintf(w, "  %-46s %11d %9d %9d %11d %5d\n", vr.label, row[groupPeer], row[groupOwn], row[groupNone], row[groupNoHistory], all)
	}
	fmt.Fprintln(w, "\"Proven self\" says a recorded write by the refused agent is exactly what is on disk; an older refusal does not")
	fmt.Fprintln(w, "record which version the agent had read, so a peer's write before the window is not ruled out.")
}

// renderCollisionsRecorded prints the cause the refusal itself stated at the time,
// for the refusals recorded since attribution shipped.
func renderCollisionsRecorded(w io.Writer, rep collisionReport) {
	total := 0
	for _, n := range rep.Recorded {
		total += n
	}
	if total == 0 {
		return
	}
	fmt.Fprintf(w, "\nCause stated in the refusal itself (%d refusals carry one)\n", total)
	for _, c := range []string{"peer", "self", "outside plumb", "touched", "unknown"} {
		if n := rep.Recorded[c]; n > 0 {
			fmt.Fprintf(w, "  %-14s %4d  %s\n", c, n, pct(n, total))
		}
	}
}
