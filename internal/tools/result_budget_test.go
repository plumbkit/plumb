package tools

import (
	"fmt"
	"strings"
	"testing"
)

// numberedRead builds a read_file-shaped result: a header, then n gutter lines
// of width bytes each.
func numberedRead(n, width int) string {
	var sb strings.Builder
	sb.WriteString("# plumb-read mtime=x sha256=y\n\n")
	for i := 1; i <= n; i++ {
		fmt.Fprintf(&sb, "%5d\t%s\n", i, strings.Repeat("x", width))
	}
	return sb.String()
}

func TestResultBudgetBytes(t *testing.T) {
	if got := ResultBudgetBytes(0); got != 0 {
		t.Errorf("no known limit must mean no budget, got %d", got)
	}
	// 25,000 tokens at 2.5 chars a token, 90% of it: below the 79 KB HTML read
	// that spilled live, which is the case the ratio was chosen for.
	if got := ResultBudgetBytes(25000); got != 56250 || got >= 79*1024 {
		t.Errorf("ResultBudgetBytes(25000) = %d, want 56250", got)
	}
}

func TestFitResultBudget_ReadFileContinuesAtTheNextLine(t *testing.T) {
	text := numberedRead(2000, 60) // ~134 KB
	got, cut := FitResultBudget("read_file", text, "claude-code", 25000)
	if !cut {
		t.Fatal("a result over budget must be cut")
	}
	if len(got) > ResultBudgetBytes(25000) {
		t.Errorf("cut result is %d bytes, over the %d budget", len(got), ResultBudgetBytes(25000))
	}
	body := got[:strings.Index(got, "# plumb-note: response cut")]
	last, ok := lastGutterLine(body)
	if !ok || last < 100 {
		t.Fatalf("kept body must end on a numbered line, got %d %v", last, ok)
	}
	if want := fmt.Sprintf("after line %d", last); !strings.Contains(got, want) {
		t.Errorf("note must name the last kept line (%s): %q", want, got[len(body):])
	}
	if want := fmt.Sprintf("start_line=%d", last+1); !strings.Contains(got, want) {
		t.Errorf("note must name the continuation (%s): %q", want, got[len(body):])
	}
	if !strings.HasPrefix(got, "# plumb-read") || !strings.HasSuffix(body, "\n") {
		t.Errorf("the header must survive and the cut fall on a line boundary")
	}
}

func TestFitResultBudget_LeavesWhatFitsAndWhatMustStayWhole(t *testing.T) {
	small := numberedRead(10, 60)
	if got, cut := FitResultBudget("read_file", small, "claude-code", 25000); cut || got != small {
		t.Error("a result within budget must be returned untouched")
	}
	big := numberedRead(2000, 60)
	if got, cut := FitResultBudget("read_file", big, "unknown", 0); cut || got != big {
		t.Error("no known limit: nothing is cut")
	}
	js := "  [" + strings.Repeat(`{"a":1},`, 20000) + "{}]"
	if got, cut := FitResultBudget("structural_query", js, "claude-code", 25000); cut || got != js {
		t.Error("JSON is left whole: half a document is worse than a spill")
	}
}

func TestFitResultBudget_OtherToolsGetTheNarrowingNote(t *testing.T) {
	text := strings.Repeat("internal/x.go:12: some match text here\n", 4000)
	got, cut := FitResultBudget("search_in_files", text, "claude-code", 25000)
	if !cut || !strings.Contains(got, "The call itself completed; narrow it") {
		t.Fatalf("want the generic note, got cut=%v tail %q", cut, got[max(0, len(got)-300):])
	}
	if strings.Contains(got, "start_line=") {
		t.Error("only read_file is told to continue by start_line")
	}
	// read_multiple_files prints the same gutter, but over several files, so
	// a single start_line would continue the wrong one.
	got, _ = FitResultBudget("read_multiple_files", numberedRead(2000, 60), "claude-code", 25000)
	if strings.Contains(got, "start_line=") || !strings.Contains(got, "narrow it") {
		t.Errorf("a numbered result from another tool gets the generic note: %q", got[max(0, len(got)-300):])
	}
	// read_file whose body carries no gutter (a pattern search) gets the generic note.
	got, _ = FitResultBudget("read_file", text, "claude-code", 25000)
	if !strings.Contains(got, "narrow it") {
		t.Errorf("an unnumbered read_file result falls back to the generic note")
	}
}
