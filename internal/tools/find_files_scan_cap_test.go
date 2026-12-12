package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// TestFindFiles_RankedScanCapNamesItsOwnCause: a size or modified ranking walks up
// to findFilesSortScanCap matches before it sorts, so past that the order is the
// order of the first matches the walk reached, not of the tree. The notice said the
// walk "stopped at max_results", which it had not, and pointed at max_results as
// the way on, which cannot help; it must name the scan cap and the narrowing that can.
func TestFindFiles_RankedScanCapNamesItsOwnCause(t *testing.T) {
	dir := flatTree(t, findFilesSortScanCap+1)
	out := runFindFiles(t, map[string]any{"path": dir, "sort_by": "size", "max_results": 10})
	line := cutNotice(t, out)
	for _, want := range []string{
		fmt.Sprintf("ranked only the first %d matches", findFilesSortScanCap),
		fmt.Sprintf("10 of %d+ results shown", findFilesSortScanCap),
		"re-run with a narrower pattern or path",
	} {
		if !strings.Contains(line, want) {
			t.Errorf("the notice must say %q:\n%s", want, line)
		}
	}
	if strings.Contains(line, "max_results=N") || strings.Contains(line, "stopped at max_results") {
		t.Errorf("max_results is not what stopped this walk, and raising it cannot help:\n%s", line)
	}

	// The scan cap is also the ceiling when max_results is asked for at its own
	// maximum: the walk then stops at 5000 matches, which is the scan cap whichever
	// name it is given, and the order is just as much in doubt.
	atMax := runFindFiles(t, map[string]any{"path": dir, "sort_by": "modified", "max_results": findFilesSortScanCap})
	if line := cutNotice(t, atMax); !strings.Contains(line, "ranked only the first") || strings.Contains(line, "stopped at max_results") {
		t.Errorf("a ranking asked for at max_results=%d still stopped at the scan cap:\n%s", findFilesSortScanCap, line)
	}

	// A name sort never lifts the early stop, so it stops at max_results whatever
	// the tree holds, and says that.
	byName := runFindFiles(t, map[string]any{"path": dir, "max_results": 10})
	if line := cutNotice(t, byName); !strings.Contains(line, "the walk stopped at max_results=10") {
		t.Errorf("a name-sorted walk stops at max_results however big the tree:\n%s", line)
	}
}

// TestFindFiles_RankedListTrimmedByMaxResultsDidNotStopTheWalk: under the scan cap a
// size or modified ranking finishes its walk and ranks every match, and max_results
// then keeps the first few. The walk did not stop, so the notice may not say it did
// (it said "the walk stopped at max_results=10"); it knows how many matches there
// were, so it says that, and the way on is the one that can help.
func TestFindFiles_RankedListTrimmedByMaxResultsDidNotStopTheWalk(t *testing.T) {
	out := runFindFiles(t, map[string]any{"path": flatTree(t, 50), "sort_by": "size", "max_results": 10})
	line := cutNotice(t, out)
	for _, want := range []string{
		"10 of 50 results shown",
		"sort_by=size ranked all 50 matches and max_results=10 kept the first 10",
		"re-run with max_results=N",
	} {
		if !strings.Contains(line, want) {
			t.Errorf("the notice must say %q:\n%s", want, line)
		}
	}
	for _, bad := range []string{"the walk stopped", "50+", "10+"} {
		if strings.Contains(line, bad) {
			t.Errorf("the walk finished and the total is known, so the notice must not say %q:\n%s", bad, line)
		}
	}

	// Positive control: ranked with room for every match, nothing is cut at all.
	whole := runFindFiles(t, map[string]any{"path": flatTree(t, 50), "sort_by": "size", "max_results": 50})
	if strings.Contains(whole, "TRUNCATED") {
		t.Errorf("a ranking that kept every match is not cut:\n%s", whole)
	}
}

// TestFindFilesWhyOf pins what a short list is said to have been cut from, case by
// case, because the formatter prefers the scan-cap cause and so would hide a
// rankedOf set alongside it, or one set for a list that nothing trimmed.
func TestFindFilesWhyOf(t *testing.T) {
	ranked := findFilesArgs{SortBy: "size", MaxResults: 10}
	byName := findFilesArgs{SortBy: "name", MaxResults: 10}
	beyondCap := findFilesArgs{SortBy: "size", MaxResults: findFilesSortScanCap + 1}
	walkErr := errors.New("walk failed")
	for _, tc := range []struct {
		name    string
		a       findFilesArgs
		stopped bool
		err     error
		matches int
		want    findFilesWhy
	}{
		{"a ranking stopped at the scan cap names the cap and no total", ranked, true, nil, findFilesSortScanCap, findFilesWhy{scanCapped: true}},
		{"a name sort stopped at max_results names neither", byName, true, nil, 10, findFilesWhy{}},
		{"a ranking asked past the scan cap stopped at its own max_results", beyondCap, true, nil, findFilesSortScanCap + 1, findFilesWhy{}},
		{"a finished ranking that kept the first few knows its total", ranked, false, nil, 50, findFilesWhy{rankedOf: 50}},
		{"a finished ranking one past max_results knows its total", ranked, false, nil, 11, findFilesWhy{rankedOf: 11}},
		{"a list that fills max_results exactly was not trimmed", ranked, false, nil, 10, findFilesWhy{}},
		{"a list under max_results was not trimmed", ranked, false, nil, 3, findFilesWhy{}},
		{"a walk that ended on an error ranked only what it reached", ranked, false, walkErr, 50, findFilesWhy{walkErr: walkErr, reached: 50}},
		{"a walk that ended on an error but kept every match trimmed nothing", ranked, false, walkErr, 10, findFilesWhy{}},
		{"a name sort cannot be trimmed after a walk error", byName, false, walkErr, 50, findFilesWhy{}},
	} {
		if got := findFilesWhyOf(tc.a, tc.stopped, tc.err, tc.matches); got != tc.want {
			t.Errorf("%s: got %+v, want %+v", tc.name, got, tc.want)
		}
	}
}

// A walk that ended on something other than the deadline says what it ended on, in
// the same sentence, with the matches it reached as the floor of the total.
func TestFindFilesCut_NamesAWalkErrorThatIsNotTheDeadline(t *testing.T) {
	a := findFilesArgs{SortBy: "size", MaxResults: 3}
	cut := findFilesCut(make([]findFileHit, 3), a, findFilesWhy{walkErr: errors.New("permission denied"), reached: 7})
	if want := "the walk stopped on permission denied, so sort_by=size ranked only the 7 matches it reached"; cut.Cause != want {
		t.Errorf("cause = %q, want %q", cut.Cause, want)
	}
	if cut.Total != 7 || !cut.TotalIsFloor || cut.Shown != 3 {
		t.Errorf("shown %d of %d (floor %v), want 3 of 7 as a floor", cut.Shown, cut.Total, cut.TotalIsFloor)
	}
}

// findFilesWith runs find_files over ctx.
func findFilesWith(ctx context.Context, t *testing.T, args map[string]any) string {
	t.Helper()
	raw, err := json.Marshal(args)
	if err != nil {
		t.Fatal(err)
	}
	out, err := NewFindFiles(nil).Execute(ctx, raw)
	if err != nil {
		t.Fatalf("find_files(%v): %v", args, err)
	}
	return out
}

// A ranking whose walk ended on its deadline, with more matches than max_results,
// found only some of the tree. It said "the walk stopped at max_results=3", which is
// not what stopped it, and the total it gave ("3+") was the number shown, not the
// number reached. The notice names the deadline and the matches reached, whose count
// is read from a listing of the same walk that cuts nothing. The control is the same
// call over a walk that finishes, which does rank them all.
func TestFindFiles_RankedListFromAWalkThatTimedOutNamesTheDeadline(t *testing.T) {
	dir := flatTree(t, 50)
	whole := findFilesWith(newExpiringCtx(10), t, map[string]any{"path": dir, "max_results": 500})
	m := regexp.MustCompile(`(\d+) result\(s\) \(partial — walk timed out`).FindStringSubmatch(whole)
	if m == nil {
		t.Fatalf("the expiring walk must end on its deadline, or the check below proves nothing:\n%s", whole)
	}
	reached, _ := strconv.Atoi(m[1])
	if reached <= 3 || reached >= 50 {
		t.Fatalf("the walk must reach more matches than max_results=3 and not all 50, got %d", reached)
	}

	args := map[string]any{"path": dir, "sort_by": "size", "max_results": 3}
	timedOut := findFilesWith(newExpiringCtx(10), t, args)
	want := fmt.Sprintf("⚠ TRUNCATED — 3 of %d+ results shown (the walk timed out after 30s, so sort_by=size ranked only the %d matches it reached). "+
		"More: none kept; re-run with a narrower pattern or path. Narrow: pattern, max_depth, path.", reached, reached)
	if got := cutNotice(t, timedOut); got != want {
		t.Errorf("notice:\n got  %s\n want %s", got, want)
	}

	finished := findFilesWith(context.Background(), t, args)
	if !strings.Contains(finished, "ranked all 50 matches") {
		t.Errorf("the same call over a finished walk ranks all of them:\n%s", finished)
	}
}
