package cli

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/plumbkit/plumb/internal/config"
)

// TestEnrichToolOutput_CutsToTheClientsResultLimit pins the PLAN-613 wiring:
// the connection cuts a result over the connected client's own limit, before
// anything is appended, and leaves an unmeasured client's result whole. The
// unknown-client half is the control: the same text passes untouched, so the
// cut is the client's limit at work, not a size rule.
func TestEnrichToolOutput_CutsToTheClientsResultLimit(t *testing.T) {
	big := strings.Repeat("internal/x.go:12: a matching line of text\n", 4000) // ~170 KB
	for _, tc := range []struct {
		client string
		cut    bool
	}{
		{"claude-code", true},
		{"some-unmeasured-client", false},
	} {
		s := &connSession{store: config.NewStore(config.Defaults())}
		s.mutate(func(v *sessionView) { v.clientName = tc.client })
		got := s.enrichToolOutput(context.Background(), "search_in_files", json.RawMessage(`{}`), big)
		if cut := strings.Contains(got, "# plumb-note: response cut"); cut != tc.cut {
			t.Errorf("%s: cut = %v, want %v (len %d)", tc.client, cut, tc.cut, len(got))
		}
		if tc.cut && len(got) > 60*1024 {
			t.Errorf("%s: result still %d bytes after the cut", tc.client, len(got))
		}
		if !tc.cut && !strings.HasPrefix(got, big) {
			t.Errorf("%s: an unmeasured client's result must pass whole", tc.client)
		}
	}
}
