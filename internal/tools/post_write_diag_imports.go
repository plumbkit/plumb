package tools

import (
	"go/parser"
	"go/token"
	"io"
	"os"
	pathpkg "path"
	"path/filepath"
	"strconv"
	"strings"
)

// post_write_diag_imports.go — telling a missing import from re-index lag.
//
// diffFileDiagnostics files a new `undefined: X` on an edited line under
// "stale?", on the theory that the edit added X and the server has not caught
// up. That holds when X is a declaration the same change adds elsewhere. It
// does not hold when X is a PACKAGE the file never imports: then the build is
// broken, and no amount of re-indexing clears it. Across plumb's own history the
// stale label hid exactly that most often — `undefined: sort`, `sync`, `slog`,
// `context`, `json` — each fixed by the agent's next edit (PLAN-588). A missing
// import is reported as a fresh error, so it counts in new_errors and
// fail_on_new_errors rolls it back.

// goMissingImport returns, for a Go file, a predicate reporting whether name is
// a package the new content uses as a qualifier (`name.`) without importing it.
// A name counts as a package when it is a standard-library package name or one
// that another Go file in the same directory imports. It returns nil for any
// other file, or when the import block does not parse; nil keeps the old
// behaviour.
func goMissingImport(path, content string) func(string) bool {
	if !strings.HasSuffix(path, ".go") {
		return nil
	}
	imported, ok := importedNames(content)
	if !ok {
		return nil
	}
	var siblings map[string]bool // loaded on first use: undefined names are rare
	return func(name string) bool {
		if imported[name] || !token.IsIdentifier(name) || !strings.Contains(content, name+".") {
			return false
		}
		if isStdPackageName(name) {
			return true
		}
		if siblings == nil {
			siblings = siblingImportNames(path)
		}
		return siblings[name]
	}
}

// importedNames is the set of names a Go file's imports bind: the alias when
// there is one, otherwise the package name implied by the path.
func importedNames(content string) (map[string]bool, bool) {
	f, err := parser.ParseFile(token.NewFileSet(), "", content, parser.ImportsOnly)
	if err != nil {
		return nil, false
	}
	names := make(map[string]bool, len(f.Imports))
	for _, s := range f.Imports {
		p, err := strconv.Unquote(s.Path.Value)
		if err != nil {
			continue
		}
		if s.Name != nil {
			names[s.Name.Name] = true
			continue
		}
		names[packageNameOf(p)] = true
	}
	return names, true
}

// packageNameOf guesses the package name an import path binds: its last element,
// skipping a major-version element (`…/lipgloss/v2`) and a gopkg.in style
// suffix (`yaml.v3`). A package whose name differs from its directory is missed,
// which only keeps the old "stale?" label for it.
func packageNameOf(importPath string) string {
	base := pathpkg.Base(importPath)
	if isMajorVersionElem(base) {
		base = pathpkg.Base(pathpkg.Dir(importPath))
	}
	if i := strings.Index(base, ".v"); i > 0 {
		base = base[:i]
	}
	return strings.ReplaceAll(base, "-", "_")
}

// isMajorVersionElem reports whether elem is a module major-version suffix: v2, v10.
func isMajorVersionElem(elem string) bool {
	n, ok := strings.CutPrefix(elem, "v")
	if !ok || n == "" {
		return false
	}
	_, err := strconv.Atoi(n)
	return err == nil && n[0] != '+' && n[0] != '-'
}

// siblingHeadBytes bounds how much of each sibling file is read: imports sit at
// the top, and an import block cut short only fails to parse, which skips it.
const siblingHeadBytes = 64 << 10

// siblingImportNames is the set of package names the other Go files in path's
// directory import. Only regular files are read (DirEntry.Type does not follow
// symlinks, so a link out of the workspace, a FIFO or a device named *.go is
// never opened), and only their first siblingHeadBytes. Unreadable files are
// skipped: a missing name only keeps the old label.
func siblingImportNames(path string) map[string]bool {
	out := map[string]bool{}
	dir := filepath.Dir(path)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return out
	}
	for _, e := range entries {
		n := e.Name()
		if !e.Type().IsRegular() || !strings.HasSuffix(n, ".go") || filepath.Join(dir, n) == path {
			continue
		}
		head, ok := readHead(filepath.Join(dir, n), siblingHeadBytes)
		if !ok {
			continue
		}
		if names, ok := importedNames(head); ok {
			for k := range names {
				out[k] = true
			}
		}
	}
	return out
}

// isStdPackageName reports whether name is a standard-library package agents
// commonly use and forget to import. Membership only has to be TRUE (each is a
// real std package name); names that are just as often variables (list, user,
// path, token, …) are left out, so a miss falls back to the sibling-file check,
// then to the old label.
func isStdPackageName(name string) bool {
	switch name {
	case "bufio", "bytes", "cmp", "context", "sha256", "tls", "x509", "hex",
		"base64", "binary", "csv", "json", "xml", "errors", "exec", "filepath",
		"flag", "fmt", "fs", "http", "httptest", "io", "iter", "log", "maps",
		"math", "netip", "os", "reflect", "regexp", "runtime", "slices", "slog",
		"sort", "strconv", "strings", "sync", "atomic", "syscall", "tabwriter",
		"testing", "fstest", "time", "unicode", "utf8", "url", "embed", "gzip",
		"hmac", "ed25519", "pprof", "httputil", "textproto", "multipart":
		return true
	}
	return false
}

// readHead returns at most limit bytes from the start of the file at path.
func readHead(path string, limit int64) (string, bool) {
	f, err := os.Open(path)
	if err != nil {
		return "", false
	}
	defer func() { _ = f.Close() }()
	b, err := io.ReadAll(io.LimitReader(f, limit))
	if err != nil {
		return "", false
	}
	return string(b), true
}
