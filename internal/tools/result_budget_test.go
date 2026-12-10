package tools

import (
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/plumbkit/plumb/internal/answer"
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
	// The header stays the first line (the savings scorer reads it there) and the
	// notice is the second; the kept body follows, and a one-line tail repeats the
	// way on.
	lines := strings.SplitN(got, "\n", 3)
	if !strings.HasPrefix(lines[0], "# plumb-read") || !strings.HasPrefix(lines[1], truncationMarker) {
		t.Fatalf("want the header, then the notice; got %q / %q", lines[0], lines[1])
	}
	tailAt := strings.LastIndex(got, answer.TailPrefix)
	if tailAt < 0 {
		t.Fatalf("the cut must end with a tail line: %q", got[max(0, len(got)-300):])
	}
	body := got[:tailAt]
	last, ok := lastGutterLine(body)
	if !ok || last < 100 {
		t.Fatalf("kept body must end on a numbered line, got %d %v", last, ok)
	}
	if want := fmt.Sprintf("start_line=%d", last+1); !strings.Contains(lines[1], want) || !strings.Contains(got[tailAt:], want) {
		t.Errorf("notice and tail must both name the continuation (%s): %q / %q", want, lines[1], got[tailAt:])
	}
	if !strings.HasSuffix(body, "\n") {
		t.Errorf("the cut must fall on a line boundary")
	}
	// The notice and tail together fit the room the cut left for them.
	if over := len(lines[1]) + 1 + len(got[tailAt:]); over > resultNoteRoom {
		t.Errorf("notice and tail take %d bytes, over the %d reserved", over, resultNoteRoom)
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
	if !cut || !strings.HasPrefix(got, truncationMarker) || !strings.Contains(got, "the call completed") {
		t.Fatalf("want the generic notice first, got cut=%v head %q", cut, got[:min(len(got), 300)])
	}
	if strings.Contains(got, "start_line=") {
		t.Error("only read_file is told to continue by start_line")
	}
	// read_multiple_files prints the same gutter, but over several files, so
	// a single start_line would continue the wrong one.
	got, _ = FitResultBudget("read_multiple_files", numberedRead(2000, 60), "claude-code", 25000)
	if strings.Contains(got, "start_line=") || !strings.Contains(got, "a narrower call") {
		t.Errorf("a numbered result from another tool gets the generic notice: %q", got[:min(len(got), 300)])
	}
	// read_file whose body carries no gutter line at all gets the generic note.
	got, _ = FitResultBudget("read_file", text, "claude-code", 25000)
	if !strings.Contains(got, "a narrower call") {
		t.Errorf("an unnumbered read_file result falls back to the generic notice")
	}
}

// Review cases: a cut with no newline to fall back on keeps the text valid
// UTF-8; a numbered read whose first line alone is over the limit is left for
// the client's spill (a start_line could only land on that line again); and
// run_command keeps its verdict line.
func TestFitResultBudget_EdgeShapes(t *testing.T) {
	got, cut := FitResultBudget("search_in_files", strings.Repeat("€", 40000), "claude-code", 25000)
	if !cut || !utf8.ValidString(got) {
		t.Errorf("a cut with no newline must stay valid UTF-8 (cut=%v)", cut)
	}
	giant := "# plumb-read mtime=x sha256=y\n\n    1\t" + strings.Repeat("x", 100<<10) + "\n"
	if got, cut := FitResultBudget("read_file", giant, "claude-code", 25000); cut || got != giant {
		t.Error("a single over-limit line must be left whole, not cut to the header")
	}
	late := numberedRead(50, 10) + "   51\t" + strings.Repeat("x", 100<<10) + "\n"
	if got, _ := FitResultBudget("read_file", late, "claude-code", 25000); !strings.Contains(got, "start_line=51") {
		t.Errorf("lines before the giant one are still kept and continued: %q", got[max(0, len(got)-300):])
	}
	run := strings.Repeat("build output line\n", 5000) + "→ exit 2 (go test failed)\n"
	got, _ = FitResultBudget("run_command", run, "claude-code", 25000)
	// The kept tail may overrun the 0.9 share of the client's limit by up to
	// its own length; the share's 10% headroom (6,250 bytes here) absorbs it.
	if !strings.HasSuffix(got, "→ exit 2 (go test failed)\n") || len(got) > ResultBudgetBytes(25000)+256+64 {
		t.Errorf("run_command's verdict must survive the cut: %q", got[max(0, len(got)-300):])
	}
	if got, _ := FitResultBudget("search_in_files", run, "claude-code", 25000); strings.HasSuffix(got, "failed)\n") {
		t.Error("only run_command gets its last line kept")
	}
}

// trimPartialRune at every alignment of 2-, 3- and 4-byte runes: a cut mid-rune
// loses exactly the partial bytes, and whole text is never altered.
func TestTrimPartialRune_EveryAlignment(t *testing.T) {
	for _, r := range []string{"é", "€", "𝄞"} {
		s := strings.Repeat(r, 4)
		for cut := 0; cut <= len(s); cut++ {
			got := trimPartialRune(s[:cut])
			want := s[:cut/len(r)*len(r)]
			if got != want {
				t.Errorf("%q cut at %d: got %q, want %q", r, cut, got, want)
			}
		}
	}
	if got := trimPartialRune("ok\xff"); got != "ok\xff" {
		t.Errorf("an invalid byte that starts no rune is not a partial rune: %q", got)
	}
}

// A run_command whose last line is not a short verdict (a long log line) does
// not have it repeated: the tail is kept only up to 256 bytes, so the cut stays
// within the budget whatever the output ends with.
func TestFitResultBudget_RunCommandTailIsCapped(t *testing.T) {
	long := strings.Repeat("y", 300)
	run := strings.Repeat("build output line\n", 5000) + long + "\n"
	got, _ := FitResultBudget("run_command", run, "claude-code", 25000)
	if strings.HasSuffix(got, long+"\n") {
		t.Error("a last line over 256 bytes must not be repeated after the note")
	}
	verdict := "→ exit 2 (" + strings.Repeat("v", 243) + ")" // exactly 256 bytes: the arrow is 3
	got, _ = FitResultBudget("run_command", strings.Repeat("build output line\n", 5000)+verdict+"\n", "claude-code", 25000)
	if !strings.HasSuffix(got, verdict+"\n") {
		t.Errorf("a %d-byte verdict must be kept", len(verdict))
	}
}

// A limit too small to hold a cut and its note leaves the result to the client
// rather than slicing at a negative offset.
func TestFitResultBudget_TinyLimitDoesNotPanic(t *testing.T) {
	text := strings.Repeat("x\n", 5000)
	if got, cut := FitResultBudget("search_in_files", text, "tiny", 100); cut || got != text {
		t.Error("a limit below the note's own room must not cut")
	}
}
