package tools

import (
	"context"
	"path"
	"strings"

	"github.com/plumbkit/plumb/internal/minchange"
	"github.com/plumbkit/plumb/internal/topology"
)

// maxCallerSites bounds the recorded call sites read to refine a single caller.
const maxCallerSites = 64

// singleCallerSites refines a symbol whose only caller in the index is the
// function caller: the call graph has one edge per calling function, so a
// helper called six times from one test reads as "one caller", and the
// caller's declaration line is not a call site (PLAN-567 finding 6). It counts
// the recorded calls to name inside caller.
//
// It returns 1 and the call's own line when there is exactly one, the number
// of calls when there are several (then the helper is no single-use
// abstraction), and 1 with the caller's declaration when none is recorded (a
// derived cross-file edge) or the read fails or is cut short. Calls are matched
// by bare name, so an unrelated method of the same name called from caller
// also counts: that only ever withholds a finding, never invents one.
func singleCallerSites(ctx context.Context, store *topology.Store, caller topology.Node, name string) (int, minchange.SymbolRef) {
	fallback := nodeToSymbolRef(caller)
	callee := name
	if i := strings.LastIndexByte(name, '.'); i >= 0 {
		callee = name[i+1:]
	}
	sites, truncated, err := store.CallSitesInDir(ctx, path.Dir(caller.Path), caller.Language, []string{callee}, maxCallerSites)
	if err != nil {
		return 1, fallback
	}
	var lines []int
	for _, s := range sites {
		if s.EnclosingID == caller.ID && s.Path == caller.Path {
			lines = append(lines, s.StartLine)
		}
	}
	switch {
	case len(lines) > 1:
		return len(lines), minchange.SymbolRef{}
	case len(lines) == 1 && !truncated:
		ref := fallback
		ref.Line = lines[0]
		return 1, ref
	default:
		return 1, fallback
	}
}
