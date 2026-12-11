package tools_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/plumbkit/plumb/internal/lsp/protocol"
	"github.com/plumbkit/plumb/internal/tools"
	"github.com/plumbkit/plumb/internal/topology"
)

// The cause that call_hierarchy gives for a missing hierarchy item must follow
// what the language server DECLARED in its initialize result. These tests drive
// the real tool with the initialize results nine servers returned to plumb's
// handshake (see internal/lsp/protocol/initialize_fixtures_test.go for where the
// fixtures came from).
const initializeFixtureDir = "../lsp/protocol/testdata/initialize"

const (
	goplsFixture = "gopls-0.24.0.json"
	zlsFixture   = "zls-0.17.0.json"
)

// The phrases each banner state may and may not carry.
const (
	claimsNoOffer  = "does not offer call hierarchy"
	claimsNoSymbol = "no callable symbol"
	oldAbsentClaim = "provides no call hierarchy"
)

func fixtureCaps(t *testing.T, file string) *protocol.ServerCapabilities {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(initializeFixtureDir, file))
	if err != nil {
		t.Fatalf("reading fixture: %v", err)
	}
	var res protocol.InitializeResult
	if err := json.Unmarshal(data, &res); err != nil {
		t.Fatalf("%s: %v", file, err)
	}
	return &res.Capabilities
}

// declaresCallHierarchyRaw reads the fixture's callHierarchyProvider straight
// from the JSON, so the measurement below does not depend on the decoder and the
// helper it is checking.
func declaresCallHierarchyRaw(t *testing.T, file string) bool {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(initializeFixtureDir, file))
	if err != nil {
		t.Fatalf("reading fixture: %v", err)
	}
	var res struct {
		Capabilities map[string]json.RawMessage `json:"capabilities"`
	}
	if err := json.Unmarshal(data, &res); err != nil {
		t.Fatalf("%s: %v", file, err)
	}
	v, ok := res.Capabilities["callHierarchyProvider"]
	return ok && string(v) != "false" && string(v) != "null"
}

// askCallHierarchy asks the tool for the hierarchy at Mid (demo.go line 4) while
// the server resolves no item, with the call graph wired so the reconstruction
// runs, or without it so the empty answer is what comes back.
func askCallHierarchy(t *testing.T, caps *protocol.ServerCapabilities, store *topology.Store, uri string) string {
	t.Helper()
	tool := tools.NewCallHierarchy(&mockLSP{caps: caps}, 0)
	if store != nil {
		tool = tool.WithTopologyFallback(func(context.Context) *topology.Store { return store })
	}
	args, _ := json.Marshal(map[string]any{"uri": uri, "line": 4, "character": 5, "direction": "both"})
	out, err := tool.Execute(context.Background(), args)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	return out
}

func requireContains(t *testing.T, out string, wants ...string) {
	t.Helper()
	for _, w := range wants {
		if !strings.Contains(out, w) {
			t.Errorf("answer lacks %q:\n%s", w, out)
		}
	}
}

func requireAbsent(t *testing.T, out string, unwanted ...string) {
	t.Helper()
	for _, u := range unwanted {
		if strings.Contains(out, u) {
			t.Errorf("answer must not carry %q:\n%s", u, out)
		}
	}
}

// The three states of the banner: a server that declares no call hierarchy is
// said not to offer it; one that declares it but resolved no item found no
// callable symbol; one whose capabilities are not known makes no claim at all.
func TestCallHierarchyBanner_FollowsTheDeclaredCapability(t *testing.T) {
	store, uri := newCallGraphStore(t)
	zls, gopls := fixtureCaps(t, zlsFixture), fixtureCaps(t, goplsFixture)

	for _, tt := range []struct {
		name   string
		caps   *protocol.ServerCapabilities
		store  *topology.Store
		want   []string
		absent []string
	}{
		{
			name: "reconstructed, zls declares no call hierarchy", caps: zls, store: store,
			want:   []string{"reconstructed", claimsNoOffer, "(declared absent)", "Callers (incoming)", "Bottom"},
			absent: []string{claimsNoSymbol, oldAbsentClaim},
		},
		{
			name: "reconstructed, gopls declares it but resolved no item", caps: gopls, store: store,
			want:   []string{"reconstructed", "declares call hierarchy but found " + claimsNoSymbol, "Callers (incoming)", "Bottom"},
			absent: []string{claimsNoOffer, "declared absent", oldAbsentClaim},
		},
		{
			name: "reconstructed, capabilities not yet known", caps: nil, store: store,
			want:   []string{"reconstructed", "no call hierarchy item came back", "Bottom"},
			absent: []string{claimsNoOffer, "declared absent", claimsNoSymbol, oldAbsentClaim},
		},
		{
			name: "empty, zls declares no call hierarchy", caps: zls,
			want:   []string{"No call hierarchy item found", claimsNoOffer, "(declared absent)"},
			absent: []string{claimsNoSymbol, oldAbsentClaim},
		},
		{
			name: "empty, gopls declares it but resolved no item", caps: gopls,
			want:   []string{"No call hierarchy item found", "declares call hierarchy but found " + claimsNoSymbol},
			absent: []string{claimsNoOffer, "declared absent", oldAbsentClaim},
		},
		{
			name: "empty, capabilities not yet known", caps: nil,
			want:   []string{"No call hierarchy item found at the given position."},
			absent: []string{claimsNoOffer, "declared absent", claimsNoSymbol, oldAbsentClaim},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			out := askCallHierarchy(t, tt.caps, tt.store, uri)
			requireContains(t, out, tt.want...)
			requireAbsent(t, out, tt.absent...)
		})
	}
}

// The control for the test above, in both directions: take the fixture the claim
// came from and change only its callHierarchyProvider. If the banner follows
// anything but that field (the language, the file, a constant), one of these
// fails.
func TestCallHierarchyBanner_ControlFlippingTheProviderFlipsTheClaim(t *testing.T) {
	store, uri := newCallGraphStore(t)

	withoutProvider := fixtureCaps(t, goplsFixture)
	withoutProvider.CallHierarchyProvider = nil
	out := askCallHierarchy(t, withoutProvider, store, uri)
	requireContains(t, out, claimsNoOffer)
	requireAbsent(t, out, claimsNoSymbol)

	withProvider := fixtureCaps(t, zlsFixture)
	withProvider.CallHierarchyProvider = &protocol.BoolOrOptions{Enabled: true}
	out = askCallHierarchy(t, withProvider, store, uri)
	requireContains(t, out, claimsNoSymbol)
	requireAbsent(t, out, claimsNoOffer)
}

// Measurement. The old banner said "this language server provides no call
// hierarchy" whenever the server resolved no item, whatever the server had
// declared. Of the nine recorded servers, count how many an empty prepare is
// answered with a claim their own initialize result contradicts: a statement of
// absence for a server that declares call hierarchy, or a statement that it
// found no callable symbol for one that does not. The old banner scores 6 (go,
// python, rust, swift, kotlin, java); the contract is 0.
func TestCallHierarchyBanner_NoServerIsToldSomethingItsDeclarationContradicts(t *testing.T) {
	files, err := filepath.Glob(filepath.Join(initializeFixtureDir, "*.json"))
	if err != nil || len(files) != 9 {
		t.Fatalf("want the nine initialize fixtures, got %d (%v)", len(files), err)
	}
	store, uri := newCallGraphStore(t)

	contradicted, declared := 0, 0
	for _, f := range files {
		name := filepath.Base(f)
		caps := fixtureCaps(t, name)
		declares := declaresCallHierarchyRaw(t, name)
		if declares {
			declared++
		}
		bad := false
		for _, out := range []string{
			askCallHierarchy(t, caps, store, uri),
			askCallHierarchy(t, caps, nil, uri),
		} {
			absent := strings.Contains(out, claimsNoOffer) || strings.Contains(out, oldAbsentClaim)
			noSymbol := strings.Contains(out, claimsNoSymbol)
			if (declares && absent) || (!declares && noSymbol) {
				bad = true
			}
		}
		if bad {
			contradicted++
			t.Errorf("%s: the answer contradicts what the server declared (declares callHierarchyProvider: %v)", name, declares)
		}
	}
	t.Logf("servers whose declaration the empty-prepare answer contradicts: %d of %d (declaring call hierarchy: %d)",
		contradicted, len(files), declared)
	if declared != 6 {
		t.Errorf("the recorded matrix has 6 servers declaring call hierarchy, fixtures show %d", declared)
	}
}
