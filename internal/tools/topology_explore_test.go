package tools_test

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/plumbkit/plumb/internal/config"
	"github.com/plumbkit/plumb/internal/tools"
	"github.com/plumbkit/plumb/internal/topology"
	goext "github.com/plumbkit/plumb/internal/topology/extractors/golang"
)

const exploreFixtureGo = `package demo

// Greeter greets people.
type Greeter struct {}

// Greet prints a greeting.
func (g *Greeter) Greet() string {
	return "hello"
}

// Farewell prints goodbye.
func (g *Greeter) Farewell() string {
	return "bye"
}
`

// waitIndexBuilt waits for the store's first full pass to finish (or fail), so
// an answer carries no INCOMPLETE INDEX notice: a test that sizes a byte
// budget from one answer, or checks an answer's length or first line, would
// otherwise race the build that the notice describes (#733).
func waitIndexBuilt(t *testing.T, s *topology.Store) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		if h := s.Health(); h.Built || h.Failing {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("the index's first pass did not finish within 30s; health = %+v", s.Health())
}

func openExploreFixture(t *testing.T) (*tools.TopologyExplore, *topology.Store) {
	t.Helper()
	return openExploreFixtureSource(t, exploreFixtureGo)
}

func openExploreFixtureSource(t *testing.T, src string) (*tools.TopologyExplore, *topology.Store) {
	t.Helper()
	ws := t.TempDir()
	if err := os.WriteFile(filepath.Join(ws, "greeter.go"), []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	store, err := topology.Open(ws, config.TopologyConfig{MaxFileSizeBytes: 512 * 1024},
		[]topology.Extractor{goext.New()})
	if err != nil {
		t.Fatalf("topology.Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	waitIndexBuilt(t, store)

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		nodes, _ := store.ResolveNodes(context.Background(), "Greeter", topology.NodeHint{})
		if len(nodes) >= 1 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}

	tool := tools.NewTopologyExplore(func(context.Context) *topology.Store { return store })
	return tool, store
}

// TestTopologyExplore_ReceiverSelectorNormalisation verifies that method queries
// using dotted, pointer-decorated, or slashed forms resolve the same declaration.
func TestTopologyExplore_ReceiverSelectorNormalisation(t *testing.T) {
	tool, _ := openExploreFixture(t)

	queries := []string{
		"Greeter.Greet",
		"(*Greeter).Greet",
		"(Greeter).Greet",
		"*Greeter.Greet",
		"Greeter/Greet",
	}

	for _, q := range queries {
		raw, _ := json.Marshal(map[string]any{"name": q})
		out, err := tool.Execute(context.Background(), raw)
		if err != nil {
			t.Fatalf("Execute(%q) error: %v", q, err)
		}
		if !strings.Contains(out, `topology explore: method "Greet"`) {
			t.Errorf("Execute(%q) did not resolve Greet method:\n%s", q, out)
		}
	}
}

// TestTopologyExplore_TypeQueryShowsMembers verifies that exploring a type
// node outputs an explicit members section with actionable method selectors.
func TestTopologyExplore_TypeQueryShowsMembers(t *testing.T) {
	tool, _ := openExploreFixture(t)

	raw, _ := json.Marshal(map[string]any{"name": "Greeter"})
	out, err := tool.Execute(context.Background(), raw)
	if err != nil {
		t.Fatalf("Execute(Greeter): %v", err)
	}

	if !strings.Contains(out, "members (2):") {
		t.Errorf("expected members (2) section in type output:\n%s", out)
	}
	if !strings.Contains(out, "method (*Greeter).Greet") || !strings.Contains(out, "method (*Greeter).Farewell") {
		t.Errorf("expected Greeter methods in members section:\n%s", out)
	}
}

// TestTopologyExplore_SourceModes verifies that docstrings mode (and snippets/full aliases)
// include doc comments while signatures mode only includes signature.
func TestTopologyExplore_SourceModes(t *testing.T) {
	tool, _ := openExploreFixture(t)

	// docstrings mode
	raw, _ := json.Marshal(map[string]any{"name": "Greeter.Greet", "include_source": "docstrings"})
	out, err := tool.Execute(context.Background(), raw)
	if err != nil {
		t.Fatalf("Execute docstrings: %v", err)
	}
	if !strings.Contains(out, "doc:  Greet prints a greeting.") {
		t.Errorf("expected docstring line in docstrings mode:\n%s", out)
	}

	// full mode alias
	rawFull, _ := json.Marshal(map[string]any{"name": "Greeter.Greet", "include_source": "full"})
	outFull, err := tool.Execute(context.Background(), rawFull)
	if err != nil {
		t.Fatalf("Execute full: %v", err)
	}
	if !strings.Contains(outFull, "doc:  Greet prints a greeting.") {
		t.Errorf("expected docstring line in full alias mode:\n%s", outFull)
	}

	// signatures mode (default)
	rawSig, _ := json.Marshal(map[string]any{"name": "Greeter.Greet", "include_source": "signatures"})
	outSig, err := tool.Execute(context.Background(), rawSig)
	if err != nil {
		t.Fatalf("Execute signatures: %v", err)
	}
	if strings.Contains(outSig, "doc:") {
		t.Errorf("signatures mode should not include doc line:\n%s", outSig)
	}
}

// TestTopologyExplore_UnmatchedHintFailsHonestly verifies that a path/kind hint
// that excludes all candidates produces an honest error with retry guidance rather
// than silently selecting an unrelated file.
func TestTopologyExplore_UnmatchedHintFailsHonestly(t *testing.T) {
	tool, _ := openExploreFixture(t)

	raw, _ := json.Marshal(map[string]any{"name": "Greet", "path": "nonexistent.go"})
	_, err := tool.Execute(context.Background(), raw)
	if err == nil {
		t.Fatal("expected error when path hint excludes all candidates, got nil")
	}
	if !strings.Contains(err.Error(), "not found matching hint") || !strings.Contains(err.Error(), "Retry with") {
		t.Errorf("unexpected error format: %v", err)
	}
}

// TestTopologyExplore_MembersBudgetHonoured verifies that writeMembersSection
// bounds output and sets Truncated banner when max_bytes is reached.
func TestTopologyExplore_MembersBudgetHonoured(t *testing.T) {
	tool, _ := openExploreFixture(t)

	raw, _ := json.Marshal(map[string]any{"name": "Greeter", "max_bytes": 100})
	out, err := tool.Execute(context.Background(), raw)
	if err != nil {
		t.Fatalf("Execute(Greeter): %v", err)
	}

	if !strings.Contains(out, "[truncated: max_nodes or max_bytes reached") {
		t.Errorf("expected truncation notice under tight max_bytes:\n%s", out)
	}
	if !strings.Contains(out, "members (2): none listed, max_bytes reached") {
		t.Errorf("members cut before the header must still be counted:\n%s", out)
	}
}

// TestTopologyExplore_MembersCutMidListDisclosesOmitted pins the partial cut:
// a budget that fits exactly one member line must say how many were omitted,
// not leave a "members (2):" header over a one-line list.
func TestTopologyExplore_MembersCutMidListDisclosesOmitted(t *testing.T) {
	tool, _ := openExploreFixture(t)

	raw, _ := json.Marshal(map[string]any{"name": "Greeter"})
	full, err := tool.Execute(context.Background(), raw)
	if err != nil {
		t.Fatalf("Execute(Greeter): %v", err)
	}
	head := strings.Index(full, "members (2):\n")
	if head < 0 {
		t.Fatalf("no members section in untruncated output:\n%s", full)
	}
	firstEnd := head + len("members (2):\n")
	firstEnd += strings.Index(full[firstEnd:], "\n") + 1

	raw, _ = json.Marshal(map[string]any{"name": "Greeter", "max_bytes": firstEnd})
	out, err := tool.Execute(context.Background(), raw)
	if err != nil {
		t.Fatalf("Execute(Greeter, max_bytes=%d): %v", firstEnd, err)
	}
	if !strings.Contains(out, "members (2):") || !strings.Contains(out, "… 1 more member(s) omitted, max_bytes reached") {
		t.Errorf("expected both members counted and one disclosed as omitted at max_bytes=%d:\n%s", firstEnd, out)
	}
	if !strings.Contains(out, "[truncated: max_nodes or max_bytes reached") {
		t.Errorf("expected truncation notice:\n%s", out)
	}
}

// TestTopologyExplore_MembersBeyondListCapDisclosed pins the per-type listing
// cap at its boundary: a type with exactly topology.MemberListCap members is
// complete and says nothing more, while one past it must say more exist
// rather than present the first page as the whole set.
func TestTopologyExplore_MembersBeyondListCapDisclosed(t *testing.T) {
	for _, tc := range []struct {
		methods int
		want    string
		capped  bool
	}{
		{topology.MemberListCap, fmt.Sprintf("members (%d):", topology.MemberListCap), false},
		{topology.MemberListCap + 1, fmt.Sprintf("members (%d+):", topology.MemberListCap), true},
	} {
		t.Run(strconv.Itoa(tc.methods), func(t *testing.T) {
			var src strings.Builder
			src.WriteString("package demo\n\n// Greeter greets people.\ntype Greeter struct{}\n")
			for i := range tc.methods {
				fmt.Fprintf(&src, "\nfunc (g *Greeter) M%d() {}\n", i)
			}
			tool, _ := openExploreFixtureSource(t, src.String())

			raw, _ := json.Marshal(map[string]any{"name": "Greeter", "kind": "type", "max_bytes": 100000})
			out, err := tool.Execute(context.Background(), raw)
			if err != nil {
				t.Fatalf("Execute(Greeter): %v", err)
			}
			if !strings.Contains(out, tc.want) {
				t.Errorf("expected %q:\n%s", tc.want, out)
			}
			if got := strings.Contains(out, "more members exist beyond the first"); got != tc.capped {
				t.Errorf("beyond-the-cap notice present = %v, want %v:\n%s", got, tc.capped, out)
			}
			if strings.Contains(out, "omitted, max_bytes reached") {
				t.Errorf("the listing cap is not a byte cut and must not be reported as one:\n%s", out)
			}
		})
	}
}
