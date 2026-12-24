package cli

// stats_collisions_test.go — `plumb stats collisions` against real stats.db and
// history.db files built here from synthetic rows. No recorded history of anyone's
// real work is used or needed: the files are made in a temp dir.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"

	"github.com/plumbkit/plumb/internal/history"
	"github.com/plumbkit/plumb/internal/stats"
	"github.com/plumbkit/plumb/internal/testkit"
	"github.com/plumbkit/plumb/internal/toolerror"
)

// collisionDBs are the two files a fixture wrote.
type collisionDBs struct {
	stats, history string
	root           string
}

// writeCollisionDBs builds a stats.db with the refusals below and, when
// withHistory, a history.db with the writes that explain them. Everything sits
// at t0 (2026-10-15 12:00 UTC), so `--since 2026-10-01` includes it all.
//
//	main.go   stale; a peer connection's write 20 min earlier is on disk      -> peer window, peer chain
//	b.go      stale; the agent's own write 10 min earlier, then a native edit -> own window, outside plumb
//	c.go      stale; the agent's own write 5 min earlier is on disk           -> own window, proven self
//	d.go      unread (strict mode)                                            -> not a collision
func writeCollisionDBs(t *testing.T, withHistory bool) collisionDBs {
	t.Helper()
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	root := testkit.TempDir(t)
	file := func(name string) string { return filepath.Join(root, name) }

	db, err := stats.Open()
	if err != nil {
		t.Fatalf("stats.Open: %v", err)
	}
	refuse := func(session, msg string) {
		t.Helper()
		err := db.Record(stats.Call{
			Tool: "edit_file", SessionID: session, Workspace: root, CalledAt: t0, ErrorMsg: msg,
			InputJSON: `{"expected_mtime":"2026-10-15T11:00:00Z"}`,
			ErrorKind: toolerror.KindUnreadOrStale, RemediationClass: toolerror.ClassReRead, ErrorRetryable: true,
		})
		if err != nil {
			t.Fatalf("Record: %v", err)
		}
	}
	refuse("me-a", mtimeMsg(file("main.go"), shaHex("peer's edit")))
	refuse("me-b", mtimeMsg(file("b.go"), shaHex("formatted by hand")))
	refuse("me-c", mtimeMsg(file("c.go"), shaHex("own edit")))
	refuse("me-d", `edit_file: strict mode — "`+file("d.go")+`" has not been read in this daemon session`)
	db.Close()

	out := collisionDBs{stats: stats.DBPathFor(), history: history.DBPath(), root: root}
	hs, err := history.Open(out.history, history.Options{})
	if err != nil {
		t.Fatalf("history.Open: %v", err)
	}
	if withHistory {
		write := func(path, session string, ago time.Duration, content string) {
			hs.Enqueue(history.Item{
				Workspace: root, CallID: "c", SessionID: session, SessionName: session,
				Change: history.Change{
					At: t0.Add(-ago), Op: history.OpUpdate, Kind: history.KindFile, Tool: "edit_file", Path: path,
					Before: history.SideFromBytes([]byte("before")), After: history.SideFromBytes([]byte(content)),
				},
			})
		}
		write(file("main.go"), "peer-conn", 20*time.Minute, "peer's edit")
		write(file("b.go"), "me-b", 10*time.Minute, "own edit")
		write(file("c.go"), "me-c", 5*time.Minute, "own edit")
	}
	if err := hs.Sync(context.Background()); err != nil {
		t.Fatalf("history Sync: %v", err)
	}
	if err := hs.Close(context.Background()); err != nil {
		t.Fatalf("history Close: %v", err)
	}
	return out
}

// runCollisions runs the command as `plumb stats collisions <flags>` would.
func runCollisions(t *testing.T, since, statsDB, historyDB string) (string, error) {
	t.Helper()
	prev := [3]string{collisionsFlagSince, collisionsFlagStatsDB, collisionsFlagHistoryDB}
	t.Cleanup(func() {
		collisionsFlagSince, collisionsFlagStatsDB, collisionsFlagHistoryDB = prev[0], prev[1], prev[2]
	})
	collisionsFlagSince, collisionsFlagStatsDB, collisionsFlagHistoryDB = since, statsDB, historyDB
	var out bytes.Buffer
	cmd := &cobra.Command{}
	cmd.SetOut(&out)
	err := runStatsCollisions(cmd, nil)
	return out.String(), err
}

// line asserts the report has a line matching label followed by the counts, in
// order, and fails with the whole report otherwise.
func requireLine(t *testing.T, report, label string, counts ...string) {
	t.Helper()
	re := regexp.MustCompile(`(?m)^\s*` + regexp.QuoteMeta(label) + `\s+` + strings.Join(counts, `\s+`) + `(\s|$)`)
	if !re.MatchString(report) {
		t.Errorf("no line %q with counts %v in:\n%s", label, counts, report)
	}
}

func TestStatsCollisions_Report(t *testing.T) {
	dbs := writeCollisionDBs(t, true)
	report, err := runCollisions(t, "2026-10-01", "", "")
	if err != nil {
		t.Fatalf("collisions: %v", err)
	}
	requireLine(t, report, "Refusals", "4")
	requireLine(t, report, "stale", "3")
	requireLine(t, report, "unread", "1")
	requireLine(t, report, "another agent's recorded write", "1")
	requireLine(t, report, "only the agent's own recorded writes", "2")
	requireLine(t, report, "no recorded write", "0")
	// The cross-tab columns are: peer window, own only, no write, no history, all.
	requireLine(t, report, "proven self (the agent's own recorded write)", "0", "1", "0", "0", "1")
	requireLine(t, report, "another agent's recorded write", "1", "0", "0", "0", "1")
	requireLine(t, report, "outside plumb (no recorded write made it)", "0", "1", "0", "0", "1")
	requireLine(t, report, "unknown (history cannot vouch)", "0", "0", "0", "0", "0")
	for _, want := range []string{
		"since 2026-10-01",
		"stats.db    " + dbs.stats,
		"history.db  " + dbs.history,
		"peer-caused: 1 on another connection, 0 a parent or sub-agent on the same connection; on 1 day; median 20 min",
		"Of the 3 stale, 3 passed expected_mtime or expected_sha",
	} {
		if !strings.Contains(report, want) {
			t.Errorf("report lacks %q:\n%s", want, report)
		}
	}
}

// The plan's control: against an empty history.db the peer count is 0, not an
// error, and nothing is declared outside plumb.
func TestStatsCollisions_EmptyHistoryIsZeroPeersNotAnError(t *testing.T) {
	writeCollisionDBs(t, false)
	report, err := runCollisions(t, "2026-10-01", "", "")
	if err != nil {
		t.Fatalf("an empty history.db must not be an error: %v", err)
	}
	requireLine(t, report, "stale", "3")
	requireLine(t, report, "another agent's recorded write", "0", "0%")
	requireLine(t, report, "unknown (history cannot vouch)", "0", "0", "0", "3", "3")
	requireLine(t, report, "outside plumb (no recorded write made it)", "0", "0", "0", "0", "0")
	if !strings.Contains(report, "holds no changes") {
		t.Errorf("the report must say the history is empty:\n%s", report)
	}
}

func TestStatsCollisions_MissingHistoryIsAnEmptyHistory(t *testing.T) {
	dbs := writeCollisionDBs(t, true)
	if err := os.Remove(dbs.history); err != nil {
		t.Fatal(err)
	}
	report, err := runCollisions(t, "2026-10-01", "", "")
	if err != nil {
		t.Fatalf("a missing history.db is not an error: %v", err)
	}
	requireLine(t, report, "unknown (history cannot vouch)", "0", "0", "0", "3", "3")
	if !strings.Contains(report, "not found") {
		t.Errorf("the report must say the history was not found:\n%s", report)
	}
}

// --stats-db and --history-db read exactly the files named, not the daemon's.
func TestStatsCollisions_ExplicitPaths(t *testing.T) {
	dbs := writeCollisionDBs(t, true)
	// The daemon's own data dir is now an empty one.
	t.Setenv("XDG_DATA_HOME", t.TempDir())

	if _, err := runCollisions(t, "2026-10-01", "", ""); err == nil || !strings.Contains(err.Error(), "no stats database") {
		t.Fatalf("control: the default paths are empty now, so the command must say so: %v", err)
	}
	report, err := runCollisions(t, "2026-10-01", dbs.stats, dbs.history)
	if err != nil {
		t.Fatalf("explicit paths: %v", err)
	}
	requireLine(t, report, "stale", "3")
	requireLine(t, report, "another agent's recorded write", "1")
}

func TestStatsCollisions_DoesNotModifyTheDatabases(t *testing.T) {
	dbs := writeCollisionDBs(t, true)
	digest := func(path string) [32]byte {
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return sha256.Sum256(b)
	}
	beforeStats, beforeHistory := digest(dbs.stats), digest(dbs.history)
	if _, err := runCollisions(t, "", "", ""); err != nil {
		t.Fatal(err)
	}
	if digest(dbs.stats) != beforeStats || digest(dbs.history) != beforeHistory {
		t.Error("the report changed a database; it must only read")
	}
}

func TestStatsCollisions_WindowAndFlags(t *testing.T) {
	writeCollisionDBs(t, true)
	report, err := runCollisions(t, "2026-10-16", "", "") // a day after every refusal
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(report, "No stale-read refusals in this window.") {
		t.Errorf("a window past every refusal must say so:\n%s", report)
	}
	requireLine(t, report, "Refusals", "0")
	// Control: the same data, a window that includes them.
	if report, _ = runCollisions(t, "2026-10-15", "", ""); !strings.Contains(report, "since 2026-10-15") {
		t.Errorf("window not echoed:\n%s", report)
	}
	requireLine(t, report, "Refusals", "4")

	if _, err := runCollisions(t, "last tuesday", "", ""); err == nil || !strings.Contains(err.Error(), "--since") {
		t.Errorf("a bad --since must name the flag: %v", err)
	}
}

func TestParseCollisionsSince(t *testing.T) {
	now := time.Date(2026, 12, 11, 9, 30, 0, 0, time.UTC)
	for _, tc := range []struct {
		in      string
		want    time.Time
		wantErr bool
	}{
		{"", time.Time{}, false},
		{"2026-10-01", time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC), false},
		{"2026-10-01T06:30:00+10:00", time.Date(2026, 9, 30, 20, 30, 0, 0, time.UTC), false},
		{"7d", now.AddDate(0, 0, -7), false},
		{"2w", now.AddDate(0, 0, -14), false},
		{"90m", now.Add(-90 * time.Minute), false},
		{"2026-13-01", time.Time{}, true},
		{"soon", time.Time{}, true},
		{"-3d", time.Time{}, true},
	} {
		got, err := parseCollisionsSince(tc.in, now)
		if (err != nil) != tc.wantErr {
			t.Errorf("parseCollisionsSince(%q) error = %v, want error %v", tc.in, err, tc.wantErr)
			continue
		}
		if !tc.wantErr && !got.Equal(tc.want) {
			t.Errorf("parseCollisionsSince(%q) = %v, want %v", tc.in, got, tc.want)
		}
	}
}

// The subcommand is registered under `plumb stats`, takes no arguments, and its
// flags exist.
func TestStatsCollisions_Registered(t *testing.T) {
	found, _, err := statsCmd.Find([]string{"collisions"})
	if err != nil || found != statsCollisionsCmd {
		t.Fatalf("`stats collisions` resolves to %v, %v", found, err)
	}
	for _, name := range []string{"since", "stats-db", "history-db"} {
		if found.Flags().Lookup(name) == nil {
			t.Errorf("flag --%s missing", name)
		}
	}
	if err := found.Args(found, []string{"extra"}); err == nil {
		t.Error("`stats collisions extra` must be refused")
	}
}
