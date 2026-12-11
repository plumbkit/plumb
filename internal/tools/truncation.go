package tools

import (
	"strings"

	"github.com/plumbkit/plumb/internal/answer"
)

// Where a truncation notice belongs, and why it is not the end.
//
// A truncation notice is not a footnote. It changes how everything ABOVE it
// must be read: a list that was cut is not a list of "the results", it is a
// list of *some* results, and a reader who does not know that will draw a
// conclusion the data does not support. Printing it only after the payload puts
// the correction after the conclusion.
//
// That is not hypothetical. `topology_affected` announced its cut on the last
// line of a 119 KB response; the 1,037 rows above read as complete, and the one
// test that actually covered the change had been cut. The marker was present and
// correct the whole time, and it did not help, because nothing reaches the last
// line of a wall of results — an LLM least of all, since a long tool result is
// exactly what gets skimmed or elided.
//
// So every truncated payload leads with the notice and keeps its trailing one.
// The duplication is deliberate: the top line is what changes the reading, the
// bottom line is what a reader who did make it to the end sees at the point the
// data stops.
//
// Each notice must say three things, because a notice that only says "truncated"
// leaves the reader unable to act: what was cut, how much is missing where that
// is known, and the specific parameter that returns the rest. The wording is not
// each site's own: internal/answer renders the one grammar (answer.Lead), and a
// site describes its cut as an answer.Cut.

// truncationMarker prefixes both the leading and trailing notice. The symbol is
// carried so a notice is greppable and visually distinct from content in a
// payload that is otherwise plain text.
const truncationMarker = answer.Marker

// withTruncationBanner puts the notice ahead of the payload it qualifies. A zero
// Cut returns body untouched, so callers can pass through unconditionally rather
// than branching at every return.
func withTruncationBanner(body string, c answer.Cut) string {
	if c.IsZero() {
		return body
	}
	return answer.Lead(c) + "\n\n" + body
}

// rankedListCut describes a ranked list that stopped at its limit, or the zero
// Cut when it did not. found is how many rows the source returned, which the
// caller asked for one past the limit so an exact fit can be told from a cut:
// the total is therefore a floor, never a count.
func rankedListCut(unit string, found, limit int, regrow string, narrow ...string) answer.Cut {
	if found <= limit {
		return answer.Cut{}
	}
	return answer.Cut{Unit: unit, Shown: limit, Total: found, TotalIsFloor: true, Regrow: regrow, Narrow: narrow}
}

// withLeadNotes puts advisory notes (a redirect, a fallback) ahead of body, but
// beneath body's leading truncation banner when it has one. The banner changes
// how the whole result is read, so an advisory must not push it down the page: a
// find_files call that was redirected from a file to its directory put its
// banner on the third line, below a note that has nothing to do with the cut.
func withLeadNotes(notes, body string) string {
	if notes == "" {
		return body
	}
	if strings.HasPrefix(body, truncationMarker) {
		if end := strings.Index(body, "\n\n"); end >= 0 {
			return body[:end+2] + notes + body[end+2:]
		}
	}
	return notes + body
}
