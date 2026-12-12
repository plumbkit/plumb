package tools

import (
	"fmt"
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
		"re-run with a narrower pattern or path",
	} {
		if !strings.Contains(line, want) {
			t.Errorf("the notice must say %q:\n%s", want, line)
		}
	}
	if strings.Contains(line, "max_results=N") || strings.Contains(line, "stopped at max_results") {
		t.Errorf("max_results is not what stopped this walk, and raising it cannot help:\n%s", line)
	}

	// The controls, one on each side of the scan cap. Under it the ranking saw every
	// match, so the walk did not stop and the list was cut at max_results alone; a
	// name sort never lifts the early stop, so it stops at max_results whatever the
	// tree holds.
	small := runFindFiles(t, map[string]any{"path": flatTree(t, 50), "sort_by": "size", "max_results": 10})
	if line := cutNotice(t, small); !strings.Contains(line, "stopped at max_results=10") || !strings.Contains(line, "max_results=N") {
		t.Errorf("a ranked list cut by max_results alone keeps that cause and remedy:\n%s", line)
	}
	byName := runFindFiles(t, map[string]any{"path": dir, "max_results": 10})
	if line := cutNotice(t, byName); !strings.Contains(line, "stopped at max_results=10") {
		t.Errorf("a name-sorted walk stops at max_results however big the tree:\n%s", line)
	}
}
