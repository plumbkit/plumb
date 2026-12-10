package tools_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/plumbkit/plumb/internal/lsp/protocol"
	"github.com/plumbkit/plumb/internal/tools"
)

func writeOutlineFileNamed(t *testing.T, name, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return "file://" + path
}

// An outline with no symbols for a language plumb has no extractor for came from
// no source. The header must not call it lsp, which reads as a server's verdict on
// the file and contradicts the coverage-gap note beneath it.
func TestFileOutline_UncoveredLanguageNeverSaysSourceLSP(t *testing.T) {
	uri := writeOutlineFileNamed(t, "App.svelte", "<script>let n = 1</script>\n<h1>{n}</h1>\n")
	// The server answers empty, as a server for another language does for a file it
	// does not own.
	out := runOutline(t, tools.NewFileOutline(&mockLSP{}, nil, 0, 0), uri, nil)

	if strings.Contains(out, "source=lsp") {
		t.Errorf("an uncovered file's outline must not claim source=lsp:\n%s", out)
	}
	for _, want := range []string{"0 symbols (source=none)", "coverage gap, NOT an empty file"} {
		if !strings.Contains(out, want) {
			t.Errorf("outline lacks %q:\n%s", want, out)
		}
	}
}

// The controls, both directions. A covered language with the same empty answer
// keeps source=lsp, so the header still tells the two apart; and an uncovered
// file whose server DID return symbols keeps source=lsp too, because then a
// server did produce the outline and "none" would be the false claim.
func TestFileOutline_SourceHeaderControls(t *testing.T) {
	goURI := writeOutlineFileNamed(t, "empty.go", "package demo\n")
	out := runOutline(t, tools.NewFileOutline(&mockLSP{}, nil, 0, 0), goURI, nil)
	if !strings.Contains(out, "0 symbols (source=lsp)") || strings.Contains(out, "source=none") {
		t.Errorf("a covered language's empty outline keeps source=lsp:\n%s", out)
	}

	svelteURI := writeOutlineFileNamed(t, "Widget.svelte", "<script>export function go() {}</script>\n")
	m := &mockLSP{docSymbols: []protocol.DocumentSymbol{{
		Name: "go", Kind: protocol.SKFunction,
		Range: protocol.Range{Start: protocol.Position{Line: 0}, End: protocol.Position{Line: 0}},
	}}}
	out = runOutline(t, tools.NewFileOutline(m, nil, 0, 0), svelteURI, nil)
	if !strings.Contains(out, "1 symbols (source=lsp)") || strings.Contains(out, "source=none") {
		t.Errorf("symbols a server returned keep source=lsp whatever the language:\n%s", out)
	}
}
