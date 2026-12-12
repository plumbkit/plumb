package langsupport

import (
	"path/filepath"
	"strings"
)

// Fallback is the language server a file is handed to although its own language
// names none.
type Fallback struct {
	// Server is the [lsp.<adapter>] key of the server that receives the file.
	Server string
	// Subject is what a report calls the file: its basename for a project file
	// (pom.xml), else its language (c).
	Subject string
}

// FallbackFor reports the language server that receives path although the
// registry gives its own language no adapter, so HasChecker is false for it.
// ok is false for one this package does not recognise and for any recognised
// file no project server is known to be handed. It lists only languages with no
// adapter, so a caller that has found HasChecker true never reaches it; a test
// fails if a language named below gains an adapter without leaving the list.
//
// This is a fact about routing, not about diagnostics. A file sent to a server is
// not thereby checked by it: typescript-language-server publishes nothing for a
// broken tsconfig.json, which it reads as configuration, not as a document it
// analyses. So a caller must report such a file as one plumb cannot confirm
// checking of, which is neither "not checked" nor "clean". The two claims
// contradict each other for a file like this, and neither is known.
//
// Two kinds of file are here, both documented by the adapter that takes them:
//   - a project's own configuration whose extension belongs to a language with no
//     adapter (pom.xml is XML, tsconfig.json and jsconfig.json are JSON), which the
//     jdtls and typescript-language-server adapters anchor on;
//   - the C family (C, C++, Objective-C), which the Swift adapter documents
//     sourcekit-lsp serving.
func FallbackFor(path string) (Fallback, bool) {
	l, ok := ByPath(path)
	if !ok {
		return Fallback{}, false
	}
	base := strings.ToLower(filepath.Base(path))
	switch base {
	case "pom.xml":
		return Fallback{Server: "jdtls", Subject: base}, true
	case "tsconfig.json", "jsconfig.json":
		return Fallback{Server: "typescript-language-server", Subject: base}, true
	}
	switch l.Name {
	case "c", "cpp", "objc":
		return Fallback{Server: "sourcekit-lsp", Subject: l.Name}, true
	}
	return Fallback{}, false
}
