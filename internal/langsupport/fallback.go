package langsupport

import (
	"path/filepath"
	"strings"
)

// Fallback names the language server documented to read a file although the
// file's own language has no adapter.
type Fallback struct {
	// Language is the routing language, the [lsp.<language>] key, whose server
	// reads this kind of file. A file reaches that server only when it is the
	// server its project's root routes everything else to.
	Language string
	// Server is that language's adapter, as the registry names it.
	Server string
	// Subject is what a report calls the file: its basename for a project file
	// (pom.xml), else its language (c).
	Subject string
}

// FallbackFor reports the language whose server is documented to read path
// although the registry gives the file's own language no adapter, so HasChecker is
// false for it. ok is false for a file this package does not recognise and for any
// recognised file no project server is known to read. It lists only languages with
// no adapter, so a caller that has found HasChecker true never reaches it; a test
// fails if a language named below gains an adapter without leaving the list.
//
// This is a fact about which server could read the file, not about where the file
// goes. Routing sends a file the root's language does not own to the root's own
// server (a.c in a Go root goes to gopls, which ignores it), so a caller must
// compare Language with the language routing actually chose before it names the
// server. Nor is reading checking: typescript-language-server publishes nothing
// for a broken tsconfig.json, which it reads as configuration and not as a
// document it analyses. A file that reaches the server documented for it is
// therefore one plumb cannot confirm checking of, which is neither "not checked"
// nor "clean".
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
		return fallbackTo("java", base)
	case "tsconfig.json", "jsconfig.json":
		return fallbackTo("typescript", base)
	}
	switch l.Name {
	case "c", "cpp", "objc":
		return fallbackTo("swift", l.Name)
	}
	return Fallback{}, false
}

// fallbackTo is the Fallback for a file called subject that language's server
// reads. The server is taken from the registry, so it cannot name an adapter the
// registry does not.
func fallbackTo(language, subject string) (Fallback, bool) {
	l, ok := ByName(language)
	if !ok || l.LSPAdapter == "" {
		return Fallback{}, false
	}
	return Fallback{Language: language, Server: l.LSPAdapter, Subject: subject}, true
}
