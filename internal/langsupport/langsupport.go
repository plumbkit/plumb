// Package langsupport is the single source of truth for per-language
// capability in plumb: which structural engine builds the topology "Map"
// (symbols, outlines, ranges) and which LSP adapter, if any, provides the
// semantic "GPS" (definitions, references, types).
//
// It is pure data plus lookups with no dependency on the topology or LSP
// packages, so any layer can consult it without import cycles. The registry is
// immutable after initialisation and therefore safe for concurrent use.
//
// The per-language provider registry follows the "tree-sitter is the Map,
// LSP is the GPS" separation of concerns.
package langsupport

import (
	"path/filepath"
	"strings"
)

// StructuralEngine identifies how plumb extracts structural facts (symbols,
// ranges, outlines) for a language. Selection prefers, in order:
// native AST > tree-sitter > regex > none.
type StructuralEngine int

const (
	// EngineNone means no structural extractor: the language is LSP-only, or
	// not yet supported by the topology index.
	EngineNone StructuralEngine = iota
	// EngineNativeAST uses a language's own Go-native parser (go/ast for Go) —
	// preferred where it exists: zero dependency and the most accurate.
	EngineNativeAST
	// EngineTreeSitter uses the pure-Go gotreesitter runtime.
	EngineTreeSitter
	// EngineRegex uses a heuristic line-scan extractor (legacy; being replaced
	// by EngineTreeSitter).
	EngineRegex
)

// Language describes one language's capabilities.
type Language struct {
	// Name is the canonical language name; matches a topology extractor's Language().
	Name string
	// Extensions are the file extensions this language owns: lower-case, dot-prefixed.
	Extensions []string
	// Structural is the engine that builds the topology Map for this language.
	Structural StructuralEngine
	// LSPAdapter is the language-server key in [lsp.<adapter>], or "" when no
	// language server is wired (the structural engine is then the only source).
	LSPAdapter string
	// PreferStructuralOutline makes outline-style tools (file_outline)
	// consult the topology Map BEFORE the language
	// server. Set for markup languages whose LSP documentSymbol is unusable as an
	// outline (vscode-html emits a node per tag AND attribute — ~1220 for one
	// page vs the Map's ~54 clean landmarks). The LSP stays the source for
	// hover/diagnostics; only the outline prefers the Map.
	PreferStructuralOutline bool
}

// registry is the immutable capability table — the single place that encodes
// per-language engine and adapter choices. Iteration order is deterministic.
var registry = []Language{
	{Name: "go", Extensions: []string{".go"}, Structural: EngineNativeAST, LSPAdapter: "gopls"},
	{Name: "python", Extensions: []string{".py"}, Structural: EngineTreeSitter, LSPAdapter: "pyright-langserver"},
	{Name: "typescript", Extensions: []string{".ts"}, Structural: EngineTreeSitter, LSPAdapter: "typescript-language-server"},
	{Name: "tsx", Extensions: []string{".tsx", ".jsx"}, Structural: EngineTreeSitter, LSPAdapter: "typescript-language-server"},
	{Name: "javascript", Extensions: []string{".js", ".mjs", ".cjs"}, Structural: EngineTreeSitter, LSPAdapter: "typescript-language-server"},
	{Name: "java", Extensions: []string{".java"}, Structural: EngineTreeSitter, LSPAdapter: "jdtls"},
	{Name: "rust", Extensions: []string{".rs"}, Structural: EngineTreeSitter, LSPAdapter: "rust-analyzer"},
	{Name: "zig", Extensions: []string{".zig"}, Structural: EngineTreeSitter, LSPAdapter: "zls", PreferStructuralOutline: true},
	{Name: "kotlin", Extensions: []string{".kt", ".kts"}, Structural: EngineTreeSitter, LSPAdapter: "kotlin-lsp"},
	{Name: "swift", Extensions: []string{".swift"}, Structural: EngineTreeSitter, LSPAdapter: "sourcekit-lsp"},
	{Name: "bash", Extensions: []string{".sh", ".bash"}, Structural: EngineTreeSitter, LSPAdapter: ""},
	{Name: "hcl", Extensions: []string{".tf", ".tfvars", ".hcl"}, Structural: EngineTreeSitter, LSPAdapter: ""},
	{Name: "sql", Extensions: []string{".sql"}, Structural: EngineTreeSitter, LSPAdapter: ""},
	{Name: "dockerfile", Extensions: []string{"dockerfile", "containerfile"}, Structural: EngineTreeSitter, LSPAdapter: ""},
	{Name: "toml", Extensions: []string{".toml"}, Structural: EngineTreeSitter, LSPAdapter: ""},
	{Name: "yaml", Extensions: []string{".yaml", ".yml"}, Structural: EngineTreeSitter, LSPAdapter: ""},
	{Name: "markdown", Extensions: []string{".md", ".markdown"}, Structural: EngineTreeSitter, LSPAdapter: "", PreferStructuralOutline: true},
	{Name: "html", Extensions: []string{".html", ".htm"}, Structural: EngineTreeSitter, LSPAdapter: "vscode-html-language-server", PreferStructuralOutline: true},
	{Name: "ruby", Extensions: []string{".rb", ".rake", ".gemspec", "gemfile", "rakefile"}, Structural: EngineTreeSitter, LSPAdapter: ""},
	{Name: "c", Extensions: []string{".c", ".h"}, Structural: EngineTreeSitter, LSPAdapter: ""},
	{Name: "json", Extensions: []string{".json", ".jsonc"}, Structural: EngineTreeSitter, LSPAdapter: ""},
	{Name: "css", Extensions: []string{".css"}, Structural: EngineTreeSitter, LSPAdapter: ""},
	{Name: "php", Extensions: []string{".php"}, Structural: EngineTreeSitter, LSPAdapter: ""},
	{Name: "scss", Extensions: []string{".scss"}, Structural: EngineTreeSitter, LSPAdapter: ""},
	{Name: "xml", Extensions: []string{".xml", ".xsd", ".xsl"}, Structural: EngineTreeSitter, LSPAdapter: ""},
	{Name: "lua", Extensions: []string{".lua"}, Structural: EngineTreeSitter, LSPAdapter: ""},
	{Name: "cpp", Extensions: []string{".cc", ".cpp", ".cxx", ".hh", ".hpp", ".hxx"}, Structural: EngineTreeSitter, LSPAdapter: ""},
	{Name: "objc", Extensions: []string{".m", ".mm"}, Structural: EngineTreeSitter, LSPAdapter: ""},
	{Name: "dart", Extensions: []string{".dart"}, Structural: EngineTreeSitter, LSPAdapter: ""},

	{Name: "csharp", Extensions: []string{".cs"}, Structural: EngineTreeSitter, LSPAdapter: ""},

	{Name: "elixir", Extensions: []string{".ex", ".exs"}, Structural: EngineTreeSitter, LSPAdapter: ""},

	{Name: "scala", Extensions: []string{".scala", ".sc"}, Structural: EngineTreeSitter, LSPAdapter: ""},

	// Known but NOT YET COVERED by the topology index (EngineNone, no extractor).
	//
	// These rows carry no capability — they exist so that "plumb does not cover
	// this language" is a fact the codebase can state rather than an absence an
	// agent has to infer from an empty Map. Without one, ByPath reports ok=false
	// for the file, which is indistinguishable from a binary blob: the indexer
	// records it with zero symbols and no explanation, file_outline reports an
	// empty outline as a fact about the file rather than a coverage gap, and
	// topology_status has nothing to count.
	//
	// Every consumer that gates on capability already tests Structural !=
	// EngineNone, so adding a row here grants nothing. Wiring a language means
	// flipping its row to EngineTreeSitter and adding its constructor to
	// cli.extractorCtors — the two edits TestBuildExtractorsCoversRegistry pins
	// together.
	//
	// Both single-file-component formats below embed three languages in one file
	// (markup, CSS and JS/TS), which is why neither is a quick extractor to wire
	// even though gotreesitter carries a grammar for each: emitting useful
	// landmarks means descending into the embedded script block, not listing the
	// template's tags. Recognising them is worth doing on its own: .svelte files
	// are the bulk of a Svelte app's sources, and until they had a row plumb
	// could not name the format at all, let alone say it does not index it.
	//
	// In the workspace content sniff and marker tie-breaks, single-file components
	// count toward the typescript / web ecosystem governed by package.json,
	// allowing package.json to win weak-marker ties against static markup (index.html).
	// For routing, fileLanguage continues to report no server until a dedicated
	// adapter (e.g. svelte-language-server) is added, so typescript-language-server
	// is never started on files it cannot parse.
	{Name: "svelte", Extensions: []string{".svelte"}, Structural: EngineNone, LSPAdapter: ""},
	{Name: "vue", Extensions: []string{".vue"}, Structural: EngineNone, LSPAdapter: ""},
}

// Uncovered returns the registry entries for languages plumb recognises but
// does not index (Structural == EngineNone). It is the source for the
// "not covered" report surfaced by topology_status, file_outline and
// session_start, so an agent can route around the gap instead of reading an
// empty Map as an authoritative answer. The returned slice must not be mutated.
func Uncovered() []Language {
	out := make([]Language, 0, len(registry))
	for _, l := range registry {
		if l.Structural == EngineNone {
			out = append(out, l)
		}
	}
	return out
}

// All returns the registry entries. The returned slice must not be mutated.
func All() []Language {
	return registry
}

// ByName returns the Language with the given canonical name, and whether it was found.
func ByName(name string) (Language, bool) {
	for _, l := range registry {
		if l.Name == name {
			return l, true
		}
	}
	return Language{}, false
}

// ByPath returns the Language owning the file, and whether it was found. An
// extension pattern (dot-prefixed, e.g. ".go") matches the file extension; a
// bare filename pattern (e.g. "dockerfile") matches the basename exactly or as
// a dotted prefix/suffix ("Dockerfile", "Dockerfile.prod", "prod.dockerfile"),
// so extensionless files are recognised.
func ByPath(path string) (Language, bool) {
	ext := strings.ToLower(filepath.Ext(path))
	base := strings.ToLower(filepath.Base(path))
	for _, l := range registry {
		for _, e := range l.Extensions {
			if MatchExtPattern(e, ext, base) {
				return l, true
			}
		}
	}
	return Language{}, false
}

// HasChecker reports whether plumb has a checker for the file: a language it
// recognises that names a language server adapter, the source of the
// diagnostics tool's findings. It is false for a recognised language with no
// adapter (svelte, markdown, json: there is nothing to run) and for a file of a
// type langsupport does not recognise, where plumb cannot say either way (gopls
// checks go.mod, which is no registered language). The [quality] analysers add
// nothing here: each targets a language that already names an adapter.
//
// It answers from the registry alone. Whether the adapter's server is running
// for the workspace is a run-time fact this package cannot know.
func HasChecker(path string) bool {
	l, ok := ByPath(path)
	return ok && l.LSPAdapter != ""
}

// MatchExtPattern reports whether a registry-style pattern matches a file's
// extension or basename. Dot-prefixed patterns (".go") match the extension; bare
// patterns ("dockerfile") match the basename exactly or as a dotted
// prefix/suffix ("Dockerfile", "Dockerfile.prod", "prod.dockerfile"). It is the
// single source of truth for this rule, shared with the topology extractor
// matcher so the two cannot drift.
func MatchExtPattern(pat, ext, base string) bool {
	if strings.HasPrefix(pat, ".") {
		return pat == ext
	}
	return base == pat || strings.HasPrefix(base, pat+".") || strings.HasSuffix(base, "."+pat)
}
