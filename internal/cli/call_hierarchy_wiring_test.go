package cli

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/plumbkit/plumb/internal/lsp/lsptest"
	"github.com/plumbkit/plumb/internal/lsp/protocol"
	"github.com/plumbkit/plumb/internal/lsppool"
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
	rootA, rootB := twoProjects(t)
	declaring := &protocol.ServerCapabilities{CallHierarchyProvider: &protocol.BoolOrOptions{Enabled: true}}
	silent := &protocol.ServerCapabilities{}
	a := addServer(s.pool, rootA, "go", &lsptest.Client{Caps: declaring})
	addServer(s.pool, rootB, "go", &lsptest.Client{Caps: silent})
	s.sessionProxy.SetPrimary(rootA, "go", a.Client)
	// The session's workspace boundary guard refuses a file outside its pinned
	// workspace, and this session pins none. Lift it so the lookup, the thing under
	// test, is what decides the answer; the guard has its own tests.
	s.sessionProxy.SetBoundaryGuard(func(context.Context, string) error { return nil })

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

// The same, for what the server reports it is doing. The registered tool must ask
// the progress of the server that owns the file it was queried about: a monorepo's
// second server is not still indexing because the first one is, and a banner that
// said so would send the caller to re-run a query that has already finished. Both
// servers declare call hierarchy and resolve no item, so the progress is the only
// thing that tells the two answers apart.
func TestCallHierarchyWiring_AsksTheProgressOfTheServerOwningTheFile(t *testing.T) {
	s, srv := buildTestConnSession(t)
	rootA, rootB := twoProjects(t)
	declaring := &protocol.ServerCapabilities{CallHierarchyProvider: &protocol.BoolOrOptions{Enabled: true}}
	a := s.pool.AddFakeServer(rootA, "go", lsppool.FakeServer{
		Client:   &lsptest.Client{Caps: declaring},
		Progress: []json.RawMessage{json.RawMessage(`{"token":"a","value":{"kind":"begin","title":"Indexing"}}`)},
	})
	addServer(s.pool, rootB, "go", &lsptest.Client{Caps: declaring})
	s.sessionProxy.SetPrimary(rootA, "go", a.Client)
	s.sessionProxy.SetBoundaryGuard(func(context.Context, string) error { return nil })

	tool, ok := srv.Lookup("call_hierarchy")
	if !ok {
		t.Fatal("call_hierarchy is not registered")
	}
	ask := func(root string) string {
		t.Helper()
		args, err := json.Marshal(map[string]any{"uri": "file://" + filepath.Join(root, "main.go"), "line": 0, "character": 0})
		if err != nil {
			t.Fatal(err)
		}
		out, err := tool.Execute(context.Background(), args)
		if err != nil {
			t.Fatalf("Execute: %v", err)
		}
		return out
	}

	if out := ask(rootA); !strings.Contains(out, "still indexing") || !strings.Contains(out, `"Indexing"`) {
		t.Errorf("a file in the project whose server reports Indexing: want it named as still indexing, got:\n%s", out)
	}
	if out := ask(rootB); strings.Contains(out, "still indexing") || !strings.Contains(out, "has not finished indexing") {
		t.Errorf("a file in the other project, whose server reports nothing: want the plain caveat and no indexing claim, got:\n%s", out)
	}
}
