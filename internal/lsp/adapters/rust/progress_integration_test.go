//go:build integration

package rust_test

import (
	"encoding/json"
	"path/filepath"
	"testing"
	"time"

	"github.com/plumbkit/plumb/internal/lsp"
	"github.com/plumbkit/plumb/internal/lsp/adapters/rust"
)

// rust-analyzer sends no work-done progress to a client that does not advertise
// window.workDoneProgress, and it asks the client to create each token first. With
// plumb's handshake it reports its indexing, and the tracker the pool subscribes
// follows it. The tracker here is fed the server's own notifications, subscribed
// before Initialize because the first begin arrives straight after `initialized`.
func TestIntegration_ReportsWorkDoneProgressWhileIndexing(t *testing.T) {
	fixture := filepath.Join(repoRoot(t), "testdata", "rust-fixture")

	var tracker lsp.ProgressTracker
	seen := make(chan []string, 1)
	startRustAnalyzerWith(t, fixture, func(ad *rust.Adapter) {
		ad.Subscribe(func(method string, params json.RawMessage) {
			tracker.Handle(method, params)
			// Read the tracker in the same callback as the message it just took, so
			// what is checked is what the server's own begin made active, not a
			// race with its end.
			if titles := tracker.Titles(); len(titles) > 0 {
				select {
				case seen <- titles:
				default:
				}
			}
		})
	})

	select {
	case titles := <-seen:
		t.Logf("rust-analyzer reported work in progress: %q", titles)
	case <-time.After(120 * time.Second):
		t.Fatal("rust-analyzer reported no work-done progress within 120s of initialize; " +
			"it asks the client to create a token and sends progress only to one that advertises window.workDoneProgress")
	}

	// The end clears it: once the server settles, nothing it reports is left active.
	deadline := time.Now().Add(120 * time.Second)
	for len(tracker.Titles()) > 0 {
		if time.Now().After(deadline) {
			t.Fatalf("work still active 120s on, so an end was never seen: %q", tracker.Titles())
		}
		time.Sleep(500 * time.Millisecond)
	}
}
