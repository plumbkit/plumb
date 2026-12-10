package langsupport

import (
	"strings"
	"testing"
)

func TestByPath(t *testing.T) {
	cases := map[string]string{
		"main.go":             "go",
		"pkg/app.py":          "python",
		"src/index.ts":        "typescript",
		"Component.tsx":       "tsx",
		"legacy.jsx":          "tsx",
		"src/app.js":          "javascript",
		"server.mjs":          "javascript",
		"bundle.cjs":          "javascript",
		"Main.java":           "java",
		"lib/core.rs":         "rust",
		"src/main.zig":        "zig",
		"app/Main.kt":         "kotlin",
		"build.gradle.kts":    "kotlin",
		"Sources/App.swift":   "swift",
		"scripts/run.sh":      "bash",
		"deploy.bash":         "bash",
		"infra/main.tf":       "hcl",
		"vars.tfvars":         "hcl",
		"schema/init.sql":     "sql",
		"Dockerfile":          "dockerfile",
		"Dockerfile.prod":     "dockerfile",
		"app.dockerfile":      "dockerfile",
		"Containerfile":       "dockerfile",
		"Cargo.toml":          "toml",
		"k8s/deploy.yaml":     "yaml",
		"ci.yml":              "yaml",
		"README.md":           "markdown",
		"docs/guide.markdown": "markdown",
		"site/index.html":     "html",
		"page.htm":            "html",
		"src/App.svelte":      "svelte",
		"components/Card.vue": "vue",
		"Makefile":            "",
	}
	for path, want := range cases {
		l, ok := ByPath(path)
		if want == "" {
			if ok {
				t.Errorf("ByPath(%q) = %q, want no match", path, l.Name)
			}
			continue
		}
		if !ok || l.Name != want {
			t.Errorf("ByPath(%q) = (%q, %v), want %q", path, l.Name, ok, want)
		}
	}
}

func TestByName(t *testing.T) {
	// adapter "" means "don't check the adapter".
	cases := []struct {
		name    string
		engine  StructuralEngine
		adapter string
	}{
		{"go", EngineNativeAST, "gopls"},
		{"python", EngineTreeSitter, "pyright-langserver"},
		{"typescript", EngineTreeSitter, "typescript-language-server"}, // .ts on tree-sitter
		{"tsx", EngineTreeSitter, "typescript-language-server"},        // .tsx/.jsx on canonical tree-sitter via WASM
		{"javascript", EngineTreeSitter, ""},
		{"rust", EngineTreeSitter, ""},
		{"zig", EngineTreeSitter, ""},
		{"kotlin", EngineTreeSitter, ""},
		{"swift", EngineTreeSitter, ""},
		{"bash", EngineTreeSitter, ""},
		{"hcl", EngineTreeSitter, ""},
		{"sql", EngineTreeSitter, ""},
		{"dockerfile", EngineTreeSitter, ""},
		{"toml", EngineTreeSitter, ""},
		{"yaml", EngineTreeSitter, ""},
		{"markdown", EngineTreeSitter, ""},
		{"html", EngineTreeSitter, "vscode-html-language-server"}, // tree-sitter Map + vscode-html GPS
		{"java", EngineTreeSitter, "jdtls"},                       // tree-sitter Map + jdtls GPS
	}
	for _, c := range cases {
		l, ok := ByName(c.name)
		if !ok || l.Structural != c.engine {
			t.Errorf("ByName(%s) = (%+v, %v), want engine %v", c.name, l, ok, c.engine)
		}
		if c.adapter != "" && l.LSPAdapter != c.adapter {
			t.Errorf("ByName(%s) adapter = %q, want %q", c.name, l.LSPAdapter, c.adapter)
		}
	}
	if _, ok := ByName("cobol"); ok {
		t.Error("ByName(cobol) should not be found")
	}
}

// TestSingleFileComponentsAreRecognisedButUncovered pins the deliberate shape of
// the .svelte and .vue rows: plumb RECOGNISES the file — so the detection sniff,
// the session_start census and file_outline can all say something true about it
// — while stating plainly that it has no structural extractor.
//
// The two halves have to hold together. Recognised-and-uncovered is a fact the
// codebase can report ("no extractor for svelte; use search_in_files"); an
// absent row is an absence every consumer has to guess at, and each guessed
// differently: ByPath reported the file as unknown, indistinguishable from a
// binary blob, and the indexer recorded it with zero symbols and no explanation.
//
// Flip a row to EngineTreeSitter only together with a cli.extractorCtors entry —
// TestBuildExtractorsCoversRegistry pins the pair — and then move the witness in
// TestIndexer_UncoveredLanguageIsNamedAndReported.
func TestSingleFileComponentsAreRecognisedButUncovered(t *testing.T) {
	for _, name := range []string{"svelte", "vue"} {
		l, ok := ByName(name)
		if !ok {
			t.Fatalf("%s is not in the registry; a file plumb cannot name is one it cannot report a gap for", name)
		}
		if l.Structural != EngineNone {
			t.Errorf("%s: Structural = %v, want EngineNone until an extractor is wired", name, l.Structural)
		}
		if l.LSPAdapter != "" {
			t.Errorf("%s: LSPAdapter = %q, want empty — plumb ships no server for it", name, l.LSPAdapter)
		}
		if !containsLang(Uncovered(), name) {
			t.Errorf("%s: not reported by Uncovered(), so the coverage gap stays invisible", name)
		}
	}
}

func containsLang(ls []Language, name string) bool {
	for _, l := range ls {
		if l.Name == name {
			return true
		}
	}
	return false
}

// HasChecker is true exactly where a language names an adapter, and false for a
// recognised language without one and for a type the registry does not know.
func TestHasChecker(t *testing.T) {
	cases := map[string]bool{
		"main.go":         true,
		"app.py":          true,
		"index.ts":        true,
		"Component.tsx":   true,
		"site/index.html": true,
		"lib/core.rs":     true,
		"src/App.svelte":  false, // recognised, uncovered, no adapter
		"App.vue":         false,
		"README.md":       false, // recognised and indexed, but no adapter
		"package.json":    false,
		"scripts/run.sh":  false,
		"go.mod":          false, // not a registered language: no claim either way
		"logo.png":        false,
	}
	for path, want := range cases {
		if got := HasChecker(path); got != want {
			t.Errorf("HasChecker(%q) = %v, want %v", path, got, want)
		}
	}
}

// The helper must agree with the registry it reads: for every language, a file
// with one of its extensions has a checker exactly when it names an adapter.
func TestHasChecker_AgreesWithTheRegistry(t *testing.T) {
	for _, l := range All() {
		for _, e := range l.Extensions {
			if !strings.HasPrefix(e, ".") {
				continue
			}
			if got, want := HasChecker("file"+e), l.LSPAdapter != ""; got != want {
				t.Errorf("%s (%s): HasChecker = %v, adapter %q", l.Name, e, got, l.LSPAdapter)
			}
		}
	}
}

// TestRegistryConsistency guards the registry invariants: non-empty names and
// dot-prefixed, unambiguously-owned extensions.
func TestRegistryConsistency(t *testing.T) {
	owner := map[string]string{}
	for _, l := range All() {
		if l.Name == "" {
			t.Error("registry entry with empty name")
		}
		for _, e := range l.Extensions {
			// Patterns are either dot-prefixed extensions (".go") or bare
			// filename stems ("dockerfile"); a bare stem must not contain a dot.
			switch {
			case e == "":
				t.Errorf("%s: empty extension", l.Name)
			case e[0] != '.' && strings.Contains(e, "."):
				t.Errorf("%s: bare filename pattern %q must not contain a dot", l.Name, e)
			}
			if prev, dup := owner[e]; dup {
				t.Errorf("extension %q owned by both %s and %s", e, prev, l.Name)
			}
			owner[e] = l.Name
		}
	}
}
