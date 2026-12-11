package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/plumbkit/plumb/internal/cache"
	"github.com/plumbkit/plumb/internal/langsupport"
	"github.com/plumbkit/plumb/internal/lsp"
	"github.com/plumbkit/plumb/internal/lsp/protocol"
	"github.com/plumbkit/plumb/internal/paths"
	"github.com/plumbkit/plumb/internal/textfmt"
	"github.com/plumbkit/plumb/internal/topology"
)

var fileOutlineSchema = json.RawMessage(`{
  "type": "object",
  "properties": {
    "uri": {
      "type": "string",
      "description": "Absolute path, file:// URI, or workspace-relative path of the file to outline."
    },
    "include_docs": {
      "type": "boolean",
      "description": "Prepend the first line of each symbol's leading doc comment (// /// /** # styles). Default true.",
      "default": true
    }
  },
  "required": ["uri"],
  "additionalProperties": false
}`)

// outlineMaxBytes caps the file size the outline will read whole. A 2 MiB
// source file is already far larger than the skeleton view is meant for.
const outlineMaxBytes = 2 << 20

// FileOutline returns a token-cheap skeleton of a file: every symbol's
// signature line with its body collapsed, nested by containment, byte-precise.
// It is the "show me the shape of this file in one call" tool — a 2000-line
// file becomes a few hundred tokens.
//
// Symbols come from the language server (documentSymbol) when one answers, and
// from the tree-sitter topology index when the server is cold or absent — so
// the outline still works for files no warm LSP covers. Signatures and doc
// comments are read byte-precise from the file in either case.
//
// Concurrency: Execute is safe for concurrent use.
type FileOutline struct {
	client    lsp.Client
	cache     *cache.Cache
	ttl       time.Duration
	timeout   time.Duration
	topo      topologyStoreFn
	guard     BoundaryGuard
	ws        WorkspaceFn // may be nil; anchors a workspace-relative uri to the pinned root
	contested ContestedFn // may be nil; refuses a relative uri once the pin is contested
}

// NewFileOutline constructs the tool. It shares the documentSymbol cache key
// with the other symbol queries, so a warm outline reuses an existing
// documentSymbol result.
func NewFileOutline(client lsp.Client, c *cache.Cache, ttl, timeout time.Duration) *FileOutline {
	return &FileOutline{client: client, cache: c, ttl: ttl, timeout: timeout}
}

// WithTopologyFallback wires the topology index as the source when the language
// server errors or times out. Returns the tool for chaining.
func (t *FileOutline) WithTopologyFallback(fn topologyStoreFn) *FileOutline {
	t.topo = fn
	return t
}

func (t *FileOutline) WithBoundary(guard BoundaryGuard) *FileOutline {
	t.guard = guard
	return t
}

// WithWorkspace wires the pinned-workspace accessor so a relative uri is
// resolved against the workspace root rather than the daemon's working
// directory. Nil-safe.
func (t *FileOutline) WithWorkspace(ws WorkspaceFn) *FileOutline {
	t.ws = ws
	return t
}

// WithContested wires the contested-pin reporter so a RELATIVE uri is refused
// once the pin is contested (issue #182). Nil-safe.
func (t *FileOutline) WithContested(fn ContestedFn) *FileOutline {
	t.contested = fn
	return t
}

func (*FileOutline) Name() string                 { return "file_outline" }
func (*FileOutline) InputSchema() json.RawMessage { return fileOutlineSchema }
func (*FileOutline) Description() string {
	return "Return a token-cheap skeleton of a file: every function, type, method, class, and " +
		"constant as its signature line with the body collapsed, nested by containment, with " +
		"byte-precise 1-based line ranges. Use it to understand a large file's shape in one call " +
		"without reading it — a 2000-line file becomes a few hundred tokens. Symbols come from the " +
		"language server when available, falling back to the tree-sitter topology index when the " +
		"server is cold or does not cover the file (source is annotated). Set include_docs=false to " +
		"omit leading doc-comment lines."
}

type fileOutlineArgs struct {
	URI         string `json:"uri"`
	IncludeDocs *bool  `json:"include_docs"`
}

// outlineEntry is a symbol normalised from either the LSP tree or the topology
// index. Start/End are 1-based; Depth is the containment nesting level.
type outlineEntry struct {
	Depth int
	Name  string
	Kind  string
	Start int
	End   int
}

type outlineResult struct {
	uri         string
	source      string // "lsp" or "topology"
	lines       []string
	entries     []outlineEntry
	includeDocs bool
}

func (t *FileOutline) Execute(ctx context.Context, raw json.RawMessage) (string, error) {
	a, err := parseFileOutlineArgs(raw)
	if err != nil {
		return "", err
	}
	res, err := t.run(ctx, a)
	if err != nil {
		return "", err
	}
	return formatFileOutline(res, activeTopology(ctx, t.topo)), nil
}

func parseFileOutlineArgs(raw json.RawMessage) (fileOutlineArgs, error) {
	var a fileOutlineArgs
	if err := json.Unmarshal(raw, &a); err != nil {
		return a, fmt.Errorf("file_outline: invalid arguments: %w", err)
	}
	if a.URI == "" {
		return a, badArgument(errors.New("file_outline: uri is required"))
	}
	return a, nil
}

func (t *FileOutline) run(ctx context.Context, a fileOutlineArgs) (*outlineResult, error) {
	var rerr error
	a.URI, rerr = toFileURIAnchored(ctx, a.URI, t.ws, t.contested)
	if rerr != nil {
		return nil, fmt.Errorf("file_outline: %w", rerr)
	}
	path := paths.URIToPath(a.URI)
	if err := t.guard.check(ctx, path); err != nil {
		return nil, fmt.Errorf("file_outline: %w", err)
	}
	lines, err := readSourceLines(path)
	if err != nil {
		return nil, fmt.Errorf("file_outline: %w", err)
	}
	entries, source, err := t.entries(ctx, a.URI)
	if err != nil {
		return nil, err
	}
	includeDocs := a.IncludeDocs == nil || *a.IncludeDocs
	return &outlineResult{uri: a.URI, source: source, lines: lines, entries: entries, includeDocs: includeDocs}, nil
}

// preferStructuralOutline reports whether the file's language prefers the
// topology Map over the LSP for outline-style views (markup like HTML/Markdown,
// whose documentSymbol is too noisy — a node per tag and attribute — to serve
// as an outline). The LSP remains the source for hover/diagnostics.
func preferStructuralOutline(uri string) bool {
	lang, ok := langsupport.ByPath(paths.URIToPath(uri))
	return ok && lang.PreferStructuralOutline
}

// uncoveredOutlineNote explains an empty outline when the cause is that plumb
// has no extractor for the file's language, and returns "" for every other
// empty outline (a genuinely symbol-free file, an unrecognised type).
//
// This is the sharpest instance of the silent-empty answer: "(no symbols)" for a
// 400-line Rails model is indistinguishable from the same output for an empty
// file, so an agent has no way to tell a limitation from a fact and will trust
// the emptiness. Naming the language and pointing at the tools that DO work on
// it turns a dead end into a route.
func uncoveredOutlineNote(uri string) string {
	lang, ok := uncoveredLanguage(uri)
	if !ok {
		return ""
	}
	return fmt.Sprintf("plumb has no structural extractor for %s, so the Map holds no symbols for this "+
		"file — this is a coverage gap, NOT an empty file.\n"+
		"Use read_file, or search_in_files for an exact scan; a language server, if one is "+
		"attached for %s, still answers hover and definition queries.\n", lang.Name, lang.Name)
}

// uncoveredLanguage returns the language plumb recognises for uri but has no
// structural extractor for (Structural == EngineNone), and whether it is one.
func uncoveredLanguage(uri string) (langsupport.Language, bool) {
	lang, ok := langsupport.ByPath(paths.URIToPath(uri))
	return lang, ok && lang.Structural == langsupport.EngineNone
}

// outlineSource is the source named in the header. An outline with no symbols for
// a language plumb has no extractor for came from no source: the Map holds
// nothing, and a language server that answered at all (one for another language,
// as no adapter exists for this one) said nothing. Calling that "lsp" reads as a
// server's verdict on the file, which the coverage-gap note beneath it contradicts.
func outlineSource(res *outlineResult) string {
	if len(res.entries) > 0 {
		return res.source
	}
	if _, uncovered := uncoveredLanguage(res.uri); uncovered {
		return "none"
	}
	return res.source
}

// entries resolves the file's symbols, preferring the language server and
// falling back to the topology index when it errors or times out. For markup
// languages flagged PreferStructuralOutline, the Map is consulted FIRST (the
// LSP outline is unusably noisy), falling through to the LSP only when the Map
// has nothing.
func (t *FileOutline) entries(ctx context.Context, uri string) ([]outlineEntry, string, error) {
	if preferStructuralOutline(uri) {
		if e, ok := t.topologyEntries(ctx, uri); ok {
			return e, "topology", nil
		}
		// Map empty/unavailable — fall through to the LSP path below.
	}
	// lspCtx bounds ONLY the server attempt, and always ends strictly inside the
	// caller's budget. Every topologyEntries call below deliberately takes ctx:
	// the Map fallback needs a LIVE context to parse and query on, and it needs
	// time left in which to do it — withLSPDeadline gave the server the whole
	// budget whenever the caller had already set a deadline, so a caller whose
	// patience equalled the tool's could never observe the fallback.
	lspCtx, cancel, granted := withFallbackLSPDeadline(ctx, t.timeout)
	defer cancel()
	syms, lspErr := t.lspSymbols(lspCtx, uri)
	if lspErr == nil {
		var out []outlineEntry
		flattenLSPSymbols(syms, 0, &out)
		if len(out) > 0 {
			return out, "lsp", nil
		}
		// The server answered but found nothing — typically a file type the
		// workspace LSP does not own (an .html in a Go workspace). Fall back to
		// the structural Map, which indexes every language regardless of which
		// LSP is attached.
		if e, ok := t.topologyEntries(ctx, uri); ok {
			return e, "topology", nil
		}
		return out, "lsp", nil
	}
	if IsWorkspaceBoundaryError(lspErr) {
		return nil, "", lspErr
	}
	if e, ok := t.topologyEntries(ctx, uri); ok {
		return e, "topology", nil
	}
	return nil, "", lspTimeoutErr("file_outline", attemptBudget(granted, t.timeout), lspErr)
}

// lspSymbols queries the document symbols for uri. ctx is the caller's
// ALREADY-BOUNDED server-attempt context (see entries) — this function must not
// impose its own, or the attempt would consume the fallback's headroom.
func (t *FileOutline) lspSymbols(ctx context.Context, uri string) ([]protocol.DocumentSymbol, error) {
	key := uri + ":docSymbols"
	if t.cache != nil {
		if v, ok := t.cache.Get(key); ok {
			return v.([]protocol.DocumentSymbol), nil
		}
	}
	syms, err := t.client.DocumentSymbols(ctx, protocol.DocumentSymbolParams{
		TextDocument: protocol.TextDocumentIdentifier{URI: uri},
	})
	if err != nil {
		return nil, err
	}
	if t.cache != nil {
		t.cache.Set(key, syms, t.ttl)
	}
	return syms, nil
}

func (t *FileOutline) topologyEntries(ctx context.Context, uri string) ([]outlineEntry, bool) {
	store := activeTopology(ctx, t.topo)
	if store == nil {
		return nil, false
	}
	nodes, err := store.SymbolsInFile(ctx, uri)
	if err != nil || len(nodes) == 0 {
		return nil, false
	}
	return nestByRange(nodes), true
}

// flattenLSPSymbols walks the documentSymbol tree into depth-tagged entries.
func flattenLSPSymbols(syms []protocol.DocumentSymbol, depth int, out *[]outlineEntry) {
	for _, s := range syms {
		*out = append(*out, outlineEntry{
			Depth: depth,
			Name:  s.Name,
			Kind:  symbolKindName(s.Kind),
			Start: int(s.Range.Start.Line) + 1,
			End:   int(s.Range.End.Line) + 1,
		})
		flattenLSPSymbols(s.Children, depth+1, out)
	}
}

// nestByRange infers containment depth from line spans: a symbol nested wholly
// inside another's range is a child. The topology index returns a flat node
// list, so this reconstructs the tree the LSP path gets for free.
func nestByRange(nodes []topology.Node) []outlineEntry {
	type span struct {
		name       string
		kind       string
		start, end int
	}
	spans := make([]span, 0, len(nodes))
	for _, n := range nodes {
		end := max(n.EndLine, n.StartLine)
		spans = append(spans, span{name: n.Name, kind: string(n.Kind), start: n.StartLine, end: end})
	}
	sort.SliceStable(spans, func(i, j int) bool {
		if spans[i].start != spans[j].start {
			return spans[i].start < spans[j].start
		}
		return spans[i].end > spans[j].end
	})
	out := make([]outlineEntry, 0, len(spans))
	var stack []span // enclosing, multi-line spans only
	for _, s := range spans {
		for len(stack) > 0 {
			top := stack[len(stack)-1]
			if top.start <= s.start && s.end <= top.end && top.end > top.start {
				break
			}
			stack = stack[:len(stack)-1]
		}
		out = append(out, outlineEntry{Depth: len(stack), Name: s.name, Kind: s.kind, Start: s.start, End: s.end})
		if s.end > s.start {
			stack = append(stack, s)
		}
	}
	return out
}

func readSourceLines(path string) ([]string, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if info.IsDir() {
		return nil, badArgument(fmt.Errorf("%q is a directory — use find_files to browse directories", path))
	}
	if info.Size() > outlineMaxBytes {
		return nil, fmt.Errorf("file too large for an outline (%d bytes > %d)", info.Size(), outlineMaxBytes)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return strings.Split(string(b), "\n"), nil
}

func formatFileOutline(res *outlineResult, store *topology.Store) string {
	var sb strings.Builder
	// The outline is only as good as the index it came from: when the source is the
	// topology index and that index's last cycle failed, say so here, in the same
	// wording every other topology-backed answer uses. A file_outline that
	// silently dropped recent symbols is the absence answer with a straight face.
	stale := ""
	if res.source == "topology" {
		stale = staleIndexSuffixFor(store, time.Now())
	}
	fmt.Fprintf(&sb, "Outline of %s — %d symbols (source=%s)%s\n", res.uri, len(res.entries), outlineSource(res), stale)
	sb.WriteString("Signatures shown; bodies collapsed. Line ranges are 1-based.\n\n")
	if len(res.entries) == 0 {
		sb.WriteString("(no symbols)\n")
		if note := uncoveredOutlineNote(res.uri); note != "" {
			sb.WriteString("\n")
			sb.WriteString(note)
		}
		return sb.String()
	}
	for _, e := range res.entries {
		indent := strings.Repeat("  ", e.Depth)
		if res.includeDocs {
			if doc := docCommentAbove(res.lines, e.Start); doc != "" {
				fmt.Fprintf(&sb, "%s· %s\n", indent, doc)
			}
		}
		sig := signatureAt(res.lines, e.Start)
		if sig == "" {
			sig = e.Name
		}
		fmt.Fprintf(&sb, "%s%s  [%s %s]\n", indent, sig, e.Kind, lineSpan(e.Start, e.End))
	}
	return sb.String()
}

func lineSpan(start, end int) string {
	if end > start {
		return fmt.Sprintf("L%d-%d", start, end)
	}
	return fmt.Sprintf("L%d", start)
}

// signatureAt returns the declaration at the symbol's start line with the body
// stripped: the first non-blank line, extended across continuation lines while
// parentheses stay unbalanced (multi-line signatures), truncated at the body
// opener `{`.
func signatureAt(lines []string, start int) string {
	idx := start - 1
	for idx >= 0 && idx < len(lines) && strings.TrimSpace(lines[idx]) == "" {
		idx++
	}
	if idx < 0 || idx >= len(lines) {
		return ""
	}
	parts := []string{strings.TrimSpace(lines[idx])}
	open := parenBalance(parts[0])
	for n := 1; open > 0 && idx+n < len(lines) && n < 4; n++ {
		next := strings.TrimSpace(lines[idx+n])
		parts = append(parts, next)
		open += parenBalance(next)
	}
	sig := strings.Join(parts, " ")
	if i := strings.IndexByte(sig, '{'); i >= 0 {
		sig = strings.TrimSpace(sig[:i])
	}
	sig = textfmt.ClampBytes(sig, 160)
	return sig
}

func parenBalance(s string) int {
	return strings.Count(s, "(") - strings.Count(s, ")")
}

// docCommentAbove returns the first line of a contiguous comment block directly
// above the symbol (// /// /** * # styles), with its marker stripped. Returns
// "" when the preceding line is not a comment.
func docCommentAbove(lines []string, start int) string {
	idx := start - 2 // line directly above the declaration (0-based)
	var block []string
	for idx >= 0 {
		s := strings.TrimSpace(lines[idx])
		if !isCommentLine(s) {
			break
		}
		block = append(block, s)
		idx--
	}
	if len(block) == 0 {
		return ""
	}
	top := stripCommentMarker(block[len(block)-1]) // topmost line of the block
	top = textfmt.ClampBytes(top, 100)
	return top
}

func stripCommentMarker(s string) string {
	for _, p := range []string{"///", "/**", "/*", "//", "*/", "*", "#"} {
		if strings.HasPrefix(s, p) {
			s = strings.TrimPrefix(s, p)
			break
		}
	}
	return strings.TrimSpace(strings.TrimSuffix(s, "*/"))
}
