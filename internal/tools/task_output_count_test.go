package tools

import (
	"fmt"
	"strings"
	"testing"
)

// taggedLines is n lines, each opening and closing with its own number, so a
// line that survives only in part (its first or its last bytes) is still found.
func taggedLines(n, width int) []string {
	lines := make([]string, n)
	for i := range lines {
		lines[i] = fmt.Sprintf("<L%06d>%s<E%06d>", i, strings.Repeat("x", width), i)
	}
	return lines
}

// linesAbsent is how many of the numbered lines do not appear in out at all, not
// even in part: the figure a notice means by "lines dropped".
func linesAbsent(out string, n int) int {
	absent := 0
	for i := range n {
		if !strings.Contains(out, fmt.Sprintf("<L%06d>", i)) && !strings.Contains(out, fmt.Sprintf("<E%06d>", i)) {
			absent++
		}
	}
	return absent
}

// TestCapTaskBytesCounted_CountsTheLinesDroppedWhole: the count the byte cap
// returns is the number of lines wholly absent from what it kept, in every shape
// the cut can take. The middle it drops always holds one line break more than
// the lines dropped whole, since it opens with the one that ends the head's last
// line; the count is that less one. A figure of the breaks themselves would say
// one line too many in all four shapes, and a figure that counted a line kept in
// part would say one too many in the shapes that have one.
func TestCapTaskBytesCounted_CountsTheLinesDroppedWhole(t *testing.T) {
	giant := strings.Repeat("g", 150*1024)
	cases := []struct {
		name  string
		lines []string
	}{
		{"cut at a line break at both ends", taggedLines(3000, 100)},
		{"head is one line with no break in it", append([]string{"<L-1>" + giant + "<E-1>"}, taggedLines(3000, 100)...)},
		{"tail is one line with no break in it", append(taggedLines(3000, 100), "<L-2>"+giant+"<E-2>")},
		{"one line with no break at both ends", append(append([]string{"<L-1>" + giant + "<E-1>"}, taggedLines(3000, 100)...), "<L-2>"+giant+"<E-2>")},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			in := strings.Join(c.lines, "\n") + "\n"
			out, dropped := capTaskBytesCounted(in)
			if len(out) >= len(in) {
				t.Fatalf("the input (%d bytes) was not cut (%d bytes kept)", len(in), len(out))
			}
			// The two giant lines carry their own markers, so count only the numbered ones.
			if want := linesAbsent(out, 3000); dropped != want {
				t.Errorf("reported %d lines dropped, %d are absent from the result", dropped, want)
			}
			// The control: the count is not vacuous, and a mutated count would show.
			if dropped < 100 {
				t.Errorf("a shape built to drop thousands of lines reported only %d", dropped)
			}
		})
	}
}

// TestCapTaskOutputCounted_NeverCountsLow: with both caps firing the figure may run
// a line or two high (the line cap's marker lines, when the byte cap drops them),
// but never below the lines of the input that are absent from the result, which is
// what lets a notice built from it claim no more was shown than was.
func TestCapTaskOutputCounted_NeverCountsLow(t *testing.T) {
	// 600 lines of 400 B: over the 200-line cap, and what the line cap keeps is
	// still over the byte cap, so both fire.
	in := strings.Join(taggedLines(600, 400), "\n") + "\n"
	out, reported := capTaskOutputCounted(in)
	absent := linesAbsent(out, 600)
	if absent == 0 {
		t.Fatalf("both caps should have dropped lines: input %d B, result %d B", len(in), len(out))
	}
	if reported < absent || reported > absent+2 {
		t.Errorf("reported %d lines dropped, %d are absent: want the count in [%d, %d]", reported, absent, absent, absent+2)
	}
}
