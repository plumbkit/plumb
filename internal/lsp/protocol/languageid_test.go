package protocol_test

import (
	"testing"

	"github.com/plumbkit/plumb/internal/lsp/protocol"
)

func TestLanguageIDForPath(t *testing.T) {
	for path, want := range map[string]string{
		"/w/main.go":     "go",
		"/w/m.py":        "python",
		"/w/m.pyi":       "python",
		"/w/A.java":      "java",
		"/w/a.ts":        "typescript",
		"/w/a.mts":       "typescript",
		"/w/a.cts":       "typescript",
		"/w/a.d.ts":      "typescript",
		"/w/a.tsx":       "typescriptreact",
		"/w/a.js":        "javascript",
		"/w/a.mjs":       "javascript",
		"/w/a.cjs":       "javascript",
		"/w/a.jsx":       "javascriptreact",
		"/w/A.TS":        "typescript", // the extension's case does not matter
		"/w/notes.txt":   "plaintext",
		"/w/Makefile":    "plaintext",
		"/w/dir.go/file": "plaintext", // only the file's own extension counts
	} {
		if got := protocol.LanguageIDForPath(path); got != want {
			t.Errorf("LanguageIDForPath(%q) = %q, want %q", path, got, want)
		}
	}
}
