package stats

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"time"
)

var (
	tracePathWrites  = map[string]bool{"edit_file": true, "write_file": true, "transaction_apply": true, "rename_file": true}
	traceBroadWrites = map[string]bool{"run_task": true, "git": true}
	traceWrites      = TraceOptions{PathWriteTools: tracePathWrites, BroadWriteTools: traceBroadWrites}
)

// tc builds a trace call that FINISHED at offset seconds after a fixed start
// (the recorder stamps a row when the tool returns) and ran 300 ms; the
// fixtures below are modelled on a real session's rows (paths and output
// redacted).
func tc(seq int, at float64, tool, input string, ok bool) TraceCall {
	return TraceCall{
		Seq: seq, Tool: tool, InputJSON: input, Success: ok, DurationMs: 300,
		CalledAt: time.Date(2026, 12, 8, 6, 0, 0, 0, time.UTC).Add(time.Duration(at * float64(time.Second))),
	}
}

func findingsOf(fs []TraceFinding, kind TraceFindingKind) []TraceFinding {
	var out []TraceFinding
	for _, f := range fs {
		if f.Kind == kind {
			out = append(out, f)
		}
	}
	return out
}

func TestDetect_RereadOfCoveredLinesWithNoWriteSince(t *testing.T) {
	calls := []TraceCall{
		tc(1, 0, "read_file", `{"file_path":"/w/internal/stats/db.go","start_line":1,"end_line":330}`, true),
		tc(2, 5, "read_file", `{"file_path":"/w/internal/cli/log_level.go","start_line":250,"end_line":400}`, true),
		tc(3, 9, "read_file", `{"file_path":"/w/internal/stats/db.go","start_line":325,"end_line":330}`, true),       // covered by #1
		tc(4, 12, "read_file", `{"file_path":"/w/internal/cli/log_level.go","start_line":210,"end_line":256}`, true), // not covered
		tc(5, 15, "read_file", `{"file_path":"/w/internal/stats/db.go","pattern":"SchemaVersion"}`, true),            // a search
		// A relative path in a nested write clears the absolute read of db.go.
		tc(6, 20, "transaction_apply", `{"operations":[{"file_path":"internal/stats/db.go","edits":[]}]}`, true),
		tc(7, 25, "read_file", `{"file_path":"/w/internal/stats/db.go","start_line":160,"end_line":175}`, true),
		tc(8, 30, "read_file", `{"file_path":"/w/internal/cli/log_level.go","start_line":300,"end_line":320}`, true), // covered by #2
		tc(9, 31, "read_file", `{"file_path":"/w/a.go"}`, true),
		tc(10, 32, "read_file", `{"file_path":"/w/a.go","offset":10,"limit":5}`, true), // covered by the whole-file read
		tc(11, 33, "read_file", `{"file_path":"/w/b.go","start_line":1,"end_line":5}`, false),
		tc(12, 34, "read_file", `{"file_path":"/w/b.go","start_line":1,"end_line":5}`, true), // #11 failed: nothing was read
		tc(13, 35, "read_file", `{"file_path":"/w/a.go","pattern":"func "}`, true),           // a search of a file read whole
	}
	got := findingsOf(DetectTraceFindings(calls, traceWrites), FindingReread)
	want := map[int]int{3: 1, 8: 2, 10: 9} // seq -> related
	if len(got) != len(want) {
		t.Fatalf("rereads = %+v, want seqs %v", got, want)
	}
	for _, f := range got {
		if want[f.Seq] != f.Related {
			t.Errorf("reread #%d related to #%d, want #%d", f.Seq, f.Related, want[f.Seq])
		}
	}
	if !strings.Contains(got[0].Detail, "db.go lines 325-330 was already read at #1") {
		t.Errorf("detail = %q", got[0].Detail)
	}
}

func TestDetect_RetryOnlyWhenNothingChangedAndTheToolItselfFailed(t *testing.T) {
	fail := func(c TraceCall, kind, remedy string) TraceCall {
		c.Success, c.ErrorKind, c.Remediation = false, kind, remedy
		return c
	}
	calls := []TraceCall{
		fail(tc(1, 0, "edit_file", `{}`, false), "invalid_arguments", "fix_arguments"),
		tc(2, 3, "edit_file", `{}`, true), // retry of #1
		fail(tc(3, 5, "run_task", `{}`, false), "task_command_failed", "inspect_output"),
		tc(4, 9, "run_task", `{}`, true), // the command failed, not the tool: not a retry
		fail(tc(5, 12, "search_in_files", `{}`, false), "", ""),
		tc(6, 13, "read_file", `{}`, true),
		fail(tc(7, 14, "search_in_files", `{}`, false), "", ""), // retry of #5 across a read, failed again
		fail(tc(8, 15, "git", `{}`, false), "invalid_arguments", "fix_arguments"),
		tc(9, 16, "write_file", `{}`, true),
		tc(10, 17, "git", `{}`, true), // a write in between: a fix and a rerun
		fail(tc(11, 18, "find_files", `{}`, false), "invalid_arguments", "fix_arguments"),
		tc(12, 19, "a", `{}`, true), tc(13, 20, "b", `{}`, true), tc(14, 21, "c", `{}`, true),
		tc(15, 22, "find_files", `{}`, true), // outside the window of 3
	}
	got := findingsOf(DetectTraceFindings(calls, traceWrites), FindingRetry)
	if len(got) != 2 || got[0].Seq != 2 || got[0].Related != 1 || got[1].Seq != 7 || got[1].Related != 5 {
		t.Fatalf("retries = %+v, want #2 (of #1) and #7 (of #5)", got)
	}
	if !strings.Contains(got[0].Detail, "invalid_arguments failure at #1; succeeded") ||
		!strings.Contains(got[1].Detail, "unclassified failure at #5; failed again") {
		t.Errorf("details = %q / %q", got[0].Detail, got[1].Detail)
	}
}

func TestDetect_LargeOutputAndGaps(t *testing.T) {
	a := tc(1, 0, "read_file", `{}`, true)
	a.OutputBytes = 18127
	b := tc(2, 30, "edit_file", `{}`, true) // started 29.7 s after #1 ended: under a minute
	// #3 started 5 s after #2 ended and ran 80 s: its row is stamped 85 s after
	// #2's, but the agent was idle for only 5 s.
	c := tc(3, 30+5+80, "run_task", `{}`, true)
	c.DurationMs = 80_000
	c.OutputBytes = 8191
	d := tc(4, 30+5+80+90+0.3, "git", `{}`, true) // started 90 s after #3 ended
	got := DetectTraceFindings([]TraceCall{a, b, c, d}, TraceOptions{})
	large, gaps := findingsOf(got, FindingLargeOutput), findingsOf(got, FindingGap)
	if len(large) != 1 || large[0].Seq != 1 || !strings.Contains(large[0].Detail, "17.7 KiB") {
		t.Errorf("large = %+v, want only #1 (17.7 KiB; 8191 B is under the 8 KiB default)", large)
	}
	if len(gaps) != 1 || gaps[0].Seq != 4 || gaps[0].Related != 3 || !strings.Contains(gaps[0].Detail, "1m30s") {
		t.Errorf("gaps = %+v, want only #4 after a 1m30s pause (a call's row is stamped when it ends, so the long #3 is not one)", gaps)
	}
}

// A command, a task or a mutating git call can change any file, and a path
// write may name its file under from/to: each clears what it could have
// changed. A read-only git call clears nothing.
func TestDetect_RereadAcrossBroadAndRenamedWrites(t *testing.T) {
	calls := []TraceCall{
		tc(1, 0, "read_file", `{"file_path":"/w/a.go"}`, true),
		tc(2, 1, "run_task", `{"slot":"lint"}`, true), // a formatter may have rewritten a.go
		tc(3, 2, "read_file", `{"file_path":"/w/a.go"}`, true),
		tc(4, 3, "git", `{"subcommand":"status"}`, true),
		tc(5, 4, "read_file", `{"file_path":"/w/a.go"}`, true), // reread of #3: status changed nothing
		tc(6, 5, "git", `{"subcommand":"checkout","args":["--","."]}`, true),
		tc(7, 6, "read_file", `{"file_path":"/w/a.go"}`, true),
		tc(8, 6.5, "read_file", `{"file_path":"/w/d.go"}`, true),
		tc(9, 7, "rename_file", `{"from":"a.go","to":"b.go"}`, true), // clears a.go, not d.go
		tc(10, 8, "read_file", `{"file_path":"/w/a.go"}`, true),
		tc(11, 8.5, "read_file", `{"file_path":"/w/d.go"}`, true), // reread of #8
		tc(12, 9, "read_file", `{"file_path":"/w/c.go"}`, true),
		tc(13, 10, "write_file", `{"file_path":"/w/x.go","content":"cut sh`, true), // capped input: no path known
		tc(14, 11, "read_file", `{"file_path":"/w/c.go"}`, true),
	}
	got := findingsOf(DetectTraceFindings(calls, traceWrites), FindingReread)
	if len(got) != 2 || got[0].Seq != 5 || got[0].Related != 3 || got[1].Seq != 11 || got[1].Related != 8 {
		t.Fatalf("rereads = %+v, want #5 (of #3) and #11 (of #8)", got)
	}
}

// On a connection several agents share, each agent's reads, failures and
// pauses are its own.
func TestDetect_JudgedPerAgent(t *testing.T) {
	by := func(c TraceCall, agent string) TraceCall { c.LogicalAgent = agent; return c }
	failed := by(tc(3, 2, "edit_file", `{}`, false), "a")
	failed.ErrorKind = "invalid_arguments"
	calls := []TraceCall{
		by(tc(1, 0, "read_file", `{"file_path":"/w/a.go"}`, true), "a"),
		by(tc(2, 1, "read_file", `{"file_path":"/w/a.go"}`, true), "b"), // b's first read
		failed,
		by(tc(4, 3, "edit_file", `{}`, true), "b"), // b's own edit, not a's retry
		by(tc(5, 50, "read_file", `{"file_path":"/w/z.go"}`, true), "b"),
		by(tc(6, 100, "read_file", `{"file_path":"/w/z.go"}`, true), "b"), // b's reread
		by(tc(7, 100.5, "grep", `{}`, true), "a"),                         // a was idle 98 s
	}
	got := DetectTraceFindings(calls, traceWrites)
	// But a write by any agent clears every agent's reads: a subagent's edit or
	// task changes the file its parent read, and the parent's check after it is
	// no re-read.
	for _, w := range []TraceCall{
		by(tc(2, 1, "edit_file", `{"file_path":"/w/a.go"}`, true), "sub-1"),
		by(tc(2, 1, "run_task", `{"slot":"lint"}`, true), "sub-1"),
	} {
		parent := []TraceCall{
			by(tc(1, 0, "read_file", `{"file_path":"/w/a.go"}`, true), ""), w,
			by(tc(3, 2, "read_file", `{"file_path":"/w/a.go"}`, true), ""),
		}
		if r := findingsOf(DetectTraceFindings(parent, traceWrites), FindingReread); len(r) != 0 {
			t.Errorf("after another agent's %s: rereads = %+v, want none", w.Tool, r)
		}
	}
	if r := findingsOf(got, FindingReread); len(r) != 1 || r[0].Seq != 6 || r[0].Related != 5 {
		t.Errorf("rereads = %+v, want only b's #6 (of #5)", r)
	}
	if r := findingsOf(got, FindingRetry); len(r) != 0 {
		t.Errorf("retries = %+v, want none: #4 is another agent's call", r)
	}
	if g := findingsOf(got, FindingGap); len(g) != 1 || g[0].Seq != 7 || g[0].Related != 3 {
		t.Errorf("gaps = %+v, want a's #7 after its #3 (no agent is idle between #5 and #6 for a minute)", g)
	}
}

func TestSummariseTrace(t *testing.T) {
	calls := []TraceCall{
		{Tool: "edit_file", DurationMs: 300, InputBytes: 100, OutputBytes: 400, Success: true},
		{Tool: "run_task", DurationMs: 9000, InputBytes: 20, OutputBytes: 80},
		{Tool: "edit_file", DurationMs: 350, InputBytes: 100, OutputBytes: 400, Success: true},
	}
	s := SummariseTrace(calls, []TraceFinding{{Kind: FindingGap}, {Kind: FindingGap}, {Kind: FindingRetry}})
	if s.Calls != 3 || s.Failed != 1 || s.DurationMs != 9650 || s.ApproxTokens != ApproxTokens(1100) {
		t.Errorf("totals = %+v", s)
	}
	if len(s.ByTool) != 2 || s.ByTool[0].Tool != "run_task" || s.ByTool[1].Calls != 2 || s.ByTool[0].Failed != 1 {
		t.Errorf("by tool = %+v, want run_task first (most time), edit_file with 2 calls", s.ByTool)
	}
	if s.Findings[FindingGap] != 2 || s.Findings[FindingRetry] != 1 {
		t.Errorf("finding counts = %v", s.Findings)
	}
}

// Phases total by tool and phase, most time first.
func TestSummariseTrace_TimeByPhase(t *testing.T) {
	calls := []TraceCall{
		{Tool: "edit_file", Phases: map[string]int64{"diag_wait": 300, "lock_wait": 2}},
		{Tool: "edit_file", Phases: map[string]int64{"diag_wait": 290}},
		{Tool: "git", Phases: map[string]int64{"git": 40}},
		{Tool: "read_file"},
	}
	got := SummariseTrace(calls, nil).ByPhase
	want := []TracePhaseTotal{
		{Tool: "edit_file", Phase: "diag_wait", Calls: 2, TotalMs: 590},
		{Tool: "git", Phase: "git", Calls: 1, TotalMs: 40},
		{Tool: "edit_file", Phase: "lock_wait", Calls: 1, TotalMs: 2},
	}
	if !slices.Equal(got, want) {
		t.Errorf("by phase = %+v, want %+v", got, want)
	}
	if SummariseTrace(nil, nil).ByPhase == nil {
		t.Error("by_phase must be an empty list, not null, for a trace with no phases")
	}
}

func TestTraceCalls_SessionLookupOrderLimitAndAgent(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	db, err := Open()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	base := time.Now().Add(-time.Hour)
	rec := func(session, name, ws, tool, agent string, at time.Duration, out string) {
		t.Helper()
		c := Call{
			SessionID: session, SessionName: name, Workspace: ws, Tool: tool, LogicalAgent: agent,
			CalledAt: base.Add(at), Success: true, OutputText: out, InputJSON: `{}`,
		}
		if tool == "edit_file" {
			c.Phases = map[string]int64{"diag_wait": 290}
		}
		if strings.HasPrefix(session, "nsnsnsns") {
			c.Namespace = "eval"
		}
		if err := db.Record(c); err != nil {
			t.Fatal(err)
		}
	}
	rec("aaaaaaaa-1111", "keen-walrus", "/w", "read_file", "", 1*time.Second, "# plumb-read mtime=x\n# To edit: y\n\n1\tpackage main")
	rec("aaaaaaaa-1111", "keen-walrus", "/w", "edit_file", "agent-b", 2*time.Second, "applied 1 edit")
	rec("aaaaaaaa-1111", "keen-walrus", "/w", "run_task", "", 3*time.Second, "ok")
	rec("bbbbbbbb-2222", "eager-raven", "/w", "git", "", 4*time.Second, "## main")
	rec("cccccccc-3333", "other", "/elsewhere", "git", "", 5*time.Second, "## main")
	rec("nsnsnsns-4444", "", "/w", "git", "", 6*time.Second, "## main") // newest in /w, but namespaced

	if s, err := db.LatestSession("/w"); err != nil || s.ID != "bbbbbbbb-2222" {
		t.Errorf("LatestSession(/w) = %+v, %v; want bbbbbbbb-2222 (a namespaced session is traced only when named)", s, err)
	}
	for _, ref := range []string{"keen-walrus", "aaaaaaaa-1111", "aaaaaaaa"} {
		if s, err := db.ResolveSession(ref); err != nil || s.ID != "aaaaaaaa-1111" || s.Name != "keen-walrus" {
			t.Errorf("ResolveSession(%q) = %+v, %v", ref, s, err)
		}
	}
	if _, err := db.ResolveSession("aaaa"); !errors.Is(err, ErrNoSession) {
		t.Errorf("a 4-character prefix resolved (err %v); it is too short to guess from", err)
	}

	calls, err := db.TraceCalls(TraceSelector{SessionID: "aaaaaaaa-1111", Limit: 2})
	if err != nil {
		t.Fatal(err)
	}
	if len(calls) != 2 || calls[0].Tool != "edit_file" || calls[1].Tool != "run_task" || calls[0].Seq != 1 || calls[1].Seq != 2 {
		t.Fatalf("limit 2 = %+v, want the newest two, oldest first, numbered 1-2", calls)
	}
	all, _ := db.TraceCalls(TraceSelector{SessionID: "aaaaaaaa-1111"})
	if len(all) != 3 || all[0].Summary != "1\tpackage main" {
		t.Errorf("all = %d calls, first summary %q; want 3 and the header lines skipped", len(all), all[0].Summary)
	}
	if n, err := db.CountTraceCalls(TraceSelector{SessionID: "aaaaaaaa-1111", Limit: 2}); err != nil || n != 3 {
		t.Errorf("CountTraceCalls = %d, %v; want 3, the count before the limit", n, err)
	}
	recent, _ := db.TraceCalls(TraceSelector{SessionID: "aaaaaaaa-1111", Since: base.Add(2500 * time.Millisecond)})
	if len(recent) != 1 || recent[0].Tool != "run_task" {
		t.Errorf("since = %+v, want only run_task (the calls before it are older)", recent)
	}
	agent, _ := db.TraceCalls(TraceSelector{SessionID: "aaaaaaaa-1111", Agent: "agent-b"})
	if len(agent) != 1 || agent[0].Tool != "edit_file" || agent[0].Phases["diag_wait"] != 290 {
		t.Errorf("agent filter = %+v, want only agent-b's edit_file, with its phases read back", agent)
	}
}
