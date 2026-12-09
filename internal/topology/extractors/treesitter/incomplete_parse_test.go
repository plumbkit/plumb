package treesitter

import (
	"testing"

	tsg "github.com/odvcencio/gotreesitter"
)

// TestIncompleteParse pins which parse outcomes extractWith refuses to walk.
//
// It is a table over the three facts gotreesitter reports, not a parse of real
// input, because two of its rows cannot be produced on cue: a retry-pass timeout
// needs a first pass that accepts a tree with errors and a timer that expires
// between the retry passes, and no source or budget does that deterministically
// across machines (a budget tuned on one parses to completion or times out in
// the first pass on another). The end-to-end rows that can be made
// deterministic are covered where they belong — TestExtractWith_MidParse* for a
// first-pass cut and TestYAML_StrayParenKeepsPartialIndex for accepted_prefix.
func TestIncompleteParse(t *testing.T) {
	const (
		accepted = tsg.ParseStopAccepted
		prefix   = tsg.ParseStopAcceptedPrefix
		timeout  = tsg.ParseStopTimeout
		cancel   = tsg.ParseStopCancelled
		none     = tsg.ParseStopNone
	)
	cases := []struct {
		name         string
		stoppedEarly bool
		reason       tsg.ParseStopReason
		retry        tsg.ParseStopReason
		want         tsg.ParseStopReason // none means "walk the tree"
	}{
		{"complete parse", false, accepted, none, none},
		{"accepted prefix is a usable partial index", true, prefix, none, none},
		{"first pass timed out", true, timeout, none, timeout},
		{"first pass cancelled", true, cancel, none, cancel},
		{"iteration limit", true, tsg.ParseStopIterationLimit, none, tsg.ParseStopIterationLimit},
		{"node limit", true, tsg.ParseStopNodeLimit, none, tsg.ParseStopNodeLimit},
		{"memory budget", true, tsg.ParseStopMemoryBudget, none, tsg.ParseStopMemoryBudget},
		{"token source EOF", true, tsg.ParseStopTokenSourceEOF, none, tsg.ParseStopTokenSourceEOF},
		// The retry-pass cases: the tree is "accepted" and not stopped early, so
		// only RetryStopReason can say the budget ran out.
		{"retry pass timed out", false, accepted, timeout, timeout},
		{"retry pass cancelled", false, accepted, cancel, cancel},
		{"accepted prefix does not mask a retry timeout", true, prefix, timeout, timeout},
		// The first pass's own stop wins when both are set: it is the more
		// fundamental truncation, and the one the caller reclassifies by context.
		{"first-pass stop wins over a retry stop", true, cancel, timeout, cancel},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, incomplete := incompleteParse(tc.stoppedEarly, tc.reason, tc.retry)
			if wantIncomplete := tc.want != none; incomplete != wantIncomplete {
				t.Fatalf("incompleteParse(%v, %q, %q) incomplete = %v, want %v", tc.stoppedEarly, tc.reason, tc.retry, incomplete, wantIncomplete)
			}
			if incomplete && got != tc.want {
				t.Errorf("reason = %q, want %q", got, tc.want)
			}
		})
	}
}
