package tools_test

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/plumbkit/plumb/internal/lsp/protocol"
	"github.com/plumbkit/plumb/internal/tools"
)

// A precise query came back as 516 fuzzy matches and 65 KB. The list is capped
// at 50, the exact-name match leads even when the server ranked it lower, and
// the left-out count is stated.
func TestWorkspaceSymbols_ExactFirstAndCapped(t *testing.T) {
	syms := make([]protocol.SymbolInformation, 0, 121)
	for i := range 120 {
		syms = append(syms, protocol.SymbolInformation{
			Name: fmt.Sprintf("pkg.fuzzyEntry%d", i), Kind: protocol.SKFunction,
			Location: protocol.Location{URI: "file:///w/f.go"},
		})
	}
	// The exact match arrives last, past the cap, under a qualified name.
	syms = append(syms, protocol.SymbolInformation{
		Name: "workspacePool.hibernateEntry", Kind: protocol.SKMethod,
		Location: protocol.Location{URI: "file:///w/pool.go"},
	})
	tool := tools.NewWorkspaceSymbols(&mockLSP{wsSymbols: syms}, nil, 0, 0, nil)
	args, _ := json.Marshal(map[string]any{"query": "hibernateEntry"})
	out, err := tool.Execute(context.Background(), args)
	if err != nil {
		t.Fatal(err)
	}
	// The cut leads: the notice is the first line, then the header and the list.
	if first, _, _ := strings.Cut(out, "\n"); !strings.HasPrefix(first, "\u26a0 TRUNCATED \u2014 50 of 121 symbols shown") {
		t.Errorf("the first line must be the cut notice: %q", first)
	}
	_, listing, _ := strings.Cut(out, "\n\n")
	lines := strings.Split(listing, "\n")
	if !strings.Contains(lines[0], "Found 121 symbol(s)") || !strings.Contains(lines[0], "1 named exactly") {
		t.Errorf("header: %q", lines[0])
	}
	if !strings.HasPrefix(lines[2], "- workspacePool.hibernateEntry ") {
		t.Errorf("the exact match does not lead: %q", lines[2])
	}
	if n := strings.Count(out, "\n- "); n != 50 {
		t.Errorf("listed %d symbols, want the cap of 50", n)
	}
	if !strings.Contains(out, "71 more fuzzy match(es) not listed") {
		t.Errorf("the left-out count is missing:\n%s", out[len(out)-200:])
	}
}

// Under the cap nothing is dropped and no note is added: the control half.
func TestWorkspaceSymbols_UnderTheCapListsEverything(t *testing.T) {
	syms := []protocol.SymbolInformation{
		{Name: "Alpha", Kind: protocol.SKFunction, Location: protocol.Location{URI: "file:///w/a.go"}},
		{Name: "AlphaBeta", Kind: protocol.SKFunction, Location: protocol.Location{URI: "file:///w/b.go"}},
	}
	tool := tools.NewWorkspaceSymbols(&mockLSP{wsSymbols: syms}, nil, 0, 0, nil)
	args, _ := json.Marshal(map[string]any{"query": "Alph"})
	out, err := tool.Execute(context.Background(), args)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(out, "\n- ") != 2 || strings.Contains(out, "not listed") || strings.Contains(out, "named exactly") || strings.Contains(out, "TRUNCATED") {
		t.Errorf("under the cap:\n%s", out)
	}
}
