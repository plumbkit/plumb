package treesitter

import (
	"context"
	"strings"

	"github.com/plumbkit/plumb/internal/topology"
)

// extractMasked parses src as written and, when a mask changes it, with the
// annotation macros the grammar cannot place blanked (maskBareMacroLines,
// maskTrailingAttributes). Recovery is not monotone: over Apple's headers the
// masked parse recovered many files and lost symbols in a few, and the plain
// parse is no better at ordering them, so neither is picked. The masked walk
// is kept whole and the plain walk adds the declarations it alone found
// (mergeWalks). Only a file a mask touched pays for the second parse.
func (e *ObjCExtractor) extractMasked(ctx context.Context, relPath string, src []byte) ([]topology.Node, []topology.Edge, error) {
	masked := maskTrailingAttributes(maskBareMacroLines(src))
	if len(src) == 0 || &masked[0] == &src[0] {
		return e.extract(ctx, relPath, src)
	}
	nodes, edges, err := e.extract(ctx, relPath, masked)
	plainNodes, plainEdges, plainErr := e.extract(ctx, relPath, src)
	if err != nil {
		return plainNodes, plainEdges, plainErr
	}
	if plainErr != nil {
		return nodes, edges, nil
	}
	nodes, edges = mergeWalks(nodes, edges, plainNodes, plainEdges, maskedWords(src, masked))
	return nodes, edges, nil
}

// mergeWalks returns the primary walk with the declarations only the other
// walk found, and the edges that reach them. A declaration counts as found by
// both when its kind and qualified name occur in each, as many times as in
// the walk with fewer.
//
// Only a declaration the grammar reads reliably is taken from the other walk:
// a class, type, method or import, and a property or ivar of a class that
// walk holds. A free variable, constant or function is not: the unmasked
// parse reads an annotation macro as one, and a name in macros (the
// identifiers a mask blanked) or with a macro's shape is that misreading.
func mergeWalks(primary []topology.Node, primaryEdges []topology.Edge, other []topology.Node, otherEdges []topology.Edge, macros map[string]bool) ([]topology.Node, []topology.Edge) {
	unmatched := make(map[string][]int64, len(primary))
	owners := map[string]bool{}
	for i, n := range primary {
		unmatched[walkKey(n)] = append(unmatched[walkKey(n)], int64(i))
		if isOwner(n) {
			owners[n.Qualified] = true
		}
	}
	for _, n := range other {
		if isOwner(n) {
			owners[n.Qualified] = true
		}
	}
	merged := primary
	mapped := make([]int64, len(other)) // index in merged, or -1
	added := map[int64]bool{}
	for i, n := range other {
		k := walkKey(n)
		switch {
		case len(unmatched[k]) > 0:
			mapped[i], unmatched[k] = unmatched[k][0], unmatched[k][1:]
		case recoverable(n, owners, macros):
			mapped[i] = int64(len(merged))
			added[mapped[i]] = true
			merged = append(merged, n)
		default:
			mapped[i] = -1
		}
	}
	edges := primaryEdges
	for _, ed := range otherEdges {
		from, to := mapped[ed.FromID], mapped[ed.ToID]
		if from >= 0 && to >= 0 && (added[from] || added[to]) {
			ed.FromID, ed.ToID = from, to
			edges = append(edges, ed)
		}
	}
	return merged, edges
}

func walkKey(n topology.Node) string { return string(n.Kind) + "|" + n.Qualified }

func isOwner(n topology.Node) bool {
	return n.Kind == topology.KindClass || n.Kind == topology.KindType
}

// recoverable reports whether n, found by one walk only, is taken into the
// merge (see mergeWalks).
func recoverable(n topology.Node, owners, macros map[string]bool) bool {
	if macros[n.Name] || misreadMacro(n) {
		return false
	}
	switch n.Kind {
	case topology.KindClass, topology.KindType, topology.KindMethod, topology.KindTest, topology.KindImport:
		return true
	case topology.KindConstant, topology.KindVariable:
		return owners[ownerOf(n.Qualified)]
	}
	return false
}

// ownerOf is the class or protocol a member's qualified name is under:
// everything before its first `.`.
func ownerOf(qualified string) string {
	if i := strings.IndexByte(qualified, '.'); i >= 0 {
		return qualified[:i]
	}
	return ""
}
