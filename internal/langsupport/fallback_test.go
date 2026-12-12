package langsupport

import "testing"

func TestFallbackFor(t *testing.T) {
	for _, tt := range []struct {
		path     string
		language string
		server   string
		subject  string
		ok       bool
	}{
		{"src/main.c", "swift", "sourcekit-lsp", "c", true},
		{"include/a.h", "swift", "sourcekit-lsp", "c", true},
		{"lib/x.cpp", "swift", "sourcekit-lsp", "cpp", true},
		{"Sources/Legacy.m", "swift", "sourcekit-lsp", "objc", true},
		{"pom.xml", "java", "jdtls", "pom.xml", true},
		{"service/POM.XML", "java", "jdtls", "pom.xml", true},
		{"app/tsconfig.json", "typescript", "typescript-language-server", "tsconfig.json", true},
		{"jsconfig.json", "typescript", "typescript-language-server", "jsconfig.json", true},

		// The controls, in both directions. A language with its own adapter is not a
		// fallback case whatever it is called; a file of an unrelated language with
		// no adapter has no fallback; and the config names only count where they
		// are the whole basename.
		{"main.go", "", "", "", false},
		{"app.ts", "", "", "", false},
		{"Package.swift", "", "", "", false},
		{"data/config.json", "", "", "", false},
		{"package.json", "", "", "", false},
		{"build/other.xml", "", "", "", false},
		{"my-pom.xml.bak", "", "", "", false},
		{"README.md", "", "", "", false},
		{"App.svelte", "", "", "", false},
		{"go.mod", "", "", "", false}, // not a registered language: no claim either way
		{"logo.png", "", "", "", false},
	} {
		got, ok := FallbackFor(tt.path)
		if ok != tt.ok || got.Language != tt.language || got.Server != tt.server || got.Subject != tt.subject {
			t.Errorf("FallbackFor(%q) = %+v, %v; want language %q, server %q, subject %q, %v",
				tt.path, got, ok, tt.language, tt.server, tt.subject, tt.ok)
		}
		if ok && HasChecker(tt.path) {
			t.Errorf("%q has its own checker, so it has no fallback to report", tt.path)
		}
	}
}

// The server a fallback names is read from the registry, and the language it
// belongs to must be one the registry gives an adapter: a renamed language would
// otherwise tell a reader their file goes to a server that does not exist.
func TestFallbackFor_NamesRegisteredAdapters(t *testing.T) {
	for _, path := range []string{"a.c", "a.cpp", "a.m", "pom.xml", "tsconfig.json", "jsconfig.json"} {
		fb, ok := FallbackFor(path)
		if !ok {
			t.Fatalf("FallbackFor(%q) reports no fallback", path)
		}
		l, found := ByName(fb.Language)
		if !found || l.LSPAdapter == "" || l.LSPAdapter != fb.Server {
			t.Errorf("FallbackFor(%q) = %+v: language %q is not a registry language whose adapter is %q", path, fb, fb.Language, fb.Server)
		}
	}
}
