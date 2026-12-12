package protocol

import (
	"path/filepath"
	"strings"
)

// LanguageIDForPath returns the LSP languageId a didOpen for the file at path carries,
// from its extension, and "plaintext" for one it does not know. It is the one mapping
// every caller that opens a document on a server uses (the tools that open a document
// for a request, and an adapter's tracker when it opens one itself), so that a server
// told a document is one language by one caller is not told another by the next.
func LanguageIDForPath(path string) string {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".go":
		return "go"
	case ".py", ".pyi":
		return "python"
	case ".java":
		return "java"
	case ".ts", ".mts", ".cts":
		return "typescript"
	case ".tsx":
		return "typescriptreact"
	case ".js", ".mjs", ".cjs":
		return "javascript"
	case ".jsx":
		return "javascriptreact"
	default:
		return "plaintext"
	}
}
