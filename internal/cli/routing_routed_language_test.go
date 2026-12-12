package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/plumbkit/plumb/internal/config"
	"github.com/plumbkit/plumb/internal/paths"
)

// routedLanguagePool is a pool in which the named languages are installed and
// enabled, so what routing chooses for a file is decided by the file and its
// project, not by what the daemon happens to have switched on.
func routedLanguagePool(t *testing.T, languages ...string) *workspacePool {
	t.Helper()
	cfg := config.Defaults()
	lsp := map[string]config.LSPConfig{}
	for _, name := range languages {
		c := cfg.LSP[name]
		c.Command = os.Args[0] // installed, so only the project's markers decide
		c.Enabled = true
		lsp[name] = c
	}
	cfg.LSP = lsp
	return newWorkspacePool(t.Context(), cfg)
}

// TestRoutingProxy_RoutedLanguageIsWhereRouteSendsTheFile pins what diagnostics
// reports about a file with no checker of its own: not a server chosen from the
// file's type, but the one this resolution names. A C file is read by
// sourcekit-lsp, yet in a Go project routing sends it to gopls, which does not
// read it; the same file in a Swift project does reach sourcekit-lsp.
func TestRoutingProxy_RoutedLanguageIsWhereRouteSendsTheFile(t *testing.T) {
	pool := routedLanguagePool(t, "go", "swift", "typescript", "java")
	proxy := newRoutingProxy(pool)

	goRoot := paths.Canonical(t.TempDir())
	mustWrite(t, filepath.Join(goRoot, "go.mod"), "module example.com/p\n")
	mustWrite(t, filepath.Join(goRoot, "main.go"), "package main\n")
	mustWrite(t, filepath.Join(goRoot, "a.c"), "int x;\n")
	mustWrite(t, filepath.Join(goRoot, "web", "tsconfig.json"), "{}\n")
	mustWrite(t, filepath.Join(goRoot, "pom.xml"), "<project/>\n")

	swiftRoot := paths.Canonical(t.TempDir())
	mustWrite(t, filepath.Join(swiftRoot, "Package.swift"), "// swift-tools-version:5.9\n")
	mustWrite(t, filepath.Join(swiftRoot, "Sources", "App.swift"), "let x = 1\n")
	mustWrite(t, filepath.Join(swiftRoot, "Sources", "shim.c"), "int x;\n")

	for _, tt := range []struct {
		name string
		path string
		want string
	}{
		{"C in a Go project goes to gopls", filepath.Join(goRoot, "a.c"), "go"},
		{"pom.xml beside go.mod goes to gopls", filepath.Join(goRoot, "pom.xml"), "go"},
		// A tsconfig.json is itself a TypeScript marker, so with TypeScript active the
		// directory holding it is a TypeScript project of its own.
		{"tsconfig.json with TypeScript active is its own TypeScript project", filepath.Join(goRoot, "web", "tsconfig.json"), "typescript"},
		{"C in a Swift project goes to sourcekit-lsp", filepath.Join(swiftRoot, "Sources", "shim.c"), "swift"},
		// The controls: a file with its own active language still goes to it, so the
		// answer follows the file and not merely the root.
		{"Go in a Go project", filepath.Join(goRoot, "main.go"), "go"},
		{"Swift in a Swift project", filepath.Join(swiftRoot, "Sources", "App.swift"), "swift"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := proxy.RoutedLanguage(paths.PathToURI(tt.path)); got != tt.want {
				t.Errorf("RoutedLanguage(%s) = %q, want %q", tt.path, got, tt.want)
			}
		})
	}
}

// With TypeScript not active, the same tsconfig.json has no server of its own and
// goes to the Go project that holds it: gopls, which does not read it.
func TestRoutingProxy_RoutedLanguageWithoutTheLanguageGoesToTheRoot(t *testing.T) {
	proxy := newRoutingProxy(routedLanguagePool(t, "go"))
	goRoot := paths.Canonical(t.TempDir())
	mustWrite(t, filepath.Join(goRoot, "go.mod"), "module example.com/p\n")
	file := filepath.Join(goRoot, "web", "tsconfig.json")
	mustWrite(t, file, "{}\n")
	if got := proxy.RoutedLanguage(paths.PathToURI(file)); got != "go" {
		t.Errorf("RoutedLanguage(%s) = %q, want go: with TypeScript inactive nothing else can take the file", file, got)
	}
}

// A file in a project no active language owns has no server of its own, and route()
// defers it to the connection's primary; the report must say the primary's language
// then, or a clean verdict would name no server for a file that went to one. The
// controls: with no primary there is nowhere for it to go, and a primary with no
// language is nowhere either.
func TestRoutingProxy_RoutedLanguageFallsBackToThePrimary(t *testing.T) {
	// No language is active here, so nothing owns the file and the root has no language.
	pool := routedLanguagePool(t)
	bare := paths.Canonical(t.TempDir())
	mustWrite(t, filepath.Join(bare, ".plumb", "context.md"), "# context\n")
	notes := filepath.Join(bare, "notes.txt")
	mustWrite(t, notes, "text\n")
	uri := paths.PathToURI(notes)

	// The premise: the file really resolves to no language, so the fallback is what answers.
	if _, language, err := pool.resolveFileTarget(notes); err != nil || (language != "" && language != LanguageNone) {
		t.Fatalf("the fixture must resolve to no language, got %q, %v", language, err)
	}

	withPrimary := newRoutingProxy(pool)
	withPrimary.setPrimary(paths.Canonical(t.TempDir()), "go", nil)
	if got := withPrimary.RoutedLanguage(uri); got != "go" {
		t.Errorf("RoutedLanguage = %q, want go: route() defers a file no language owns to the primary", got)
	}

	if got := newRoutingProxy(pool).RoutedLanguage(uri); got != "" {
		t.Errorf("RoutedLanguage = %q with no primary, want empty: no server is there to take it", got)
	}

	noLanguage := newRoutingProxy(pool)
	noLanguage.setPrimary(paths.Canonical(t.TempDir()), LanguageNone, nil)
	if got := noLanguage.RoutedLanguage(uri); got != "" {
		t.Errorf("RoutedLanguage = %q for a primary with no language, want empty", got)
	}
}

// RoutedLanguage must report what route() would do, not what a bare extension
// lookup would: it asks the same resolution, and starts nothing.
func TestRoutingProxy_RoutedLanguageAgreesWithResolveFileTarget(t *testing.T) {
	pool := routedLanguagePool(t, "go")
	proxy := newRoutingProxy(pool)
	root := paths.Canonical(t.TempDir())
	mustWrite(t, filepath.Join(root, "go.mod"), "module example.com/p\n")
	file := filepath.Join(root, "a.cpp")
	mustWrite(t, file, "int x;\n")

	_, want, err := pool.resolveFileTarget(file)
	if err != nil {
		t.Fatalf("resolveFileTarget: %v", err)
	}
	if got := proxy.RoutedLanguage(paths.PathToURI(file)); got != want {
		t.Errorf("RoutedLanguage = %q, resolveFileTarget = %q: the report would say a file went somewhere route() does not send it", got, want)
	}
	pool.mu.Lock()
	started := len(pool.entries)
	pool.mu.Unlock()
	if started != 0 {
		t.Errorf("RoutedLanguage started or acquired %d server entries; it must only read routing policy", started)
	}
}

// The tool is only as truthful as its wiring: registered without the lookup it
// would fall back to the unknown-routing wording on every connection.
func TestDiagnosticsIsRegisteredWithTheRoutedLanguageLookup(t *testing.T) {
	src, err := os.ReadFile("conn_register.go")
	if err != nil {
		t.Fatalf("reading conn_register.go: %v", err)
	}
	body := registerAllToolsBody(string(src))
	if body == "" {
		t.Fatal("could not locate registerAllTools in conn_register.go — was it renamed?")
	}
	var diagnosticsLine string
	for _, line := range strings.Split(body, "\n") {
		if strings.Contains(line, "tools.NewDiagnosticsWithOpener(") {
			diagnosticsLine = line
		}
	}
	if diagnosticsLine == "" {
		t.Fatal("diagnostics is not registered in registerAllTools")
	}
	if !strings.Contains(diagnosticsLine, "WithRoutedLanguage(s.sessionProxy.RoutedLanguage)") {
		t.Errorf("diagnostics is registered without the routing lookup, so a clean verdict cannot say where a file went:\n%s", diagnosticsLine)
	}
}
