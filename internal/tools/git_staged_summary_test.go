package tools

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// stageFiles writes n files under dir/gen, spread over directories so no one
// directory dominates, and returns their relative paths in git's own order.
func stageFiles(t *testing.T, dir string, n int) {
	t.Helper()
	for i := range n {
		sub := filepath.Join(dir, "gen", fmt.Sprintf("pkg%03d", i/50))
		if err := os.MkdirAll(sub, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(sub, fmt.Sprintf("file%04d.txt", i)), []byte("x\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// The failure this pins: git add of a generated tree answered with every staged
// path, 316,348 bytes for 3,540 of them, once, in one tool result.
func TestGit_AddOfAGeneratedTreeAnswersWithinBudget(t *testing.T) {
	requireGit(t)
	dir := initTestRepo(t)
	stageFiles(t, dir, 3540)
	tool := NewGit(WriteDeps{}, func() GitPolicy { return GitPolicy{AllowWrites: true} })

	out, err := callGit(t, tool, map[string]any{"subcommand": "add", "files": []string{"gen"}, "repo": dir})
	if err != nil {
		t.Fatalf("git add: %v", err)
	}
	if len(out) > maxStagedSummaryBytes {
		t.Errorf("the summary of 3,540 staged paths is %d bytes, over the %d-byte cap", len(out), maxStagedSummaryBytes)
	}
	first := strings.SplitN(out, "\n", 2)[0]
	if !strings.HasPrefix(first, "⚠ TRUNCATED — 40 of 3540 files shown") {
		t.Errorf("the summary must lead with the count of paths shown; first line:\n%s", first)
	}
	if !strings.Contains(out, "staged 3540 file(s): 3540 A") {
		t.Errorf("the summary must still say how many paths were staged, by status:\n%s", out[:min(len(out), 600)])
	}
	if got := strings.Count(out, "gen/pkg"); got != maxStagedPaths {
		t.Errorf("the summary lists %d paths, want %d:\n%s", got, maxStagedPaths, out[:min(len(out), 900)])
	}

	// The way on the notice names must work as named: the 41st path is the first
	// one the rerun lists.
	rest, err := callGit(t, tool, map[string]any{
		"subcommand": "diff", "args": []string{"--cached", "--name-status"}, "start_line": 41, "end_line": 41, "repo": dir,
	})
	if err != nil {
		t.Fatalf("git diff --cached --name-status start_line=41: %v", err)
	}
	if want := "A\tgen/pkg000/file0040.txt"; !strings.Contains(rest, want) {
		t.Errorf("the rerun the notice names did not list the 41st path %q:\n%s", want, rest)
	}
	if strings.Contains(out, "file0040.txt") {
		t.Errorf("the 41st path was listed by the summary, so the rerun's start_line=41 repeats it")
	}
}

// Control: a stage that fits answers exactly as it always did, the count and
// every path, with no notice.
func TestGit_AddOfAFewPathsListsThemAll(t *testing.T) {
	requireGit(t)
	dir := initTestRepo(t)
	stageFiles(t, dir, 3)
	tool := NewGit(WriteDeps{}, func() GitPolicy { return GitPolicy{AllowWrites: true} })

	out, err := callGit(t, tool, map[string]any{"subcommand": "add", "files": []string{"gen"}, "repo": dir})
	if err != nil {
		t.Fatalf("git add: %v", err)
	}
	if strings.Contains(out, truncationMarker) {
		t.Errorf("three staged paths are not a cut:\n%s", out)
	}
	if !strings.HasPrefix(out, "staged 3 file(s):\n") {
		t.Errorf("the small form is unchanged, `staged N file(s):` then the paths:\n%s", out)
	}
	for i := range 3 {
		if want := fmt.Sprintf("file%04d.txt", i); !strings.Contains(out, want) {
			t.Errorf("path %s missing from the listing:\n%s", want, out)
		}
	}
}

func TestFormatStagedSummary_Boundaries(t *testing.T) {
	// Exactly the path cap: whole. One over: cut. (The control for the boundary.)
	if got := formatStagedSummary(nameStatusLines(maxStagedPaths)); strings.Contains(got, truncationMarker) {
		t.Errorf("exactly %d paths is not a cut:\n%s", maxStagedPaths, got[:min(len(got), 300)])
	}
	over := formatStagedSummary(nameStatusLines(maxStagedPaths + 1))
	if !strings.HasPrefix(over, "⚠ TRUNCATED — 40 of 41 files shown") {
		t.Errorf("one path over the cap leads with the notice:\n%s", over[:min(len(over), 300)])
	}

	// Exactly the byte cap with few paths is whole; one byte over is cut. Each
	// path is padded so the listing is exactly maxStagedSummaryBytes long.
	exact := "M\t" + strings.Repeat("p", maxStagedSummaryBytes-2)
	if got := formatStagedSummary(exact); strings.Contains(got, truncationMarker) || !strings.HasPrefix(got, "staged 1 file(s):\n") {
		t.Errorf("a listing of exactly %d bytes is not a cut:\n%.200s", maxStagedSummaryBytes, got)
	}
	if got := formatStagedSummary(exact + "p"); !strings.HasPrefix(got, truncationMarker) {
		t.Errorf("a listing one byte over the cap is cut:\n%.200s", got)
	}

	// Few paths but each very long: the byte cap cuts, at a line boundary, and
	// the notice counts what was listed, not the estimate it was sized from.
	long := strings.Repeat("d/", 600)
	var sb strings.Builder
	for i := range 30 {
		fmt.Fprintf(&sb, "M\t%s%02d.go\n", long, i)
	}
	got := formatStagedSummary(sb.String())
	if len(got) > maxStagedSummaryBytes {
		t.Errorf("byte cap exceeded: %d > %d", len(got), maxStagedSummaryBytes)
	}
	// The room left is filled to within one path (about 1.2 KiB), not given away.
	if len(got) < maxStagedSummaryBytes-1300 {
		t.Errorf("the summary uses %d of %d bytes: the listing was cut shorter than it had to be", len(got), maxStagedSummaryBytes)
	}
	listed := strings.Count(got, ".go")
	if want := fmt.Sprintf("%d of 30 files shown", listed); !strings.Contains(strings.SplitN(got, "\n", 2)[0], want) {
		t.Errorf("the notice must count the %d paths actually listed:\n%s", listed, got[:min(len(got), 200)])
	}
	if strings.HasSuffix(got, "d/") || strings.Contains(got, "\n\n\n") {
		t.Errorf("the cut must land on a line boundary:\n...%s", got[max(0, len(got)-80):])
	}
}

func TestFormatStagedSummary_CountsEveryStatus(t *testing.T) {
	var sb strings.Builder
	for i := range 50 {
		fmt.Fprintf(&sb, "A\ta%02d.go\n", i)
	}
	for i := range 7 {
		fmt.Fprintf(&sb, "M\tm%02d.go\n", i)
	}
	for i := range 3 {
		fmt.Fprintf(&sb, "R%03d\told%d.go\tnew%d.go\n", 100-i, i, i)
	}
	sb.WriteString("D\tgone.go\nX\todd.go\nB\tbroken.go\n")
	got := formatStagedSummary(sb.String())
	if want := "staged 63 file(s): 50 A, 7 M, 1 D, 3 R, 1 B, 1 X"; !strings.Contains(got, want) {
		t.Errorf("per-status counts missing, want %q in:\n%s", want, got[:min(len(got), 400)])
	}
	// Control: the tally is by status letter, so a file count that did not sum
	// would be caught here.
	if 50+7+1+3+1+1 != 63 {
		t.Fatal("fixture arithmetic")
	}
}

func TestKeepWholeLines(t *testing.T) {
	cases := []struct {
		name, in string
		budget   int
		want     string
	}{
		{"fits", "aa\nbb", 100, "aa\nbb"},
		{"exactly the budget is whole", "aa\nbb", 5, "aa\nbb"},
		{"a newline only at the very start is not a boundary to cut at", "\nabcdef", 4, "\nabc"},
		{"cut at a line boundary", "aa\nbb\ncc", 6, "aa\nbb"},
		{"budget lands on a newline", "aa\nbb\ncc", 5, "aa\nbb"},
		{"one long line is cut, never emptied", "abcdefghij", 4, "abcd"},
		{"a rune is never split", "é\né\né", 3, "é"},
	}
	for _, c := range cases {
		if got := keepWholeLines(c.in, c.budget); got != c.want {
			t.Errorf("%s: keepWholeLines(%q, %d) = %q, want %q", c.name, c.in, c.budget, got, c.want)
		}
	}
}

func TestKeepFirstLines(t *testing.T) {
	cases := []struct {
		name, in string
		n        int
		want     string
	}{
		{"fewer lines than the cap", "a\nb\n", 5, "a\nb\n"},
		{"a trailing newline ends the last line, so exactly the cap is whole", "a\nb\n", 2, "a\nb\n"},
		{"exactly the cap", "a\nb\nc", 3, "a\nb\nc"},
		{"over the cap", "a\nb\nc\nd", 2, "a\nb"},
		{"trailing newline after the last kept line", "a\nb\nc\n", 2, "a\nb"},
	}
	for _, c := range cases {
		if got := keepFirstLines(c.in, c.n); got != c.want {
			t.Errorf("%s: keepFirstLines(%q, %d) = %q, want %q", c.name, c.in, c.n, got, c.want)
		}
	}
}

// The listing is cut to the room left once the notice and the count line are
// paid for, to the byte. Sweeping the length of the last listed path by one byte
// at a time walks the listing across that room, so an arithmetic slip anywhere in
// it (a line not paid for, a separator forgotten) makes some length exceed the
// cap, and the sweep must reach the cap exactly to show it measures the edge.
func TestFormatStagedSummary_NeverExceedsTheCapAndReachesIt(t *testing.T) {
	line := func(n int) string { return "M\t" + strings.Repeat("p", n-2) }
	var widest, dropped, kept int
	for last := 100; last <= 500; last++ {
		var sb strings.Builder
		for range 39 {
			sb.WriteString(line(300) + "\n")
		}
		sb.WriteString(line(last) + "\n")
		sb.WriteString("M\textra.go\n") // one path past the cap of 40, so the notice shows
		got := formatStagedSummary(sb.String())
		if len(got) > maxStagedSummaryBytes {
			t.Fatalf("with a last path of %d bytes the summary is %d bytes, over the %d cap", last, len(got), maxStagedSummaryBytes)
		}
		widest = max(widest, len(got))
		if strings.Contains(got, strings.Repeat("p", last-2)) {
			kept++
		} else {
			dropped++
		}
	}
	if widest != maxStagedSummaryBytes {
		t.Errorf("the widest summary in the sweep is %d bytes; the room should be filled to exactly %d", widest, maxStagedSummaryBytes)
	}
	// Control: the sweep crosses the edge, so it saw the last path kept and dropped.
	if kept == 0 || dropped == 0 {
		t.Errorf("the sweep must cross the room: last path kept %d times, dropped %d", kept, dropped)
	}
}
