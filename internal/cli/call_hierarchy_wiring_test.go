package cli

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/plumbkit/plumb/internal/lsp/protocol"
)

// capabilitiesProbe is the exported lookup on the registered call_hierarchy tool.
type capabilitiesProbe interface {
	CapabilitiesFor(ctx context.Context, uri string) *protocol.ServerCapabilities
}

// The tool the real registration path builds must ask the server that owns the
// file, not the connection's primary one. Without WithCapabilities at
// registration the tool falls back to its client's Capabilities, which is the
// primary's, and a banner naming what "the server" declared would name the wrong
// server for any file another language owns. The probe is the REGISTERED tool, not
// a hand-built stand-in, so a dropped setter fails here.
func TestCallHierarchyWiring_ReadsTheServerOwningTheFile(t *testing.T) {
	s, srv := buildTestConnSession(t)
	rootA, rootB := setupTwoProjects(t)
	declaring := &protocol.ServerCapabilities{CallHierarchyProvider: &protocol.BoolOrOptions{Enabled: true}}
	silent := &protocol.ServerCapabilities{}
	installEntry(s.pool, rootA, &capsStubClient{caps: declaring})
	installEntry(s.pool, rootB, &capsStubClient{caps: silent})
	s.sessionProxy.setPrimary(rootA, "go", s.pool.entries[poolKey{rootA, "go"}].proxy)
	// The session's workspace boundary guard refuses a file outside its pinned
	// workspace, and this session pins none. Lift it so the lookup, the thing under
	// test, is what decides the answer; the guard has its own tests.
	s.sessionProxy.setBoundaryGuard(func(context.Context, string) error { return nil })

	tool, ok := srv.Lookup("call_hierarchy")
	if !ok {
		t.Fatal("call_hierarchy is not registered")
	}
	probe, ok := tool.(capabilitiesProbe)
	if !ok {
		t.Fatalf("the registered call_hierarchy (%T) has no CapabilitiesFor to probe", tool)
	}

	ctx := context.Background()
	if got := probe.CapabilitiesFor(ctx, "file://"+filepath.Join(rootA, "main.go")); got != declaring {
		t.Errorf("a file in the primary's project: capabilities = %p, want the primary's %p", got, declaring)
	}
	// The distinguishing case: the other project's server declares nothing, though
	// the primary declares call hierarchy. A tool wired to its client alone would
	// answer with the primary's here.
	if got := probe.CapabilitiesFor(ctx, "file://"+filepath.Join(rootB, "main.go")); got != silent {
		t.Errorf("a file in the other project: capabilities = %p, want that server's %p (the primary's is %p)", got, silent, declaring)
	}
}
