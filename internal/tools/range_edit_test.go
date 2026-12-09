package tools

import (
	"strings"
	"testing"
)

func TestLineOffsets_Empty(t *testing.T) {
	if lineOffsets("") != nil {
		t.Fatal("expected nil for empty string")
	}
}

func TestLineOffsets_SingleLine(t *testing.T) {
	got := lineOffsets("hello\n")
	if len(got) != 1 || got[0] != 0 {
		t.Fatalf("want [0], got %v", got)
	}
}

func TestLineOffsets_MultiLine(t *testing.T) {
	// "a\nb\nc\n" → 3 lines starting at bytes 0, 2, 4
	got := lineOffsets("a\nb\nc\n")
	want := []int{0, 2, 4}
	if len(got) != len(want) {
		t.Fatalf("want %v, got %v", want, got)
	}
	for i, w := range want {
		if got[i] != w {
			t.Fatalf("[%d] want %d, got %d", i, w, got[i])
		}
	}
}

func TestLineOffsets_NoTrailingNewline(t *testing.T) {
	got := lineOffsets("a\nb")
	want := []int{0, 2}
	if len(got) != 2 || got[0] != 0 || got[1] != 2 {
		t.Fatalf("want %v, got %v", want, got)
	}
}

func TestApplyRangeEdit_DeleteMiddle(t *testing.T) {
	content := "line1\nline2\nline3\nline4\n"
	result, err := applyRangeEdit(content, 2, 3, "")
	if err != nil {
		t.Fatal(err)
	}
	want := "line1\nline4\n"
	if result != want {
		t.Fatalf("want %q, got %q", want, result)
	}
}

func TestApplyRangeEdit_ReplaceLines(t *testing.T) {
	content := "line1\nline2\nline3\n"
	result, err := applyRangeEdit(content, 2, 2, "replaced\n")
	if err != nil {
		t.Fatal(err)
	}
	want := "line1\nreplaced\nline3\n"
	if result != want {
		t.Fatalf("want %q, got %q", want, result)
	}
}

func TestApplyRangeEdit_AppendEOF_WithTrailingNewline(t *testing.T) {
	content := "line1\nline2\n"
	result, err := applyRangeEdit(content, -1, 0, "line3\n")
	if err != nil {
		t.Fatal(err)
	}
	want := "line1\nline2\nline3\n"
	if result != want {
		t.Fatalf("want %q, got %q", want, result)
	}
}

func TestApplyRangeEdit_AppendEOF_NoTrailingNewline(t *testing.T) {
	content := "line1\nline2"
	result, err := applyRangeEdit(content, -1, 0, "line3\n")
	if err != nil {
		t.Fatal(err)
	}
	want := "line1\nline2\nline3\n"
	if result != want {
		t.Fatalf("want %q, got %q", want, result)
	}
}

func TestApplyRangeEdit_DeleteToEOF(t *testing.T) {
	content := "line1\nline2\nline3\nline4\n"
	result, err := applyRangeEdit(content, 3, -1, "")
	if err != nil {
		t.Fatal(err)
	}
	want := "line1\nline2\n"
	if result != want {
		t.Fatalf("want %q, got %q", want, result)
	}
}

func TestApplyRangeEdit_SingleLine(t *testing.T) {
	// end_line == 0 defaults to start_line
	content := "a\nb\nc\n"
	result, err := applyRangeEdit(content, 2, 0, "B\n")
	if err != nil {
		t.Fatal(err)
	}
	want := "a\nB\nc\n"
	if result != want {
		t.Fatalf("want %q, got %q", want, result)
	}
}

func TestApplyRangeEdit_OutOfRange(t *testing.T) {
	content := "line1\nline2\n"
	if _, err := applyRangeEdit(content, 5, 0, "x"); err == nil || !strings.Contains(err.Error(), "out of range") {
		t.Fatalf("expected out-of-range error, got: %v", err)
	}
}

// TestApplyRangeEdit_EndBeforeStart: end_line one below start_line is the
// insert form (TestApplyRangeEdit_InsertBeforeLine); further below is refused.
func TestApplyRangeEdit_EndBeforeStart(t *testing.T) {
	content := "line1\nline2\nline3\n"
	if _, err := applyRangeEdit(content, 3, 1, "x"); err == nil {
		t.Fatal("expected error when end_line < start_line-1")
	}
}

func TestApplyRangeEdit_EndCapToFileLength(t *testing.T) {
	// end_line beyond total lines is silently capped to the last line
	content := "line1\nline2\n"
	result, err := applyRangeEdit(content, 2, 9999, "new\n")
	if err != nil {
		t.Fatal(err)
	}
	want := "line1\nnew\n"
	if result != want {
		t.Fatalf("want %q, got %q", want, result)
	}
}

func TestApplyRangeEdit_DeleteFirstLine(t *testing.T) {
	content := "line1\nline2\nline3\n"
	result, err := applyRangeEdit(content, 1, 1, "")
	if err != nil {
		t.Fatal(err)
	}
	want := "line2\nline3\n"
	if result != want {
		t.Fatalf("want %q, got %q", want, result)
	}
}

func TestApplyRangeEdit_EmptyFile(t *testing.T) {
	result, err := applyRangeEdit("", 1, 0, "hello\n")
	if err != nil {
		t.Fatal(err)
	}
	if result != "hello\n" {
		t.Fatalf("want %q, got %q", "hello\n", result)
	}
}

// TestApplyRangeEdit_InsertBeforeLine: end_line == start_line-1 is an empty
// range, so new_string goes in before start_line and nothing is replaced. The
// inserted text takes the line ending of the line above it, CRLF included.
func TestApplyRangeEdit_InsertBeforeLine(t *testing.T) {
	cases := []struct {
		name, content string
		start, end    int
		newStr, want  string
	}{
		{"middle", "a\nb\nc\n", 2, 1, "X\n", "a\nX\nb\nc\n"},
		{"unterminated new text", "a\nb\nc\n", 3, 2, "X", "a\nb\nX\nc\n"},
		{"several lines", "a\nb\n", 2, 1, "X\nY\n", "a\nX\nY\nb\n"},
		{"before an unterminated last line", "a\nb", 2, 1, "X", "a\nX\nb"},
		{"crlf", "a\r\nb\r\n", 2, 1, "X", "a\r\nX\r\nb\r\n"},
	}
	for _, tc := range cases {
		got, err := applyRangeEdit(tc.content, tc.start, tc.end, tc.newStr)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if got != tc.want {
			t.Errorf("%s: got %q, want %q", tc.name, got, tc.want)
		}
	}
	// Still an error: an inverted range wider than one line, and end_line 0
	// keeps meaning "start_line alone", so line 1 cannot take an insert this way.
	if _, err := applyRangeEdit("a\nb\nc\n", 3, 1, "X"); err == nil || !strings.Contains(err.Error(), "or start_line-1, 2, to insert before it") {
		t.Errorf("end_line two below start_line must be refused, naming the insert form: %v", err)
	}
	// An insert of nothing is a mistake, not an applied edit.
	if _, err := applyRangeEdit("a\nb\n", 2, 1, ""); err == nil || !strings.Contains(err.Error(), "nothing to insert") {
		t.Errorf("an empty insert must be refused: %v", err)
	}
	if got, _ := applyRangeEdit("a\nb\n", 1, 0, "X\n"); got != "X\nb\n" {
		t.Errorf("end_line 0 must still replace start_line alone, got %q", got)
	}
}
