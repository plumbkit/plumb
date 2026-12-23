package coord

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/plumbkit/plumb/internal/textdiff"
	"github.com/plumbkit/plumb/internal/topology"
)

// fakeIndex answers for one file. hashes, when longer than one, are handed out
// in turn, to model an indexer replacing rows mid-read.
type fakeIndex struct {
	hashes []string
	nodes  []topology.Node
	err    error
}

func (f *fakeIndex) IndexedContentHash(context.Context, string) (string, bool, error) {
	if len(f.hashes) == 0 {
		return "", false, f.err
	}
	h := f.hashes[0]
	if len(f.hashes) > 1 {
		f.hashes = f.hashes[1:]
	}
	return h, true, f.err
}

func (f *fakeIndex) SymbolsInFile(context.Context, string) ([]topology.Node, error) {
	return f.nodes, nil
}

func hashOf(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

func node(kind topology.NodeKind, name string, first, last int) topology.Node {
	return topology.Node{Kind: kind, Name: name, Qualified: name, StartLine: first, EndLine: last}
}

const src = `package p
import "os"

func A() {
	x := 1
	_ = x
}

func B() {
}

type T struct {
	f int
	m func()
}
var c, d = 1, 2
`

func srcNodes() []topology.Node {
	return []topology.Node{
		node(topology.KindPackage, "p", 1, 16),
		node(topology.KindImport, "os", 2, 2),
		node(topology.KindFunction, "A", 4, 7),
		node(topology.KindVariable, "x", 5, 5), // a local: part of A
		node(topology.KindFunction, "B", 9, 10),
		node(topology.KindClass, "T", 12, 15),
		node(topology.KindMethod, "T.m", 14, 14),
		node(topology.KindVariable, "c", 16, 16),
		node(topology.KindVariable, "d", 16, 16),
	}
}

func srcIndex() *fakeIndex { return &fakeIndex{hashes: []string{hashOf(src)}, nodes: srcNodes()} }

// edit replaces lines [first,last] of src (1-based) with repl; last == first-1
// inserts before first.
func edit(first, last int, repl ...string) string {
	lines := textdiff.SplitLines(src)
	out := slices.Concat(lines[:first-1], repl, lines[last:])
	return strings.Join(out, "\n") + "\n"
}

func TestMapRules(t *testing.T) {
	newFunc := []string{"func N() {", "}", ""}
	cases := []struct {
		name   string
		post   string
		want   []string
		ranges []LineRange
	}{
		{"inside one function", edit(6, 6, "	_ = x + 1"), []string{"p.go#A"}, []LineRange{{6, 6}}},
		{"a local belongs to its function", edit(5, 5, "	x := 2"), []string{"p.go#A"}, []LineRange{{5, 5}}},
		{"outside every symbol is file scope", edit(2, 2, `import "io"`), []string{"p.go#"}, []LineRange{{2, 2}}},
		{"an import node is not a symbol", edit(2, 2), []string{"p.go#"}, []LineRange{{2, 2}}},
		{
			"spanning several maps to each", edit(6, 9, "	_ = 0", "}", "", "func B() { // y"),
			[]string{"p.go#A", "p.go#B"},
			[]LineRange{{6, 6}, {9, 9}},
		},
		{
			"one edit over two functions and the gaps", edit(7, 10, "z"),
			[]string{"p.go#A", "p.go#B", "p.go#"},
			[]LineRange{{7, 7}, {9, 11}},
		},
		{"insertion between functions", edit(9, 8, newFunc...), []string{"p.go#"}, []LineRange{{9, 8}}},
		{"insertion after a closing brace", edit(8, 7, "// c"), []string{"p.go#"}, []LineRange{{8, 7}}},
		{"insertion inside a function", edit(6, 5, "	y()"), []string{"p.go#A"}, []LineRange{{6, 5}}},
		{"innermost, not the enclosing type", edit(14, 14, "	m func(int)"), []string{"p.go#T.m"}, []LineRange{{14, 14}}},
		{"the type's own line", edit(13, 13, "	f string"), []string{"p.go#T"}, []LineRange{{13, 13}}},
		{"a whole-type change names members too", edit(12, 15, "type U int"), []string{"p.go#T", "p.go#T.m"}, []LineRange{{12, 15}}},
		{"insertion between members is the type", edit(14, 13, "	g int"), []string{"p.go#T"}, []LineRange{{14, 13}}},
		{"symbols sharing a line are all named", edit(16, 16, "var c, d = 3, 4"), []string{"p.go#c", "p.go#d"}, []LineRange{{16, 16}}},
		{"no change", src, nil, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := Map(context.Background(), srcIndex(), "p.go", []byte(src), []byte(tc.post))
			if got.Degraded != "" || !slices.Equal(got.Selectors, tc.want) || !slices.Equal(got.Ranges, tc.ranges) {
				t.Errorf("got %v %v %q, want %v %v", got.Selectors, got.Ranges, got.Degraded, tc.want, tc.ranges)
			}
			viaDiff, err := MapDiff(context.Background(), srcIndex(), "p.go", []byte(src), textdiff.Unified(src, tc.post))
			if err != nil || !slices.Equal(viaDiff.Selectors, tc.want) || !slices.Equal(viaDiff.Ranges, tc.ranges) {
				t.Errorf("MapDiff: got %v %v %v, want %v %v", viaDiff.Selectors, viaDiff.Ranges, err, tc.want, tc.ranges)
			}
		})
	}
}

// A line diff may place a new or removed function across the previous one's
// closing brace; the placement touching no existing symbol must win.
func TestMapSettlesAmbiguousBlocks(t *testing.T) {
	const two = "func A() {\n}\nfunc B() {\n}\n"
	const one = "func A() {\n}\n"
	for name, diff := range map[string]string{
		"added, read as inside A":       "@@ -2,1 +2,3 @@\n+}\n+func B() {\n }\n",
		"added, read as after A":        "@@ -1,2 +1,4 @@\n func A() {\n }\n+func B() {\n+}\n",
		"added, git header, no context": "diff --git a/p.go b/p.go\n--- a/p.go\n+++ b/p.go\n@@ -2,0 +3,2 @@\n+func B() {\n+}\n",
	} {
		t.Run(name, func(t *testing.T) {
			idx := &fakeIndex{hashes: []string{hashOf(one)}, nodes: []topology.Node{node(topology.KindFunction, "A", 1, 2)}}
			got, err := MapDiff(context.Background(), idx, "p.go", []byte(one), diff)
			if err != nil || !slices.Equal(got.Selectors, []string{"p.go#"}) {
				t.Errorf("got %v %v, want file scope", got.Selectors, err)
			}
		})
	}
	t.Run("added, read as inside B, clean one line up", func(t *testing.T) {
		const b = "x\nfunc B() {\n}\n"
		idx := &fakeIndex{hashes: []string{hashOf(b)}, nodes: []topology.Node{node(topology.KindFunction, "B", 2, 3)}}
		got, err := MapDiff(context.Background(), idx, "p.go", []byte(b), "@@ -1,3 +1,5 @@\n x\n func B() {\n+y\n+func B() {\n }\n")
		if err != nil || !slices.Equal(got.Selectors, []string{"p.go#"}) {
			t.Errorf("got %v %v, want file scope", got.Selectors, err)
		}
	})
	t.Run("removed, read as straddling A", func(t *testing.T) {
		idx := &fakeIndex{hashes: []string{hashOf(two)}, nodes: []topology.Node{
			node(topology.KindFunction, "A", 1, 2), node(topology.KindFunction, "B", 3, 4),
		}}
		got, err := MapDiff(context.Background(), idx, "p.go", []byte(two), "@@ -1,4 +1,2 @@\n func A() {\n-}\n-func B() {\n }\n")
		if err != nil || !slices.Equal(got.Selectors, []string{"p.go#B"}) {
			t.Errorf("got %v %v, want only B", got.Selectors, err)
		}
	})
}

func TestMapDiffForeignContent(t *testing.T) {
	diff := textdiff.Unified(src, edit(6, 6, "	_ = 2"))
	if _, err := MapDiff(context.Background(), srcIndex(), "p.go", []byte(src), diff); err != nil {
		t.Fatalf("control: the diff applies to its own base: %v", err)
	}
	for _, base := range []string{"", "other\n", edit(4, 4, "func Z() {")} {
		if _, err := MapDiff(context.Background(), srcIndex(), "p.go", []byte(base), diff); !errors.Is(err, errForeignDiff) {
			t.Errorf("base %.20q: err = %v, want errForeignDiff", base, err)
		}
	}
}

func TestMapDegrades(t *testing.T) {
	post := []byte(edit(6, 6, "	_ = 2"))
	right := hashOf(src)
	cases := []struct {
		name string
		idx  Index
		want Reason
	}{
		{"control: matching index", srcIndex(), ""},
		{"no index", nil, NoIndex},
		{"file not indexed", &fakeIndex{nodes: srcNodes()}, NoIndex},
		{"index error", &fakeIndex{hashes: []string{right}, nodes: srcNodes(), err: errors.New("boom")}, NoIndex},
		{"index of other bytes", &fakeIndex{hashes: []string{hashOf(string(post))}, nodes: srcNodes()}, IndexBehind},
		{"index replaced mid-read", &fakeIndex{hashes: []string{right, "x"}, nodes: srcNodes()}, IndexBehind},
		{"indexed without symbols", &fakeIndex{hashes: []string{right}}, NoIndex},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := Map(context.Background(), tc.idx, "p.go", []byte(src), post)
			if got.Degraded != tc.want || !slices.Equal(got.Ranges, []LineRange{{6, 6}}) || got.PreSHA != right {
				t.Errorf("got %q %v, want %q and line 6", got.Degraded, got.Ranges, tc.want)
			}
			if named := len(got.Selectors) > 0; named != (tc.want == "") {
				t.Errorf("selectors = %v with reason %q", got.Selectors, got.Degraded)
			}
		})
	}
}

func TestOverlap(t *testing.T) {
	sym := func(path, sha string, sels ...string) Result {
		return Result{Path: path, PreSHA: sha, Selectors: sels}
	}
	lines := func(sha string, r ...LineRange) Result {
		return Result{Path: "p", PreSHA: sha, Ranges: r, Degraded: IndexBehind}
	}
	cases := []struct {
		name string
		a, b Result
		want Verdict
	}{
		{"same symbol, across versions", sym("p", "1", "p#A", "p#B"), sym("p", "2", "p#B"), Same},
		{"different symbols", sym("p", "1", "p#A"), sym("p", "1", "p#B"), Disjoint},
		{"file scope never overlaps", sym("p", "1", "p#", "p#A"), sym("p", "1", "p#", "p#B"), Disjoint},
		{"different files", sym("p", "1", "p#A"), sym("q", "1", "q#A"), Disjoint},
		{"degraded, same content, shared line", lines("1", LineRange{2, 4}), lines("1", LineRange{4, 6}), Same},
		{"degraded, same content, apart", lines("1", LineRange{2, 4}), lines("1", LineRange{5, 6}), Disjoint},
		{"degraded, other content", lines("1", LineRange{2, 4}), lines("2", LineRange{2, 4}), Unknown},
		{"degraded, no content named", lines("", LineRange{2, 4}), lines("", LineRange{2, 4}), Unknown},
		{"one side degraded", lines("1", LineRange{2, 2}), Result{Path: "p", PreSHA: "1", Ranges: []LineRange{{2, 2}}}, Same},
		{"insertion inside a run", lines("1", LineRange{3, 2}), lines("1", LineRange{2, 4}), Same},
		{"insertion before a run", lines("1", LineRange{2, 1}), lines("1", LineRange{2, 4}), Disjoint},
		{"insertion after a run", lines("1", LineRange{5, 4}), lines("1", LineRange{2, 4}), Disjoint},
		{"insertions into one gap", lines("1", LineRange{3, 2}), lines("1", LineRange{3, 2}), Same},
		{"insertions into two gaps", lines("1", LineRange{3, 2}), lines("1", LineRange{4, 3}), Disjoint},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got, back := Overlap(tc.a, tc.b), Overlap(tc.b, tc.a); got != tc.want || back != tc.want {
				t.Errorf("Overlap = %v / %v, want %v", got, back, tc.want)
			}
		})
	}
}
