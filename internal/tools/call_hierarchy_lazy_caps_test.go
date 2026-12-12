package tools_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/plumbkit/plumb/internal/config"
	"github.com/plumbkit/plumb/internal/lsp/protocol"
	"github.com/plumbkit/plumb/internal/tools"
	"github.com/plumbkit/plumb/internal/topology"
	goext "github.com/plumbkit/plumb/internal/topology/extractors/golang"
)

// newTypeStore indexes one Go file holding a type, so call_hierarchy on it takes
// the topology path that answers "is a type" and prints no capability banner.
func newTypeStore(t *testing.T) (store *topology.Store, uri string) {
	t.Helper()
	ws := t.TempDir()
	path := filepath.Join(ws, "demo.go")
	if err := os.WriteFile(path, []byte("package demo\n\ntype Widget struct{ n int }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	store, err := topology.Open(ws, config.TopologyConfig{MaxFileSizeBytes: 512 * 1024}, []topology.Extractor{goext.New()})
	if err != nil {
		t.Fatalf("topology.Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	uri = "file://" + path
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if nodes, _ := store.SymbolsInFile(context.Background(), uri); len(nodes) > 0 {
			return store, uri
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("topology did not index demo.go within 5s")
	return nil, ""
}

// The per-file capability lookup is not free: on the daemon's routing proxy it
// can start the server that owns the file, and respawn one whose first start
// failed, waiting up to the start grace for it. So it must be asked only where
// the answer is printed. Most routes through call_hierarchy print nothing (a
// failed request, a position that missed, a type) and used to ask anyway, first
// and eagerly, so a failing server was respawned by a question whose answer was
// thrown away.
func TestCallHierarchy_CapabilitiesAreAskedOnlyWhereTheyArePrinted(t *testing.T) {
	graph, graphURI := newCallGraphStore(t)
	typeStore, typeURI := newTypeStore(t)

	for _, tt := range []struct {
		name    string
		lsp     *mockLSP
		store   *topology.Store
		uri     string
		line    int
		asked   int    // how many times the lookup must run
		wantOut string // a fragment of the answer, "" when it must fail
	}{
		// Nothing printed: the lookup must not run.
		{name: "a failed request with no reconstruction to label", lsp: &mockLSP{err: errors.New("connection reset")}, uri: graphURI, line: 4, asked: 0},
		{name: "a position that missed every symbol", lsp: &mockLSP{err: errors.New("no identifier found")}, uri: graphURI, line: 4, asked: 0},
		{name: "a type, which has no hierarchy", lsp: &mockLSP{}, store: typeStore, uri: typeURI, line: 2, asked: 0, wantOut: "is a type"},
		{name: "a type, though the request failed", lsp: &mockLSP{err: errors.New("connection reset")}, store: typeStore, uri: typeURI, line: 2, asked: 0, wantOut: "is a type"},
		// The controls: each prints a capability claim, so the lookup runs, once.
		// Without them a lookup that never ran at all would pass the cases above.
		{name: "control: a reconstruction prints the cause", lsp: &mockLSP{}, store: graph, uri: graphURI, line: 4, asked: 1, wantOut: "reconstructed"},
		{name: "control: a failed request reconstructed", lsp: &mockLSP{err: errors.New("connection reset")}, store: graph, uri: graphURI, line: 4, asked: 1, wantOut: "reconstructed"},
		{name: "control: an empty answer prints the cause", lsp: &mockLSP{}, uri: graphURI, line: 4, asked: 1, wantOut: "No call hierarchy item found"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			asked := 0
			tool := tools.NewCallHierarchy(tt.lsp, 0).WithCapabilities(func(context.Context, string) *protocol.ServerCapabilities {
				asked++
				return fixtureCaps(t, goplsFixture)
			})
			if tt.store != nil {
				tool = tool.WithTopologyFallback(func(context.Context) *topology.Store { return tt.store })
			}
			args, _ := json.Marshal(map[string]any{"uri": tt.uri, "line": tt.line, "character": 5, "direction": "both"})
			out, err := tool.Execute(context.Background(), args)
			if tt.wantOut == "" && err == nil {
				t.Fatalf("expected the request to fail, got:\n%s", out)
			}
			if tt.wantOut != "" {
				if err != nil {
					t.Fatalf("Execute: %v", err)
				}
				if !strings.Contains(out, tt.wantOut) {
					t.Errorf("answer lacks %q:\n%s", tt.wantOut, out)
				}
			}
			if asked != tt.asked {
				t.Errorf("the capability lookup ran %d times, want %d", asked, tt.asked)
			}
		})
	}
}
