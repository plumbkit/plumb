package tools

import (
	"fmt"
	"strings"

	"github.com/plumbkit/plumb/internal/answer"
	"github.com/plumbkit/plumb/internal/textfmt"
)

// firstWindowLine is the 1-based number of the first line a read returns.
func firstWindowLine(start *int) int {
	if start != nil && *start > 1 {
		return *start
	}
	return 1
}

// readCut describes a read of content (which starts at line first of its file)
// that is over maxReadFileBytes: how much of it the cap keeps, which falls on a
// line boundary, and the line that continues it. ShownBytes is the length of the
// kept prefix, which the caller slices to.
func readCut(content string, first int) answer.Cut {
	kept := content[:maxReadFileBytes]
	if idx := strings.LastIndex(kept, "\n"); idx > 0 {
		kept = kept[:idx]
	}
	shownLines, totalLines := displayLineCount(kept), displayLineCount(content)
	c := answer.Cut{
		Unit: "lines", Shown: shownLines, Total: totalLines,
		ShownBytes: len(kept), TotalBytes: len(content),
		Cause:  "the " + textfmt.HumanBytes(maxReadFileBytes) + " read cap",
		Regrow: fmt.Sprintf("start_line=%d", first+shownLines),
		Narrow: []string{"start_line", "end_line"},
	}
	if shownLines >= totalLines {
		// The cap fell inside the last line, so no later line exists to start from.
		c.Regrow = "a pattern, which selects lines: this one line is over the cap"
	}
	return c
}

// searchWithinFileCut describes a pattern-mode read that stopped at its match or
// byte cap. The scan stopped, so how many matches exist is unknown and the count
// is a floor. The way on is to resume after the last line shown, which is exact
// where raising max_matches is not: the byte cap, not the match cap, may be what
// stopped it.
func searchWithinFileCut(matches []matchLine, matchCount int) answer.Cut {
	resume := 1
	if len(matches) > 0 {
		resume = matches[len(matches)-1].lineNo + 1
	}
	return answer.Cut{
		Unit: "matches", Shown: matchCount, Total: matchCount, TotalIsFloor: true,
		Cause:  "the scan stopped at its match or " + textfmt.HumanBytes(maxReadFileBytes) + " output cap",
		Regrow: fmt.Sprintf("start_line=%d, repeating the pattern", resume),
		Narrow: []string{"pattern", "start_line", "end_line"},
	}
}
