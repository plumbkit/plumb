package tools

import (
	"testing"

	"github.com/plumbkit/plumb/internal/stats"
)

// The holdout's outcome measures count calls by tool name, and stats sits below
// this package so it cannot read the registry. A renamed or removed tool would
// leave a name that matches no call and so quietly zero a measure; this pins
// every name the measures count to a registered tool.
func TestSessionOutcomeToolsAreRegistered(t *testing.T) {
	registered := map[string]bool{}
	for _, tl := range append(leanToolSet(), nonLeanToolSet()...) {
		registered[tl.Name()] = true
	}
	reads, edits := stats.OutcomeTools()
	if len(reads) == 0 || len(edits) == 0 {
		t.Fatalf("an empty tool set: reads %v, edits %v", reads, edits)
	}
	for _, name := range append(reads, edits...) {
		if !registered[name] {
			t.Errorf("stats counts calls to %q for the session outcome measures, but no registered tool has that name", name)
		}
	}
}
