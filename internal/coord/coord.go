// Package coord maps a file write to the functions and types it touches, so
// agents that share a file can be told whether their changes meet.
//
// A symbol is named by its `path#Qualified` selector; `path#` is file scope:
// every line outside all symbols (package clause, imports, the gaps between
// declarations, and doc comments, which declaration spans leave out).
//
// A changed line belongs to the innermost symbol whose span holds it. An
// enclosing type is therefore touched only by its own lines, never by a change
// inside one of its members; a change that replaces the whole type covers both
// and names both. Constants, variables and fields declared inside a function are
// part of the function, so two edits to one body never look unrelated.
//
// Spans come from the topology index and are used only while the index describes
// exactly the bytes being mapped. Otherwise the answer degrades to line ranges
// and says why: a stale span would name the wrong function with confidence.
//
// Concurrency: the package holds no state; every function is safe for
// concurrent use when its Index is.
package coord

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"slices"
	"strings"

	"github.com/plumbkit/plumb/internal/textdiff"
	"github.com/plumbkit/plumb/internal/topology"
)

// Index is what the mapper needs of the symbol index; *topology.Store satisfies
// it. A caller with no store must pass a nil Index, not a nil *Store.
type Index interface {
	IndexedContentHash(ctx context.Context, path string) (hash string, ok bool, err error)
	SymbolsInFile(ctx context.Context, path string) ([]topology.Node, error)
}

// Reason says why a Result has line ranges and no symbols.
type Reason string

const (
	// IndexBehind: the index describes other bytes than the pre-write ones.
	IndexBehind Reason = "index behind"
	// NoIndex: there is no index, the file is not in it, or it holds no symbol
	// for the file (an unsupported language, or a file with no declarations).
	NoIndex Reason = "no symbol index"
)

// LineRange is a run of 1-based pre-write lines. An insertion replaces no line
// and has End == Start-1: it sits before line Start.
type LineRange struct{ Start, End int }

// Result is what one change to one file touched.
type Result struct {
	// Path is the path as the caller gave it; selectors begin with it.
	Path string
	// PreSHA is the SHA-256 (hex) of the pre-write bytes, which Ranges number.
	PreSHA string
	// Selectors are the touched symbols in the order first met, including Path+"#"
	// for file scope. Empty when Degraded is set.
	Selectors []string
	// Ranges are the changed pre-write lines, set whether or not symbols are.
	Ranges []LineRange
	// Degraded is "" for a symbol-level answer.
	Degraded Reason
}

// FileScope is the selector for lines of path outside every symbol.
func FileScope(path string) string { return path + "#" }

// Symbols returns the qualified names of the touched symbols, file scope left
// out.
func (r Result) Symbols() []string {
	var out []string
	for _, s := range r.Selectors {
		if name := strings.TrimPrefix(s, FileScope(r.Path)); name != "" {
			out = append(out, name)
		}
	}
	return out
}

// Map reports what changing path from pre to post touches. path is relative to
// the index's workspace.
func Map(ctx context.Context, idx Index, path string, pre, post []byte) Result {
	return mapEdits(ctx, idx, path, pre, textdiff.Edits(textdiff.ComputeExact(string(pre), string(post))))
}

// MapDiff is Map for a caller holding a unified diff of the change. A diff whose
// context or removed lines are not those of pre is an error: its line numbers
// would describe other bytes.
func MapDiff(ctx context.Context, idx Index, path string, pre []byte, unified string) (Result, error) {
	edits, err := diffEdits(textdiff.SplitLines(string(pre)), unified)
	if err != nil {
		return Result{}, err
	}
	return mapEdits(ctx, idx, path, pre, edits), nil
}

func mapEdits(ctx context.Context, idx Index, path string, pre []byte, edits []textdiff.Edit) Result {
	sum := sha256.Sum256(pre)
	res := Result{Path: path, PreSHA: hex.EncodeToString(sum[:])}
	spans, why := symbolSpans(ctx, idx, path, res.PreSHA)
	res.Degraded = why
	lines := textdiff.SplitLines(string(pre))
	for _, b := range edits {
		// With no spans every placement costs the same, so an edit stays put.
		b = settle(b, lines, spans)
		res.Ranges = append(res.Ranges, lineRange(b))
		if why == "" {
			res.Selectors = appendSelectors(res.Selectors, path, spans.touched(b))
		}
	}
	return res
}

// appendSelectors adds the selectors for the named symbols of path, "" meaning
// file scope.
func appendSelectors(out []string, path string, names []string) []string {
	for _, n := range names {
		if s := FileScope(path) + n; !slices.Contains(out, s) {
			out = append(out, s)
		}
	}
	return out
}

// symbolSpans returns the file's symbols if the index describes the bytes that
// hash to preSHA, both before and after the read: the indexer may replace the
// rows in between.
func symbolSpans(ctx context.Context, idx Index, path, preSHA string) (spanSet, Reason) {
	if idx == nil {
		return nil, NoIndex
	}
	current := func() Reason {
		hash, ok, err := idx.IndexedContentHash(ctx, path)
		switch {
		case err != nil || !ok:
			return NoIndex
		case hash != preSHA:
			return IndexBehind
		}
		return ""
	}
	if why := current(); why != "" {
		return nil, why
	}
	nodes, err := idx.SymbolsInFile(ctx, path)
	if err != nil {
		return nil, NoIndex
	}
	if why := current(); why != "" {
		return nil, why
	}
	spans := newSpanSet(nodes)
	if len(spans) == 0 {
		return nil, NoIndex
	}
	return spans, ""
}

// spanSet is the symbols of one file that a changed line can belong to.
type spanSet []topology.Node

func newSpanSet(nodes []topology.Node) spanSet {
	var funcs, out spanSet
	for _, n := range nodes {
		switch n.Kind {
		case topology.KindFunction, topology.KindMethod, topology.KindTest:
			funcs = append(funcs, n)
		}
	}
	for _, n := range nodes {
		switch n.Kind {
		case topology.KindFile, topology.KindPackage, topology.KindImport:
			continue
		case topology.KindConstant, topology.KindVariable, topology.KindField:
			if slices.ContainsFunc(funcs, func(f topology.Node) bool {
				return f.StartLine <= n.StartLine && n.EndLine <= f.EndLine
			}) {
				continue
			}
		}
		if n.StartLine > 0 && n.EndLine >= n.StartLine {
			out = append(out, n)
		}
	}
	return out
}

// innermost names the smallest symbols holding every line from first to last,
// or "" (file scope) when none does. Symbols of equal size share the lines
// (`var a, b = 1, 2`), so all are named.
func (s spanSet) innermost(first, last int) []string {
	var names []string
	best := -1
	for _, n := range s {
		if n.StartLine > first || n.EndLine < last {
			continue
		}
		size := n.EndLine - n.StartLine
		switch {
		case best < 0 || size < best:
			best, names = size, names[:0]
		case size > best:
			continue
		}
		names = append(names, cmp.Or(n.Qualified, n.Name))
	}
	if names == nil {
		return []string{""}
	}
	return names
}

// touched names what one edit changes. An insertion belongs to a symbol only
// when the lines on both sides of it do.
func (s spanSet) touched(b textdiff.Edit) []string {
	if b.Del == 0 {
		return s.innermost(b.At, b.At+1)
	}
	var names []string
	for line := b.At + 1; line <= b.End(); line++ {
		for _, n := range s.innermost(line, line) {
			if !slices.Contains(names, n) {
				names = append(names, n)
			}
		}
	}
	return names
}
