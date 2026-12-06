package cli

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/plumbkit/plumb/internal/contexthints"
	"github.com/plumbkit/plumb/internal/stats"
)

// outcomeArm describes one arm's sessions in the end-to-end fixture. Every
// session declares itself on its own unshared connection, makes `reads` read_file
// calls, `failed` edit_file calls that error, then one that succeeds
// secondsToEdit after its first call. The first `follow` sessions also call
// context_for_task naming the file the hint named. A stale session also read a
// file eight days ago, before the report's seven-day window opens.
type outcomeArm struct {
	sessions      int
	follow        int
	reads         int
	secondsToEdit int
	failed        int
	stale         bool
}

// seedOutcomeArm records one arm into both real stores: a composed hint per
// session in the ledger, and the session's calls in stats.db.
func seedOutcomeArm(t *testing.T, ledger *contexthints.Store, sdb *stats.DB, prefix string, outcome contexthints.Outcome, a outcomeArm, base time.Time) {
	t.Helper()
	for i := range a.sessions {
		sid, conn := fmt.Sprintf("%s-%02d", prefix, i), fmt.Sprintf("conn-%s-%02d", prefix, i)
		file := fmt.Sprintf("pkg/%s%02d.go", prefix, i)
		hint := base.Add(time.Duration(i) * time.Second)
		if err := ledger.Record(contexthints.Observation{
			At: hint, Workspace: "/w", SessionID: sid, Host: "claude-code", Event: "UserPromptSubmit",
			Emitted: []string{file}, EmittedBytes: 100, Outcome: outcome,
		}); err != nil {
			t.Fatalf("record observation: %v", err)
		}
		first := hint.Add(time.Second)
		call := func(tool, in string, ok bool, at time.Time) {
			t.Helper()
			if err := sdb.Record(stats.Call{SessionID: conn, Workspace: "/w", Tool: tool, InputJSON: in, Success: ok, CalledAt: at}); err != nil {
				t.Fatalf("record call: %v", err)
			}
		}
		if a.stale {
			call("read_file", `{"path":"old.go"}`, true, time.Now().Add(-8*24*time.Hour))
		}
		call("session_start", `{"detail":"brief","session_id":"`+sid+`"}`, true, first)
		for r := range a.reads {
			call("read_file", `{"path":"other.go"}`, true, first.Add(time.Second+time.Duration(r)*time.Millisecond))
		}
		if i < a.follow {
			call("context_for_task", `{"files":["`+file+`"]}`, true, first.Add(1500*time.Millisecond))
		}
		for f := range a.failed {
			call("edit_file", `{}`, false, first.Add(2*time.Second+time.Duration(f)*time.Millisecond))
		}
		call("edit_file", `{}`, true, first.Add(time.Duration(a.secondsToEdit)*time.Second))
	}
}

// TestHooksUptake_OutcomeVerdictOverBothStores drives the real `plumb hooks
// uptake` over a real ledger and a real stats.db, one fixture per branch of the
// decision rule and at each threshold's edge. Every case differs from its
// neighbour by one figure, so a threshold moved by one fails exactly one case.
func TestHooksUptake_OutcomeVerdictOverBothStores(t *testing.T) {
	same := outcomeArm{sessions: 25, reads: 6, secondsToEdit: 120, failed: 1}
	fewerReadsAndFaster := outcomeArm{sessions: 25, reads: 3, secondsToEdit: 60, failed: 1}
	withFollow := func(a outcomeArm, n int) outcomeArm { a.follow = n; return a }
	withSessions := func(a outcomeArm, n int) outcomeArm { a.sessions = n; return a }
	const drop = "drop the hint path (rule: follow-through <20% and no outcome gain)"

	for _, c := range []struct {
		name         string
		hint         outcomeArm
		holdout      outcomeArm
		verdict      contexthints.Verdict
		headline     string
		gained       int
		followed     int
		attributable int
	}{
		{"4 of 25 hints followed and no gain: drop", withFollow(same, 4), same, contexthints.VerdictDrop, drop, 0, 4, 25},
		{"5 of 25 is exactly 20%, which is not under it: keep", withFollow(same, 5), same, contexthints.VerdictKeep, "keep hints", 0, 5, 25},
		{"a gain on two measures keeps a hint nobody follows", withFollow(fewerReadsAndFaster, 2), same, contexthints.VerdictKeep, "keep hints", 2, 2, 25},
		{"a gain on one measure is no gain", withFollow(outcomeArm{sessions: 25, reads: 3, secondsToEdit: 120, failed: 1}, 2), same, contexthints.VerdictDrop, drop, 1, 2, 25},
		{"20 sessions in each arm and 20 hints is enough", withFollow(withSessions(same, 20), 3), withSessions(same, 20), contexthints.VerdictDrop, drop, 0, 3, 20},
		{"19 holdout sessions is not enough", withFollow(same, 2), withSessions(same, 19), contexthints.VerdictInsufficient, "not enough data (n<20 per arm)", 0, 2, 25},
		{"19 hint sessions is not enough", withFollow(withSessions(same, 19), 2), same, contexthints.VerdictInsufficient, "not enough data (n<20 per arm)", 0, 2, 19},
		{"no holdout at all is not enough", withFollow(same, 2), outcomeArm{}, contexthints.VerdictInsufficient, "not enough data (n<20 per arm)", 0, 2, 25},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Setenv("XDG_DATA_HOME", t.TempDir())
			t.Setenv("HOME", t.TempDir())
			base := time.Now().Add(-30 * time.Minute).Truncate(time.Millisecond)
			ledger, err := contexthints.Open()
			if err != nil {
				t.Fatalf("open ledger: %v", err)
			}
			sdb, err := stats.Open()
			if err != nil {
				t.Fatalf("open stats: %v", err)
			}
			seedOutcomeArm(t, ledger, sdb, "hint", contexthints.OutcomeEmitted, c.hint, base)
			seedOutcomeArm(t, ledger, sdb, "held", contexthints.OutcomeWithheld, c.holdout, base.Add(5*time.Minute))
			ledger.Close()
			sdb.Close()

			report := runUptakeReport(t)
			d := report.Decision
			if d.Verdict != c.verdict || d.Headline != c.headline {
				t.Errorf("verdict = %q %q, want %q %q\n%s", d.Verdict, d.Headline, c.verdict, c.headline, d.Detail)
			}
			if d.Gained != c.gained || d.Followed != c.followed || d.Attributable != c.attributable {
				t.Errorf("gained %d, followed %d of %d; want %d, %d of %d",
					d.Gained, d.Followed, d.Attributable, c.gained, c.followed, c.attributable)
			}
			if out := renderUptake(report); !strings.Contains(out, "Verdict: "+c.headline) {
				t.Errorf("the rendered report lacks the verdict %q:\n%s", c.headline, out)
			}
		})
	}
}

// The measures themselves, pinned through the whole path: ledger arm split,
// stats attribution, and the three folds. The hint arm's sessions each made a call
// before the window opened; none of it may reach a measure.
func TestHooksUptake_OutcomeMeasuresPerArm(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	t.Setenv("HOME", t.TempDir())
	base := time.Now().Add(-30 * time.Minute).Truncate(time.Millisecond)
	ledger, err := contexthints.Open()
	if err != nil {
		t.Fatalf("open ledger: %v", err)
	}
	sdb, err := stats.Open()
	if err != nil {
		t.Fatalf("open stats: %v", err)
	}
	seedOutcomeArm(t, ledger, sdb, "hint", contexthints.OutcomeEmitted, outcomeArm{sessions: 4, follow: 1, reads: 2, secondsToEdit: 30, stale: true}, base)
	seedOutcomeArm(t, ledger, sdb, "held", contexthints.OutcomeWithheld, outcomeArm{sessions: 3, reads: 5, secondsToEdit: 90, failed: 2}, base.Add(5*time.Minute))
	ledger.Close()
	sdb.Close()

	m := runUptakeReport(t).Measures
	wantHint := contexthints.ArmMeasures{
		Sessions: 4, Measured: 4, WithEdit: 4, MedianReadsBeforeEdit: 2, MedianSecondsToEdit: 30,
		EditAttempts: 4, FailedEdits: 0, FailedPerEdit: 0,
	}
	wantHoldout := contexthints.ArmMeasures{
		Sessions: 3, Measured: 3, WithEdit: 3, MedianReadsBeforeEdit: 5, MedianSecondsToEdit: 90,
		EditAttempts: 9, FailedEdits: 6, FailedPerEdit: 6.0 / 9,
	}
	if m.Hint != wantHint {
		t.Errorf("hint arm:\n got %+v\nwant %+v", m.Hint, wantHint)
	}
	if m.Holdout != wantHoldout {
		t.Errorf("holdout arm:\n got %+v\nwant %+v", m.Holdout, wantHoldout)
	}
}

// runUptakeReport runs the real command in JSON mode and decodes its report.
func runUptakeReport(t *testing.T) uptakeReport {
	t.Helper()
	prev := hooksUptakeJSON
	hooksUptakeJSON = true
	t.Cleanup(func() { hooksUptakeJSON = prev })
	outPath := filepath.Join(t.TempDir(), "uptake.json")
	out, err := os.Create(outPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := runHooksUptake(out); err != nil {
		t.Fatalf("runHooksUptake: %v", err)
	}
	out.Close()
	raw, err := os.ReadFile(outPath)
	if err != nil {
		t.Fatal(err)
	}
	var report uptakeReport
	if err := json.Unmarshal(raw, &report); err != nil {
		t.Fatalf("decode report: %v\n%s", err, raw)
	}
	return report
}

// The report lays the arms side by side and ends on the verdict; a measure an arm
// has no sample for prints a dash, and a missing holdout is said, not left to a
// column of zeros.
func TestRenderMeasures(t *testing.T) {
	arm := contexthints.ArmMeasures{
		Sessions: 12, Measured: 11, WithEdit: 9, MedianReadsBeforeEdit: 3.5, MedianSecondsToEdit: 90,
		EditAttempts: 30, FailedEdits: 3, FailedPerEdit: 0.1,
	}
	holdout := contexthints.ArmMeasures{
		Sessions: 10, Measured: 10, WithEdit: 8, MedianReadsBeforeEdit: 6, MedianSecondsToEdit: 200.4,
		EditAttempts: 25, FailedEdits: 5, FailedPerEdit: 0.2,
	}
	d := contexthints.Decide(contexthints.Measures{Hint: arm, Holdout: holdout}, 3, 40)
	out := renderMeasures(contexthints.Measures{Hint: arm, Holdout: holdout, Mixed: 2}, d)
	for _, want := range []string{
		"Outcomes, hint arm against holdout arm",
		"sessions with a composed hint", "measured (had an attributable call)", "with a successful edit",
		"reads before first edit (median)", "3.5", "6",
		"failed edits per attempt", "10.0% (3/30)", "20.0% (5/25)",
		"time to first edit (median)", "1m30s", "3m20s",
		"2 session(s) were in both arms",
		"Verdict: not enough data (n<20 per arm)",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("report lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "No holdout sessions") {
		t.Errorf("a holdout arm with sessions was reported as missing:\n%s", out)
	}
	// The hint column comes first in every row, so a transposed table cannot
	// pass by having each value somewhere (PR #741 review).
	for _, r := range [][3]string{
		{"", "hint", "holdout"},
		{"sessions with a composed hint", "12", "10"},
		{"measured (had an attributable call)", "11", "10"},
		{"with a successful edit", "9", "8"},
		{"reads before first edit (median)", "3.5", "6"},
		{"failed edits per attempt", "10.0% (3/30)", "20.0% (5/25)"},
		{"time to first edit (median)", "1m30s", "3m20s"},
	} {
		row := regexp.MustCompile(`(?m)^\s*` + regexp.QuoteMeta(r[0]) + `\s+` + regexp.QuoteMeta(r[1]) + `\s+` + regexp.QuoteMeta(r[2]) + `\s*$`)
		if !row.MatchString(out) {
			t.Errorf("no row %q with hint %q then holdout %q in:\n%s", r[0], r[1], r[2], out)
		}
	}

	empty := renderMeasures(contexthints.Measures{Hint: arm}, contexthints.Decide(contexthints.Measures{Hint: arm}, 3, 40))
	for _, want := range []string{"No holdout sessions: set [context] holdout_percent", "Verdict: not enough data"} {
		if !strings.Contains(empty, want) {
			t.Errorf("a report with no holdout lacks %q:\n%s", want, empty)
		}
	}
	for _, label := range []string{"reads before first edit", "failed edits per attempt", "time to first edit"} {
		line := lineWith(t, empty, label)
		if !strings.HasSuffix(strings.TrimRight(line, " "), " -") {
			t.Errorf("an arm with no sample should print a dash for %q: %q", label, line)
		}
	}
}

func lineWith(t *testing.T, text, substr string) string {
	t.Helper()
	for _, l := range strings.Split(text, "\n") {
		if strings.Contains(l, substr) {
			return l
		}
	}
	t.Fatalf("no line with %q in:\n%s", substr, text)
	return ""
}

// The outcome table rides under the host lines, and an empty report says no hints
// were recorded rather than printing a table of nothing.
func TestRenderUptake_OutcomesOnlyWithHints(t *testing.T) {
	if strings.Contains(renderUptake(uptakeReport{}), "Outcomes") {
		t.Error("an empty report printed an outcome table")
	}
	with := renderUptake(uptakeReport{
		Hosts: []contexthints.HostUptake{{Host: "claude-code", Invoked: 1, ByOutcome: map[contexthints.Outcome]int{contexthints.OutcomeEmitted: 1}}},
	})
	if !strings.Contains(with, "Outcomes, hint arm against holdout arm") || !strings.Contains(with, "Verdict:") {
		t.Errorf("a report with hints lacks the outcome table and verdict:\n%s", with)
	}
}

func TestMedianTime(t *testing.T) {
	for in, want := range map[float64]string{
		0: "0s", 0.4: "0s", 44.6: "45s", 59.4: "59s", 59.6: "1m00s", 120: "2m00s", 200.4: "3m20s",
		3599: "59m59s", 3600: "1h00m", 3720: "1h02m", 90000: "25h00m",
	} {
		if got := medianTime(in); got != want {
			t.Errorf("medianTime(%v) = %q, want %q", in, got, want)
		}
	}
}
