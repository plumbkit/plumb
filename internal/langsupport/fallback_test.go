package langsupport

import "testing"

func TestFallbackFor(t *testing.T) {
	for _, tt := range []struct {
		path        string
		server      string
		subject     string
		hasFallback bool
	}{
		{"src/main.c", "sourcekit-lsp", "c", true},
		{"include/a.h", "sourcekit-lsp", "c", true},
		{"lib/x.cpp", "sourcekit-lsp", "cpp", true},
		{"Sources/Legacy.m", "sourcekit-lsp", "objc", true},
		{"pom.xml", "jdtls", "pom.xml", true},
		{"service/POM.XML", "jdtls", "pom.xml", true},
		{"app/tsconfig.json", "typescript-language-server", "tsconfig.json", true},
		{"jsconfig.json", "typescript-language-server", "jsconfig.json", true},

		// The controls, in both directions. A language with its own adapter is not a
		// fallback case whatever it is called; a file of an unrelated language with
		// no adapter has no fallback; and the config names only count where they
		// are the whole basename.
		{"main.go", "", "", false},
		{"app.ts", "", "", false},
		{"Package.swift", "", "", false},
		{"data/config.json", "", "", false},
		{"package.json", "", "", false},
		{"build/other.xml", "", "", false},
		{"my-pom.xml.bak", "", "", false},
		{"README.md", "", "", false},
		{"App.svelte", "", "", false},
		{"go.mod", "", "", false}, // not a registered language: no claim either way
		{"logo.png", "", "", false},
	} {
		got, ok := FallbackFor(tt.path)
		if ok != tt.hasFallback || got.Server != tt.server || got.Subject != tt.subject {
			t.Errorf("FallbackFor(%q) = %+v, %v; want server %q, subject %q, %v", tt.path, got, ok, tt.server, tt.subject, tt.hasFallback)
		}
		if ok && HasChecker(tt.path) {
			t.Errorf("%q has its own checker, so it has no fallback to report", tt.path)
		}
	}
}

// Every server a fallback names must be one the registry really wires: a typo, or
// an adapter that was renamed, would otherwise tell a reader their file goes to a
// server that does not exist.
func TestFallbackFor_NamesRegisteredAdapters(t *testing.T) {
	adapters := map[string]bool{}
	for _, l := range All() {
		if l.LSPAdapter != "" {
			adapters[l.LSPAdapter] = true
		}
	}
	for _, path := range []string{"a.c", "a.cpp", "a.m", "pom.xml", "tsconfig.json", "jsconfig.json"} {
		fb, ok := FallbackFor(path)
		if !ok {
			t.Fatalf("FallbackFor(%q) reports no fallback", path)
		}
		if !adapters[fb.Server] {
			t.Errorf("FallbackFor(%q) names %q, which no registry language lists as its adapter", path, fb.Server)
		}
	}
}
