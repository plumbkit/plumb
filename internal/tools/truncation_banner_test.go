package tools

import (
	"strings"
	"testing"

	"github.com/plumbkit/plumb/internal/answer"
)

// TestWithTruncationBanner_LeadsThePayload pins the placement, which is the
// whole point: the notice qualifies everything after it, so a reader that stops
// early still sees it. A trailing-only notice is what let a 119 KB
// topology_affected response read as complete when the row that mattered had
// been cut.
func TestWithTruncationBanner_LeadsThePayload(t *testing.T) {
	body := "result one\nresult two\n[truncated: max_results reached]"
	cut := answer.Cut{Unit: "packages", Shown: 50, Total: 50, TotalIsFloor: true, Regrow: "max_results=N"}
	got := withTruncationBanner(body, cut)

	if !strings.HasPrefix(got, truncationMarker) {
		t.Errorf("notice must be the first thing in the payload, got:\n%s", got)
	}
	if strings.Index(got, truncationMarker) > strings.Index(got, "result one") {
		t.Error("notice must precede the results it qualifies")
	}
	if !strings.Contains(got, "max_results=N") {
		t.Error("notice must name the parameter that returns the rest")
	}
	if want := answer.Lead(cut) + "\n\n" + body; got != want {
		t.Errorf("the banner must be the shared grammar's line, a blank line, then the body:\n got %q\nwant %q", got, want)
	}
	// The trailing marker is kept deliberately: the leading copy changes the
	// reading, the trailing one marks where the data actually stops.
	if !strings.HasSuffix(got, "[truncated: max_results reached]") {
		t.Error("the existing trailing marker must survive")
	}
}

// TestWithTruncationBanner_UntouchedWhenComplete keeps the banner off the
// overwhelmingly common path, so its presence is always information.
func TestWithTruncationBanner_UntouchedWhenComplete(t *testing.T) {
	body := "result one\nresult two"
	if got := withTruncationBanner(body, answer.Cut{}); got != body {
		t.Errorf("a complete payload must be returned unchanged, got:\n%s", got)
	}
	if strings.Contains(withTruncationBanner(body, answer.Cut{}), truncationMarker) {
		t.Error("a complete payload must never carry a truncation marker")
	}
}

// withLeadNotes keeps a cut's banner on the first line while an advisory note
// still precedes everything else. The control is the uncut payload, where the
// note is simply first.
func TestWithLeadNotes_KeepTheBannerFirst(t *testing.T) {
	notes := "note: redirected to the parent directory.\n\n"
	cut := answer.Cut{Unit: "results", Shown: 2, Total: 2, TotalIsFloor: true, Regrow: "max_results=N"}

	got := withLeadNotes(notes, withTruncationBanner("a.go\nb.go\n", cut))
	lines := strings.Split(got, "\n")
	if !strings.HasPrefix(lines[0], truncationMarker) {
		t.Fatalf("a cut result's first line is its banner, got:\n%s", got)
	}
	if !strings.Contains(got, notes+"a.go") {
		t.Errorf("the note must follow the banner, ahead of the body:\n%s", got)
	}

	if got := withLeadNotes(notes, "a.go\nb.go\n"); got != notes+"a.go\nb.go\n" {
		t.Errorf("without a banner the note leads, got:\n%s", got)
	}
	if got := withLeadNotes("", "a.go\n"); got != "a.go\n" {
		t.Errorf("no notes leaves the body alone, got %q", got)
	}
	// A body that merely begins with the marker but has no banner's blank line
	// is not split: the note goes first rather than into the middle of a line.
	lone := truncationMarker + " — no blank line follows"
	if got := withLeadNotes(notes, lone); got != notes+lone {
		t.Errorf("a marker with no blank line after it must not be split, got %q", got)
	}
}
