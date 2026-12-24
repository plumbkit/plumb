package lsppool

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/plumbkit/plumb/internal/config"
	"github.com/plumbkit/plumb/internal/lsp/lsptest"
	"github.com/plumbkit/plumb/internal/lsp/protocol"
	"github.com/plumbkit/plumb/internal/paths"
	"github.com/plumbkit/plumb/internal/testkit"
)

// Reproduce the reported shape through the real pool constructor and routing:
// Python at a manifest-less root, a TypeScript child, and stray HTML. Stub
// transports isolate policy and dispatch from installed language-server binaries.
func TestProjectLSPAcceptanceMixedRepository(t *testing.T) {
	root := paths.Canonical(t.TempDir())
	app := filepath.Join(root, "app")
	testkit.Mkdir(t, app)
	testkit.WriteProjectConfig(t, root, "[lsp.python]\nenabled = true\n[lsp.typescript]\nenabled = true\n")
	testkit.WriteFile(t, filepath.Join(app, "tsconfig.json"), "{}")
	testkit.WriteFile(t, filepath.Join(app, "main.ts"), "export const value = 1")
	for i := range 70 {
		testkit.WriteFile(t, filepath.Join(root, fmt.Sprintf("module%d.py", i)), "value = 1")
	}
	testkit.WriteFile(t, filepath.Join(root, "report.html"), "<html></html>")
	testkit.WriteFile(t, filepath.Join(root, "other.html"), "<html></html>")

	cfg := config.Defaults()
	cfg.LSP = map[string]config.LSPConfig{
		"python":     {Command: os.Args[0], RootMarkers: []string{"pyproject.toml"}},
		"typescript": {Command: os.Args[0], RootMarkers: []string{"tsconfig.json"}},
		"html":       {Command: os.Args[0], Enabled: true},
	}
	pool := New(t.Context(), cfg)
	if got := pool.ExtLangAt(root); got != "python" {
		t.Errorf("content sniff = %q, want python despite globally disabled Python", got)
	}
	discovered := pool.DiscoverChildLanguages(root, 2)
	if !slices.Contains(discovered, DiscoveredRoot{Root: app, Language: "typescript"}) {
		t.Errorf("child discovery = %v, want TypeScript at %s", discovered, app)
	}
	python := &lsptest.Client{ID: "python"}
	typescript := &lsptest.Client{ID: "typescript"}
	html := &lsptest.Client{ID: "html"}
	installEntryLang(pool, root, "python", python)
	tsProxy := installEntryLang(pool, app, "typescript", typescript)
	installEntryLang(pool, root, "html", html)
	proxy := NewRoutingProxy(pool)
	proxy.SetPrimary(app, "typescript", tsProxy)
	proxy.SetDiscovered(root, discovered)
	var activated []string
	proxy.SetActivateHook(func(language string) { activated = append(activated, language) })

	for _, path := range []string{filepath.Join(root, "module0.py"), filepath.Join(app, "main.ts")} {
		if _, err := proxy.Definition(t.Context(), protocol.DefinitionParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: paths.PathToURI(path)},
		}); err != nil {
			t.Errorf("Definition(%s): %v", path, err)
		}
	}
	if len(python.Definitions) != 1 || len(typescript.Definitions) != 1 || len(html.Definitions) != 0 {
		t.Errorf("dispatch counts python=%d typescript=%d html=%d, want 1/1/0",
			len(python.Definitions), len(typescript.Definitions), len(html.Definitions))
	}
	if !slices.Contains(activated, "python") {
		t.Errorf("secondary adapter notifications = %v, want python for the multi-language display", activated)
	}

	sibling := paths.Canonical(t.TempDir())
	testkit.WriteProjectConfig(t, sibling, "")
	testkit.WriteFile(t, filepath.Join(sibling, "pyproject.toml"), "")
	if _, language, err := pool.Detect(sibling); err != nil || language != LanguageNone {
		t.Errorf("sibling detection = %q, %v; project enable leaked outside its root", language, err)
	}
}
