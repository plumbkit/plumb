package tools

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"testing"

	"github.com/plumbkit/plumb/internal/answer"
	"github.com/plumbkit/plumb/internal/toolerror"
)

// One aggregate notice answers "is anything missing from this whole response"
// for a batch read, so a reader does not scan every file's header for the marker.
func TestReadMultipleFiles_TwoCutFilesGetOneAggregateBanner(t *testing.T) {
	dir := t.TempDir()
	cut1, cut2 := writeSiteFile(t, dir, "a.txt", cutRead()), writeSiteFile(t, dir, "b.txt", cutRead())
	whole := writeSiteFile(t, dir, "c.txt", "small\n")
	out := runTool(t, NewReadMultipleFiles(nil), map[string]any{"paths": []string{cut1, whole, cut2}})

	first := strings.SplitN(out, "\n", 2)[0]
	if !strings.HasPrefix(first, "⚠ TRUNCATED — 1 of 3 files shown") {
		t.Fatalf("the response leads with one notice counting the whole files, got:\n%s", first)
	}
	for _, p := range []string{cut1, cut2} {
		if !strings.Contains(strings.SplitN(out, "\n\n", 2)[0], filepathBase(p)) {
			t.Errorf("the notice must name the cut file %s:\n%s", p, first)
		}
	}
	if strings.Contains(strings.SplitN(out, "\n\n", 2)[0], "c.txt") {
		t.Errorf("the notice must not name the file that was read whole:\n%s", first)
	}
	if got := strings.Count(out, "⚠ TRUNCATED — 1 of 3 files shown"); got != 1 {
		t.Errorf("the batch notice appears %d times, want once", got)
	}

	// Control: nothing cut, so no notice, and no file's own either.
	whole2 := writeSiteFile(t, dir, "d.txt", "also small\n")
	if clean := runTool(t, NewReadMultipleFiles(nil), map[string]any{"paths": []string{whole, whole2}}); strings.Contains(clean, truncationMarker) {
		t.Errorf("nothing was cut, yet:\n%s", clean[:min(len(clean), 300)])
	}
}

func filepathBase(p string) string { return p[strings.LastIndex(p, "/")+1:] }

// File content that quotes the marker is not a cut: the scan stops at the header.
func TestFileCutInHeader(t *testing.T) {
	cut := "# plumb-read: x\n⚠ TRUNCATED — 3 of 9 lines shown. More: start_line=4. Narrow: end_line.\n\n   1\tbody"
	quoting := "# plumb-read: x\n\n   1\t⚠ TRUNCATED — 3 of 9 lines shown (a quotation)"
	if !fileCutInHeader(cut) {
		t.Errorf("a banner in the header block is a cut:\n%s", cut)
	}
	if fileCutInHeader(quoting) {
		t.Errorf("a marker in the file's own content is not:\n%s", quoting)
	}
	if fileCutInHeader("") {
		t.Error("an empty rendering is not a cut")
	}
}

func TestBatchCut_NamesAtMostFiveAndCountsTheRest(t *testing.T) {
	cut := make([]string, 0, 8)
	for i := range 8 {
		cut = append(cut, fmt.Sprintf("f%d.txt", i))
	}
	c := batchCut(10, cut)
	if c.Shown != 2 || c.Total != 10 || !strings.Contains(c.Cause, "and 3 more") || strings.Contains(c.Cause, "f7.txt") {
		t.Errorf("want 2 of 10 shown naming five and counting three more, got %+v", c)
	}
	if !batchCut(4, nil).IsZero() {
		t.Error("a batch with no cut file is the zero Cut")
	}
}

// The cap falls inside a line, so the rest starts at the next line; when it falls
// inside the only line there is none to start from, and the notice says a pattern.
func TestReadCut_StartsTheRestAtTheNextLine(t *testing.T) {
	content := cutRead()
	c := readCut(content, 1)
	if c.Unit != "lines" || c.Shown >= c.Total || c.ShownBytes > maxReadFileBytes {
		t.Fatalf("want a cut of lines within the byte cap, got %+v", c)
	}
	if want := fmt.Sprintf("start_line=%d", c.Shown+1); c.Regrow != want {
		t.Errorf("Regrow = %q, want %q", c.Regrow, want)
	}
	if content[c.ShownBytes] != '\n' {
		t.Errorf("the kept prefix must end at a line boundary, next byte is %q", content[c.ShownBytes])
	}
	// The window can start past the first line: the way on is numbered from the file.
	if got := readCut(content, 100).Regrow; got != fmt.Sprintf("start_line=%d", 100+c.Shown) {
		t.Errorf("a window starting at line 100 resumes at line %d, got %q", 100+c.Shown, got)
	}

	single := strings.Repeat("x", maxReadFileBytes+500)
	if got := readCut(single, 1); !strings.Contains(got.Regrow, "pattern") || got.Shown != 1 {
		t.Errorf("one line over the cap has no next line to start from, got %+v", got)
	}
}

func TestSearchWithinFileCut_ResumesAfterTheLastLineShown(t *testing.T) {
	ms := []matchLine{{lineNo: 4}, {lineNo: 19}}
	c := searchWithinFileCut(ms, 2)
	if !c.TotalIsFloor || c.Shown != 2 || c.Regrow != "start_line=20, repeating the pattern" {
		t.Errorf("got %+v", c)
	}
	if got := searchWithinFileCut(nil, 0).Regrow; !strings.HasPrefix(got, "start_line=1") {
		t.Errorf("nothing shown resumes from the top, got %q", got)
	}
}

func TestRankedListCut(t *testing.T) {
	if c := rankedListCut("hits", 5, 5, "limit=N"); !c.IsZero() {
		t.Errorf("exactly the limit is not a cut: %+v", c)
	}
	if c := rankedListCut("hits", 3, 5, "limit=N"); !c.IsZero() {
		t.Errorf("under the limit is not a cut: %+v", c)
	}
	c := rankedListCut("hits", 6, 5, "limit=N", "query")
	if c.Shown != 5 || c.Total != 6 || !c.TotalIsFloor || len(c.Narrow) != 1 {
		t.Errorf("one past the limit is a cut with a floor total: %+v", c)
	}
	if got := answer.Lead(c); !strings.Contains(got, "5 of 6+ hits shown") {
		t.Errorf("the notice states the floor with a plus: %s", got)
	}
}

func TestRouteCuts(t *testing.T) {
	cases := []struct {
		name  string
		in    routeCuts
		limit int
		cut   bool
		floor bool
		shown int
	}{
		{"everything fits", routeCuts{bindings: 3, commands: 2, commandsShown: 2, candidates: 1}, 5, false, false, 0},
		{"exactly the limit", routeCuts{bindings: 5, commands: 0, commandsShown: 0, candidates: 5}, 5, false, false, 0},
		{"bindings over", routeCuts{bindings: 9}, 5, true, false, 5},
		{"commands the list could not hold", routeCuts{commands: 8, commandsShown: 6}, 5, true, false, 6},
		{"candidates one past: the total is a floor", routeCuts{candidates: 6}, 5, true, true, 5},
	}
	for _, c := range cases {
		got := c.in.cut(c.limit)
		if got.IsZero() == c.cut {
			t.Errorf("%s: cut = %v, want %v (%+v)", c.name, !got.IsZero(), c.cut, got)
			continue
		}
		if c.cut && (got.TotalIsFloor != c.floor || got.Shown != c.shown) {
			t.Errorf("%s: got %+v, want floor=%v shown=%d", c.name, got, c.floor, c.shown)
		}
	}
}

// capReachabilityBytes states the cut in a notice that is itself inside the cap.
func TestCapReachabilityBytes(t *testing.T) {
	big := cutLines("package/number/path", 2000)
	got := capReachabilityBytes(big)
	if len(got) > reachabilityMaxBytes {
		t.Errorf("%d bytes is over the %d-byte cap, notice included", len(got), reachabilityMaxBytes)
	}
	first := strings.SplitN(got, "\n", 2)[0]
	m := leadNotice.FindStringSubmatch(first)
	if m == nil {
		t.Fatalf("the cut result must lead with the notice, got:\n%s", first)
	}
	if shown := strings.Count(strings.SplitN(got, "\n\n", 2)[1], "\n") + 1; strconv.Itoa(shown) != m[1] {
		t.Errorf("the notice says %s lines shown, the body has %d", m[1], shown)
	}
	if m[2] != "2000" {
		t.Errorf("the notice must state the whole answer's %d lines, got %s", 2000, m[2])
	}
	// Control: an answer under the cap is returned as it was, with no notice.
	small := cutLines("package/number/path", 5)
	if got := capReachabilityBytes(small); got != strings.TrimRight(small, "\n") {
		t.Errorf("an answer under the cap is returned untouched, got %q", got)
	}
}

// A cap that keeps the head, the tail and the failure lines still counts what it
// dropped, so the notice says how many lines of the whole are shown.
func TestOutputCut(t *testing.T) {
	out := cutLines("output line", 1000)
	capped, lost := capTaskOutputCounted(out)
	if lost == 0 || lost >= 1000 {
		t.Fatalf("a 1,000-line output is cut by the %d-line cap; lost = %d", maxTaskLines, lost)
	}
	c := outputCut(out, "", capped, "", lost)
	if c.Unit != "lines" || c.Total != 1000 || c.Shown != 1000-lost || c.Shown >= c.Total {
		t.Errorf("want %d of 1000 lines shown, got %+v", 1000-lost, c)
	}
	// Controls: nothing lost and nothing shorter is not a cut, however it is asked.
	small, none := capTaskOutputCounted("a\nb\n")
	if none != 0 || !outputCut("a\nb\n", "", small, "", none).IsZero() {
		t.Errorf("two lines are not cut (lost %d)", none)
	}
}

func TestTaskCut_SumsTheStepsThatWereCut(t *testing.T) {
	cuts := []answer.Cut{
		{},
		{Unit: "lines", Shown: 100, Total: 400, ShownBytes: 10, TotalBytes: 40, Cause: "c"},
		{Unit: "lines", Shown: 50, Total: 150, ShownBytes: 5, TotalBytes: 15, Cause: "c"},
	}
	got := taskCut(cuts)
	if got.Shown != 150 || got.Total != 550 || got.ShownBytes != 15 || got.TotalBytes != 55 {
		t.Errorf("the notice counts every step: %+v", got)
	}
	if !strings.Contains(got.Regrow, "run=") {
		t.Errorf("the way on narrows the run: %+v", got)
	}
	if !taskCut([]answer.Cut{{}, {}}).IsZero() || !taskCut(nil).IsZero() {
		t.Error("steps that were not cut give no notice")
	}
}

// run_task leads with the notice whether the task passed or failed, and counts
// the cut across its steps. The verdict a runner prints last survives the cut.
func TestRunTask_CutOutputLeadsWithTheNoticeOnSuccessAndFailure(t *testing.T) {
	steps := func(last []string) *Tasks {
		return NewTasks(WriteDeps{}, func(context.Context, TaskRequest) (TaskCommand, error) {
			return TaskCommand{Slot: "test", Provenance: "global", Steps: [][]string{{"seq", "1", "1000"}, last}}, nil
		})
	}

	out, err := runTask(t, steps([]string{"true"}), `{"slot":"test"}`)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if noticeWithin(out, 3) == "" || !strings.Contains(out, "run=<test name filter>") {
		t.Errorf("a passing task whose output was cut must lead with the notice and name the run filter:\n%s", headLines(out, 6))
	}

	failOut, err := runTask(t, steps([]string{"false"}), `{"slot":"test"}`)
	if err == nil {
		t.Fatal("expected the failing step to fail the task")
	}
	report := failOut
	if te, ok := toolerror.Classify(err); ok && te.Output != "" {
		report = te.Output
	}
	if noticeWithin(report, 3) == "" {
		t.Errorf("a failing task whose output was cut must lead with the notice too:\n%s", headLines(report, 6))
	}

	// Control: output under the cap carries no notice, passing or failing.
	small := NewTasks(WriteDeps{}, func(context.Context, TaskRequest) (TaskCommand, error) {
		return TaskCommand{Slot: "test", Provenance: "global", Steps: [][]string{{"seq", "1", "10"}}}, nil
	})
	if got, err := runTask(t, small, `{"slot":"test"}`); err != nil || strings.Contains(got, truncationMarker) {
		t.Errorf("ten lines are not a cut (err %v):\n%s", err, got)
	}
}

// noticeWithin returns the shared notice if it is among the first n lines of s.
func noticeWithin(s string, n int) string {
	for _, l := range strings.Split(headLines(s, n), "\n") {
		if leadNotice.MatchString(l) {
			return l
		}
	}
	return ""
}
