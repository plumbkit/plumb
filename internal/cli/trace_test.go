package cli

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/plumbkit/plumb/internal/stats"
	"github.com/plumbkit/plumb/internal/toolerror"
)

// seedTraceDB records one session: a read, a re-read of the same lines, an
// argument failure and its retry, then a large answer after a long pause.
func seedTraceDB(t *testing.T) *stats.DB {
	t.Helper()
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	w, err := stats.Open()
	if err != nil {
		t.Fatal(err)
	}
	base := time.Now().Add(-time.Hour)
	add := func(at time.Duration, tool, input string, ok bool, out int, kind string) {
		t.Helper()
		c := stats.Call{
			SessionID: "33d6163c55a0-7ca28118", SessionName: "keen-walrus", Workspace: "/w", Tool: tool,
			CalledAt: base.Add(at), DurationMs: 300, InputJSON: input, InputBytes: len(input), OutputBytes: out,
			Success: ok, OutputText: "first line\nsecond",
		}
		if !ok {
			c.ErrorMsg, c.ErrorKind, c.RemediationClass = "edit_file: old_string not found", toolerror.Kind(kind), toolerror.ClassFixArguments
		} else if tool == "edit_file" {
			c.Phases = map[string]int64{"diag_wait": 290, "lock_wait": 1}
		}
		if err := w.Record(c); err != nil {
			t.Fatal(err)
		}
	}
	add(0, "read_file", `{"file_path":"/w/a.go","start_line":1,"end_line":50}`, true, 2000, "")
	add(10*time.Second, "read_file", `{"file_path":"/w/a.go","start_line":5,"end_line":9}`, true, 300, "")
	add(20*time.Second, "edit_file", `{"file_path":"/w/a.go"}`, false, 0, "invalid_arguments")
	add(25*time.Second, "edit_file", `{"file_path":"/w/a.go"}`, true, 400, "")
	add(5*time.Minute, "run_task", `{"slot":"test"}`, true, 20000, "")
	w.Close()
	db, err := stats.OpenReadOnly()
	if err != nil || db == nil {
		t.Fatalf("OpenReadOnly: %v", err)
	}
	t.Cleanup(db.Close)
	return db
}

func TestTrace_ReportFindsEachPattern(t *testing.T) {
	db := seedTraceDB(t)
	rep, err := buildTraceReport(db, traceQuery{workspace: "/w"}) // no --session: the latest in /w
	if err != nil {
		t.Fatal(err)
	}
	if rep.Session.Name != "keen-walrus" || len(rep.Calls) != 5 {
		t.Fatalf("session %+v with %d calls, want keen-walrus with 5", rep.Session, len(rep.Calls))
	}
	want := map[stats.TraceFindingKind]int{
		stats.FindingReread: 1, stats.FindingRetry: 1,
		stats.FindingLargeOutput: 1, stats.FindingGap: 1,
	}
	for k, n := range want {
		if rep.Summary.Findings[k] != n {
			t.Errorf("%s findings = %d, want %d (all: %+v)", k, rep.Summary.Findings[k], n, rep.Findings)
		}
	}

	var text bytes.Buffer
	writeTraceText(&text, rep)
	for _, s := range []string{
		"Trace of session keen-walrus (33d6163c): 5 calls",
		"FAIL invalid_arguments",
		"ok [reread]",
		"a.go lines 5-9 was already read at #1, with nothing written since",
		"Findings: gap 1 · large_output 1 · reread 1 · retry 1",
		"Time by phase (phases may overlap",
		"diag_wait",
		"run_task",
	} {
		if !strings.Contains(text.String(), s) {
			t.Errorf("text output lacks %q:\n%s", s, text.String())
		}
	}
}

// --limit keeps the newest calls, and the header says how many it left out.
func TestTrace_LimitSaysWhatItLeftOut(t *testing.T) {
	db := seedTraceDB(t)
	rep, err := buildTraceReport(db, traceQuery{session: "keen-walrus", limit: 2})
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Calls) != 2 || rep.TotalCalls != 5 {
		t.Fatalf("%d of %d calls, want 2 of 5", len(rep.Calls), rep.TotalCalls)
	}
	var text bytes.Buffer
	writeTraceText(&text, rep)
	if !strings.Contains(text.String(), "the newest 2 of 5 calls (--limit 0 for all") {
		t.Errorf("header does not disclose the cut:\n%s", text.String())
	}
}

// The write sets come from the gate's state-changing list: a tool that writes
// only the paths it names, one that can write anywhere, and one that writes no
// workspace file each land in their own place.
func TestTrace_WriteToolsSplitTheStateChangingList(t *testing.T) {
	path, broad := traceWriteTools()
	for _, c := range []struct {
		tool        string
		path, broad bool
	}{
		{"edit_file", true, false},
		{"rename_file", true, false},
		{"run_task", false, true},
		{"git", false, true},
		{"find_replace", false, true},
		{"move_symbol", false, true},
		{"check_messages", false, false},
		{"read_file", false, false},
	} {
		if path[c.tool] != c.path || broad[c.tool] != c.broad {
			t.Errorf("%s: path %v broad %v, want %v %v", c.tool, path[c.tool], broad[c.tool], c.path, c.broad)
		}
	}
}

func TestTrace_JSONCarriesCallsFindingsAndNoArguments(t *testing.T) {
	db := seedTraceDB(t)
	rep, err := buildTraceReport(db, traceQuery{session: "keen-walrus"})
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := writeTraceJSON(&out, rep); err != nil {
		t.Fatal(err)
	}
	var back struct {
		Session  stats.TraceSession   `json:"session"`
		Calls    []map[string]any     `json:"calls"`
		Findings []stats.TraceFinding `json:"findings"`
		Summary  stats.TraceSummary   `json:"summary"`
	}
	if err := json.Unmarshal(out.Bytes(), &back); err != nil {
		t.Fatalf("not JSON: %v\n%s", err, out.String())
	}
	if back.Session.ID != "33d6163c55a0-7ca28118" || len(back.Calls) != 5 || len(back.Findings) != 4 || back.Summary.Calls != 5 {
		t.Errorf("round trip = %+v", back)
	}
	if strings.Contains(out.String(), "file_path") {
		t.Error("the JSON carries call arguments; they can hold file content and stay out of the trace")
	}
	// The documented keys are a contract for scripts: pin them by name, not
	// through the Go types that would follow a renamed tag.
	var raw struct {
		Calls   []map[string]json.RawMessage `json:"calls"`
		Summary map[string]json.RawMessage   `json:"summary"`
	}
	if err := json.Unmarshal(out.Bytes(), &raw); err != nil {
		t.Fatal(err)
	}
	if _, ok := raw.Summary["by_phase"]; !ok {
		t.Error(`summary lacks "by_phase"`)
	}
	timed := false
	for _, c := range raw.Calls {
		if _, ok := c["phases"]; ok {
			timed = true
		}
	}
	if !timed {
		t.Error(`no call carries "phases", though the seeded edit_file was timed`)
	}
}

func TestTrace_UnknownSessionSaysHowToNameOne(t *testing.T) {
	db := seedTraceDB(t)
	_, err := buildTraceReport(db, traceQuery{session: "nobody"})
	if err == nil || !strings.Contains(err.Error(), `no recorded session matches "nobody"`) {
		t.Errorf("err = %v", err)
	}
	_, err = buildTraceReport(db, traceQuery{workspace: "/empty"})
	if err == nil || !strings.Contains(err.Error(), "pass --session") {
		t.Errorf("err = %v", err)
	}
}

// A summary is the first line of a tool's answer, which can be file content: an
// escape sequence in it is shown, never sent to the terminal, and a tab in it
// cannot shift the table's columns.
func TestTrace_TextNeutralisesControlCharacters(t *testing.T) {
	// Every recorded string carries an escape, so dropping any one sanitiser
	// fails the test: the session name and the --agent value, each call's
	// agent, tool, failure kind and summary, each finding's tool and detail,
	// and the by-tool names.
	rep := traceReport{
		Session: stats.TraceSession{ID: "33d6163c55a0-7ca28118", Name: "keen\x1b]52;c;cGF3bg==\x07walrus"},
		Agent:   "ag\x1b[1mx",
		Calls: []stats.TraceCall{{
			Seq: 1, Tool: "read_file\x1b[0m", LogicalAgent: "a\x1b[2m", Success: true,
			Summary: "\x1b[2J\x1b]8;;http://evil\x1b\\click\tcol",
		}, {
			Seq: 2, Tool: "git", LogicalAgent: "b", ErrorKind: "kind\x1b[3m",
		}},
		Findings: []stats.TraceFinding{{Kind: stats.FindingReread, Seq: 1, Tool: "read\x1b[4m", Detail: "x\x1b[31my"}},
		Summary:  stats.TraceSummary{ByTool: []stats.TraceToolTotal{{Tool: "by\x1b[5mtool", Calls: 1}}},
	}
	var out bytes.Buffer
	writeTraceText(&out, rep)
	if strings.ContainsRune(out.String(), 0x1b) || strings.ContainsRune(out.String(), 0x07) {
		t.Fatalf("raw control characters reached the output: %q", out.String())
	}
	if !strings.Contains(out.String(), "^[[2J") || !strings.Contains(out.String(), "click col") {
		t.Errorf("escapes not shown in caret form, or the tab not flattened: %q", out.String())
	}
}
