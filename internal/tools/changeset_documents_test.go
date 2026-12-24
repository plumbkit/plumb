package tools

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/plumbkit/plumb/internal/config"
	"github.com/plumbkit/plumb/internal/topology"
	goext "github.com/plumbkit/plumb/internal/topology/extractors/golang"
	"github.com/plumbkit/plumb/internal/topology/extractors/treesitter"
)

// newDocumentEnv is newHoldEnv with one more file, and the extractors that name its parts.
func newDocumentEnv(t *testing.T, rel, src string) *holdEnv {
	t.Helper()
	h := newHoldEnv(t)
	writeTestFile(t, h.path(rel), src)
	store, err := topology.Open(t.TempDir(), config.TopologyConfig{MaxFileSizeBytes: 512 * 1024}, []topology.Extractor{
		goext.New(), treesitter.NewMarkdown(), treesitter.NewJSON(), treesitter.NewYAML(), treesitter.NewTOML(),
		treesitter.NewXML(), treesitter.NewHTML(), treesitter.NewPython(),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	h.deps.StaleSymbols.Index = func(context.Context) *topology.Store { return store }
	return h
}

// Each file has one heading, key or element around everything, and two agents each add a
// line in a different place inside it.
var documents = []struct{ rel, src, mine, theirs string }{
	{"d/README.md", "# todo\n\n| a | 1 |\n| b | 2 |\n| c | 3 |\n| d | 4 |\n", "| a | 1 |\n", "| c | 3 |\n"},
	{"d/x.json", "{\n  \"deps\": {\n    \"a\": 1,\n    \"b\": 2,\n    \"c\": 3,\n    \"d\": 4\n  }\n}\n", "    \"a\": 1,\n", "    \"c\": 3,\n"},
	{"d/x.yaml", "deps:\n  a: 1\n  b: 2\n  c: 3\n  d: 4\n", "  a: 1\n", "  c: 3\n"},
	{"d/x.toml", "[deps]\na = 1\nb = 2\nc = 3\nd = 4\n", "a = 1\n", "c = 3\n"},
	{"d/x.xml", "<deps>\n  <a>1</a>\n  <b>2</b>\n  <c>3</c>\n  <d>4</d>\n</deps>\n", "  <a>1</a>\n", "  <c>3</c>\n"},
	{"d/x.html", "<div id=\"deps\">\n  <p>a</p>\n  <p>b</p>\n  <p>c</p>\n  <p>d</p>\n</div>\n", "  <p>a</p>\n", "  <p>c</p>\n"},
}

// after returns the line with a second one like it below.
func after(line string) string {
	return line + strings.NewReplacer("a", "x", "c", "y").Replace(line)
}

func TestChangeSetMerge_DocumentsByLine(t *testing.T) {
	for _, tc := range documents {
		t.Run(tc.rel, func(t *testing.T) {
			h := newDocumentEnv(t, tc.rel, tc.src)
			h.edit(t, tc.rel, tc.mine, after(tc.mine))
			writeTestFile(t, h.path(tc.rel), strings.Replace(tc.src, tc.theirs, after(tc.theirs), 1))
			if out := h.mustSet(t, "commit"); !strings.Contains(out, "combined with what changed on disk") {
				t.Errorf("the answer does not say what was combined:\n%s", out)
			}
			want := strings.Replace(strings.Replace(tc.src, tc.mine, after(tc.mine), 1), tc.theirs, after(tc.theirs), 1)
			if got := h.disk(t, tc.rel); got != want {
				t.Errorf("want both changes, got:\n%s", got)
			}
		})
	}
	t.Run("the same line still refuses", func(t *testing.T) {
		doc := documents[0]
		h := newDocumentEnv(t, doc.rel, doc.src)
		h.edit(t, doc.rel, "| b | 2 |", "| b | 5 |")
		writeTestFile(t, h.path(doc.rel), strings.Replace(doc.src, "| b | 2 |", "| b | 6 |", 1))
		if _, err := h.set(t, "commit"); err == nil || !strings.Contains(err.Error(), "the same lines changed, at line 4 of your draft") {
			t.Errorf("want a conflict, got %v", err)
		}
	})
	t.Run("the same change on both sides is made once", func(t *testing.T) {
		for _, rel := range []string{"d/README.md", "d/notes.txt"} {
			src := documents[0].src
			h := newDocumentEnv(t, rel, src)
			both := strings.Replace(src, "| b | 2 |", "| b | 5 |", 1)
			h.edit(t, rel, "| b | 2 |", "| b | 5 |")
			writeTestFile(t, h.path(rel), "\n"+both)
			h.mustSet(t, "commit")
			if got := h.disk(t, rel); got != "\n"+both {
				t.Errorf("%s:\n%s", rel, got)
			}
		}
	})
	t.Run("a function in another language still refuses", func(t *testing.T) {
		const src = "def f(s):\n    a = s\n    b = a\n    c = b\n    return c\n"
		h := newDocumentEnv(t, "d/x.py", src)
		h.edit(t, "d/x.py", "a = s", "a = s + 1")
		writeTestFile(t, h.path("d/x.py"), strings.Replace(src, "return c", "return c + 1", 1))
		if _, err := h.set(t, "commit"); err == nil || !strings.Contains(err.Error(), "you both changed f") {
			t.Errorf("want a conflict, got %v", err)
		}
	})
}

func TestIsDocument_KnowsEveryExtension(t *testing.T) {
	for _, e := range []topology.Extractor{
		treesitter.NewMarkdown(), treesitter.NewJSON(), treesitter.NewYAML(), treesitter.NewTOML(), treesitter.NewXML(), treesitter.NewHTML(),
	} {
		for _, ext := range e.Extensions() {
			if !isDocument("d/x" + ext) {
				t.Errorf("%s (%s) is taken for code", ext, e.Language())
			}
		}
	}
	for _, code := range []string{"x.go", "x.py", "x.ts", "Makefile"} {
		if isDocument(code) {
			t.Errorf("%s is taken for a document", code)
		}
	}
}

// The files above must have named parts, or the tests pass without the rule they are for.
func TestDocumentsHaveNamedParts(t *testing.T) {
	for _, tc := range documents {
		h := newDocumentEnv(t, tc.rel, tc.src)
		nodes, err := h.deps.StaleSymbols.Index(t.Context()).ExtractSource(t.Context(), tc.rel, []byte(tc.src))
		if err != nil || !slices.ContainsFunc(nodes, func(n topology.Node) bool { return n.EndLine-n.StartLine > 3 }) {
			t.Errorf("%s: nothing surrounds the lines: %v, %v", tc.rel, nodes, err)
		}
	}
}
