package tools

import (
	"fmt"
	"strings"
	"testing"
)

// hunkedChange builds an old/new pair whose diff has `hunks` separate hunks, each
// changing `changed` consecutive lines and sitting far enough from the next to
// stay its own hunk.
func hunkedChange(hunks, changed int) (before, after string) {
	const spacing, lead = 25, 5 // lead unchanged lines open each block, so every hunk has its full leading context
	var b, a strings.Builder
	for i := range hunks * spacing {
		line := fmt.Sprintf("line %d", i)
		b.WriteString(line + "\n")
		if at := i % spacing; at >= lead && at < lead+changed {
			line += " changed"
		}
		a.WriteString(line + "\n")
	}
	return b.String(), a.String()
}

func shownHunks(diff string) int { return strings.Count(diff, "\n@@") }

// A diff cut at the line cap must say how many hunks it left out. "(diff
// truncated; the full diff is in write_history)" left a reader to guess whether
// one more hunk or twenty had been dropped.
func TestUnifiedDiff_TruncationCountsTheHunksNotShown(t *testing.T) {
	const hunks = 20
	before, after := hunkedChange(hunks, 1) // 9 lines a hunk: the cap falls inside one
	diff := unifiedDiff("f.txt", before, after)

	shown := shownHunks(diff)
	if shown == 0 || shown >= hunks {
		t.Fatalf("fixture: %d of %d hunks shown, want a diff cut part-way", shown, hunks)
	}
	// The hunk the cap fell in is shown, cut short, so it is not counted as missing.
	want := fmt.Sprintf("%d more hunks not shown", hunks-shown)
	if !strings.Contains(diff, want) {
		t.Errorf("the truncation note should say %q:\n%s", want, tailLines(diff, 3))
	}
	if !strings.Contains(diff, "cut short") {
		t.Errorf("the note should say the last hunk shown is cut short:\n%s", tailLines(diff, 3))
	}
	if !strings.Contains(diff, "write_history") {
		t.Errorf("the note should still point at write_history:\n%s", tailLines(diff, 3))
	}
}

// When the cap falls exactly between two hunks, nothing was cut short, and the
// hunk the cap reached is one of those not shown.
func TestUnifiedDiff_TruncationOnAHunkBoundary(t *testing.T) {
	const hunks = 20
	before, after := hunkedChange(hunks, 3) // 13 lines a hunk: 2 header lines + 6 hunks = the 80-line cap
	diff := unifiedDiff("f.txt", before, after)

	if got := shownHunks(diff); got != 6 {
		t.Fatalf("fixture: %d hunks shown, want 6", got)
	}
	want := fmt.Sprintf("%d more hunks not shown", hunks-6)
	if !strings.Contains(diff, want) {
		t.Errorf("the truncation note should say %q:\n%s", want, tailLines(diff, 3))
	}
	if strings.Contains(diff, "cut short") {
		t.Errorf("no hunk was cut short, so the note must not say so:\n%s", tailLines(diff, 3))
	}
}

// A diff within the cap carries no note at all.
func TestUnifiedDiff_NoTruncationNoNote(t *testing.T) {
	before, after := hunkedChange(3, 1)
	if diff := unifiedDiff("f.txt", before, after); strings.Contains(diff, "truncated") {
		t.Errorf("a diff within the cap should carry no truncation note:\n%s", diff)
	}
}

func tailLines(s string, n int) string {
	lines := strings.Split(s, "\n")
	return strings.Join(lines[max(0, len(lines)-n):], "\n")
}
