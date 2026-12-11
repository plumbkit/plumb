package tools

import (
	"strings"
	"testing"
)

// The 200-line cap is for log and blame, the two commands whose unwindowed answer
// has no natural end. The notice names which of them it cut.
func TestFormatGitOutput_CapsBlameAsWellAsLog(t *testing.T) {
	for _, sub := range []string{"log", "blame"} {
		got := formatGitOutput(sub, cutLines("a line of "+sub, 300), false)
		first := strings.SplitN(got, "\n", 2)[0]
		if !strings.HasPrefix(first, "⚠ TRUNCATED — 200 of 300 lines shown") || !strings.Contains(first, "the 200-line "+sub+" cap") {
			t.Errorf("%s over 200 lines must lead with the notice naming its cap:\n%s", sub, first)
		}
		if strings.Count(got, "\n") > 200+3 {
			t.Errorf("%s kept more than 200 lines of output", sub)
		}
	}
	// Control: show and diff have no line cap, so 300 short lines come back whole.
	for _, sub := range []string{"show", "diff"} {
		if got := formatGitOutput(sub, cutLines("a line of "+sub, 300), false); strings.Contains(got, truncationMarker) {
			t.Errorf("%s of 300 short lines is under the byte cap and has no line cap:\n%.200s", sub, got)
		}
	}
}

// Exactly the byte cap is whole; one byte over is cut, at a line boundary.
func TestFormatGitOutput_ByteCapBoundary(t *testing.T) {
	line := strings.Repeat("x", 63) + "\n" // 64 bytes
	exact := strings.Repeat(line, maxGitBytes/len(line))
	if len(exact) != maxGitBytes {
		t.Fatalf("fixture is %d bytes, want exactly %d", len(exact), maxGitBytes)
	}
	if got := formatGitOutput("show", exact, false); strings.Contains(got, truncationMarker) {
		t.Errorf("output of exactly %d bytes is not cut:\n%.200s", maxGitBytes, got)
	}
	over := formatGitOutput("show", exact+"y\n", false)
	if !strings.HasPrefix(over, truncationMarker) {
		t.Fatalf("one line past the cap must lead with the notice:\n%.200s", over)
	}
	body := strings.SplitN(over, "\n\n", 2)[1]
	if len(body) > maxGitBytes || !strings.HasSuffix(body, "x") {
		t.Errorf("the cut keeps whole lines within the cap: %d bytes, ends %q", len(body), body[max(0, len(body)-3):])
	}
}

// A log both the line cap and the byte cap cut is one notice that says both.
func TestFormatGitOutput_BothCapsAreOneNotice(t *testing.T) {
	var sb strings.Builder
	for range 300 {
		sb.WriteString(strings.Repeat("c", 599) + "\n") // 200 of these are 117 KiB: over the byte cap too
	}
	got := formatGitOutput("log", sb.String(), false)
	if n := strings.Count(got, truncationMarker); n != 1 {
		t.Fatalf("two caps must be reported once, found %d notices", n)
	}
	first := strings.SplitN(got, "\n", 2)[0]
	for _, want := range []string{"cut at the 200-line log cap", " and again cut at the 100.0 KiB response cap"} {
		if !strings.Contains(first, want) {
			t.Errorf("the notice must name both causes, missing %q:\n%s", want, first)
		}
	}
	// Control: a log only the line cap cuts names only that cause.
	one := strings.SplitN(formatGitOutput("log", cutLines("short", 300), false), "\n", 2)[0]
	if strings.Contains(one, "and again") || strings.Contains(one, "response cap") {
		t.Errorf("only the line cap fired, yet:\n%s", one)
	}
}
