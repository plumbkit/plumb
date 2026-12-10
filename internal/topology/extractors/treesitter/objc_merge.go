package treesitter

import (
	"context"
	"strconv"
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
	nodes, edges = mergeWalks(nodes, edges, plainNodes, plainEdges, maskedWords(src, masked))
	return nodes, edges, nil
}

// mergeWalks returns the primary walk with the declarations only the other
// walk found, and the edges that reach them. A declaration counts as found by
// both when its kind and qualified name occur in each, as many times as in
// the walk with fewer.
//
// Only a declaration the grammar reads reliably is taken from the other walk:
// a class, type or import, and a method, property or ivar whose class or
// protocol that walk holds. A method qualified by its bare selector has lost
// its class there, so it is the primary's method under another name and is
// left; so is a selector with a macro in it, which is the macro read as one of
// its parts. A free variable, constant or function is not taken either: the
// unmasked parse reads an annotation macro as one, and a name in macros (the
// identifiers a mask blanked) or with a macro's shape is that misreading.
// A member on a line where the primary already holds one of its kind is the
// same declaration under another name (a property one walk calls a constant
// and the other a variable) and is left.
func mergeWalks(primary []topology.Node, primaryEdges []topology.Edge, other []topology.Node, otherEdges []topology.Edge, macros map[string]bool) ([]topology.Node, []topology.Edge) {
	unmatched := make(map[string][]int64, len(primary))
	slots := map[string]bool{}
	for i, n := range primary {
		unmatched[walkKey(n)] = append(unmatched[walkKey(n)], int64(i))
		if slot := memberSlot(n); slot != "" {
			slots[slot] = true
		}
	}
	owners := map[string]bool{}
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
		case recoverable(n, owners, macros) && !slots[memberSlot(n)]:
			mapped[i] = int64(len(merged))
			added[mapped[i]] = true
			if slot := memberSlot(n); slot != "" {
				slots[slot] = true
			}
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

// memberSlot names the place a member takes in a file: its line, for the
// methods, or the properties and ivars, that begin on it. It is "" for what
// is not a member, which has no slot to share.
func memberSlot(n topology.Node) string {
	switch n.Kind {
	case topology.KindMethod, topology.KindTest:
		return "m" + strconv.Itoa(n.StartLine)
	case topology.KindConstant, topology.KindVariable:
		return "v" + strconv.Itoa(n.StartLine)
	}
	return ""
}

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
	case topology.KindClass, topology.KindType, topology.KindImport:
		return true
	case topology.KindMethod, topology.KindTest:
		return owners[methodOwner(n.Qualified)] && !macroSelector(n.Name, macros)
	case topology.KindConstant, topology.KindVariable:
		return owners[ownerOf(n.Qualified)]
	}
	return false
}

// macroSelector reports whether a part of the selector is a macro, whether one
// the mask blanked or one with a macro's shape: `run:completion:NS_SWIFT_NAME:`
// is a method followed by its annotation, which the grammar read as a part.
func macroSelector(selector string, macros map[string]bool) bool {
	for _, part := range strings.Split(selector, ":") {
		if macros[part] || isMacroName([]byte(part)) {
			return true
		}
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

// methodOwner is the class or protocol of a method's qualified name,
// `Widget` in `-[Widget spin]`, and "" for a method qualified by its bare
// selector: the walk that read it did not find its class.
func methodOwner(qualified string) string {
	if len(qualified) < 4 || qualified[0] != '-' && qualified[0] != '+' || qualified[1] != '[' {
		return ""
	}
	if i := strings.IndexByte(qualified, ' '); i > 2 {
		return qualified[2:i]
	}
	return ""
}
