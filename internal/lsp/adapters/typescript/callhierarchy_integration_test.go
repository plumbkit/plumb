//go:build integration

package typescript_test

import (
	"path/filepath"
	"testing"

	"github.com/plumbkit/plumb/internal/lsp/protocol"
)

// typescript-language-server declares callHierarchyProvider only to a client that
// advertises textDocument.callHierarchy, though it answers prepareCallHierarchy
// either way. plumb's handshake advertises it, so the declaration the
// call_hierarchy note reads is there. The control runs the same server against a
// handshake without the capability: it must still declare nothing, or the first
// half would pass for a reason other than the advertisement.
func TestIntegration_DeclaresCallHierarchyToAClientThatAdvertisesIt(t *testing.T) {
	fixture := filepath.Join(repoRoot(t), "testdata", "typescript-fixture")

	ad := startTSServer(t, fixture)
	caps := ad.Capabilities()
	if caps == nil {
		t.Fatal("no capabilities after initialize")
	}
	if !caps.CallHierarchyEnabled() {
		t.Errorf("typescript-language-server %s declared no callHierarchyProvider to plumb's own handshake", tsVersion())
	}

	silent := startTSServerWith(t, fixture, func(p *protocol.InitializeParams) {
		p.Capabilities.TextDocument.CallHierarchy = nil
	})
	if silentCaps := silent.Capabilities(); silentCaps == nil || silentCaps.CallHierarchyEnabled() {
		t.Errorf("typescript-language-server %s declared call hierarchy to a client that advertised none; "+
			"the evidence that the advertisement is what makes it declare no longer holds", tsVersion())
	}
}
