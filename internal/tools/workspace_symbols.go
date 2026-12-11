package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/plumbkit/plumb/internal/answer"
	"github.com/plumbkit/plumb/internal/cache"
	"github.com/plumbkit/plumb/internal/langsupport"
	"github.com/plumbkit/plumb/internal/lsp"
	"github.com/plumbkit/plumb/internal/lsp/protocol"
	"github.com/plumbkit/plumb/internal/topology"
)

var workspaceSymbolsSchema = json.RawMessage(`{
  "type": "object",
  "properties": {
    "query": {
      "type": "string",
      "description": "Symbol name or substring to search for (case-insensitive)"
    },
    "uri": {
      "type": "string",
      "description": "Optional: restrict the search to this ONE document (absolute path, file:// URI, or workspace-relative path). Omit it to search the whole workspace."
    }
  },
  "required": ["query"],
  "additionalProperties": false
}`)

// WorkspaceSymbols searches for symbols by name across the entire workspace,
// or — when a uri is given — within that one document.
type WorkspaceSymbols struct {
	client  lsp.Client
	cache   *cache.Cache
	ttl     time.Duration
	timeout time.Duration
	// ws resolves the pinned workspace root and serves BOTH modes, in two
	// distinct ways: the workspace-wide search filters results to the root
	// (dropping dependency-cache and stdlib hits), while a uri-scoped call
	// anchors a workspace-relative uri against it. Nil-safe — no filtering, no
	// anchoring.
	ws        WorkspaceFn
	contested ContestedFn // may be nil; refuses a relative uri once the pin is contested
	topo      topologyStoreFn
	warmup    LSPWarmupFn // may be nil; distinguishes a warming server from an unavailable one in the fallback note
	xcode     XcodeHintFn
	proof     XcodeProofFn
}

// WithXcodeHint wires guidance for empty SourceKit-LSP results in bare Xcode projects.
func (t *WorkspaceSymbols) WithXcodeHint(fn XcodeHintFn) *WorkspaceSymbols {
	t.xcode = fn
	return t
}

// WithXcodeProof records non-empty SourceKit-LSP workspace-symbol results.
func (t *WorkspaceSymbols) WithXcodeProof(fn XcodeProofFn) *WorkspaceSymbols {
	t.proof = fn
	return t
}

// WithTopologyFallback wires the topology index as a fallback for when the
// language server errors or times out. Returns the tool for chaining.
func (t *WorkspaceSymbols) WithTopologyFallback(fn topologyStoreFn) *WorkspaceSymbols {
	t.topo = fn
	return t
}

// WithLSPWarmup wires the warm-up probe so the topology-fallback note says
// "still warming — retry shortly" instead of "LSP unavailable" while the
// primary server's handshake completes. Nil-safe; returns the tool for chaining.
func (t *WorkspaceSymbols) WithLSPWarmup(fn LSPWarmupFn) *WorkspaceSymbols {
	t.warmup = fn
	return t
}

// WithContested wires the contested-pin reporter so a RELATIVE uri is refused
// once the pin is contested (issue #182). Nil-safe.
func (t *WorkspaceSymbols) WithContested(fn ContestedFn) *WorkspaceSymbols {
	t.contested = fn
	return t
}

// NewWorkspaceSymbols creates a WorkspaceSymbols tool. ws may be nil, in
// which case no workspace-scoping filter is applied.
func NewWorkspaceSymbols(client lsp.Client, c *cache.Cache, ttl, timeout time.Duration, ws WorkspaceFn) *WorkspaceSymbols {
	return &WorkspaceSymbols{client: client, cache: c, ttl: ttl, timeout: timeout, ws: ws}
}

func (t *WorkspaceSymbols) Name() string                 { return "workspace_symbols" }
func (t *WorkspaceSymbols) InputSchema() json.RawMessage { return workspaceSymbolsSchema }
func (t *WorkspaceSymbols) Description() string {
	return "Search for symbols (functions, types, variables, constants) by name or substring across the entire workspace — instant, uses the LSP index. " +
		"Pass uri to restrict the search to that one document instead. " +
		"Returns names, kinds, and source locations."
}

type workspaceSymbolsArgs struct {
	Query string `json:"query"`
	URI   string `json:"uri"`
}

// topologyFallback answers a workspace-wide symbol search from the topology
// index. ok is false when topology is unavailable or returns nothing, so the
// caller surfaces the original LSP error instead of an empty index result.
func (t *WorkspaceSymbols) topologyFallback(ctx context.Context, reason symbolFallbackReason, waited time.Duration, query string) (string, bool) {
	store := activeTopology(ctx, t.topo)
	if store == nil {
		return "", false
	}
	results, err := store.Search(ctx, query, topology.SearchOpts{Limit: 100})
	if err != nil || len(results) == 0 {
		return "", false
	}
	nodes := make([]topology.Node, 0, len(results))
	for _, r := range results {
		nodes = append(nodes, r.Node)
	}
	// The workspace-wide search has no single target file, so the warm-up probe
	// inspects the connection primary (empty uri).
	note := topologyFallbackNoteWhen(reason, activeTopology(ctx, t.topo), t.warmup, "", waited)
	return formatTopologyMatches(note, fmt.Sprintf("Found %d symbol(s) matching %q", len(nodes), query), nodes), true
}

// topologyFillTreeSitter supplements an empty-but-no-error LSP result with index
// hits for tree-sitter-backed languages. Lazy servers (zls and the other
// on-demand indexers) only return workspace/symbol hits for files they have
// already analysed, so a freshly-attached session legitimately returns [] for a
// symbol that exists — short-circuiting "No symbols found" when the Map knows it.
// Native-AST languages (Go via gopls, which indexes the whole workspace eagerly)
// are excluded: an empty authoritative answer there must not be supplanted by
// approximate index matches.
func (t *WorkspaceSymbols) topologyFillTreeSitter(ctx context.Context, query string) (string, bool) {
	store := activeTopology(ctx, t.topo)
	if store == nil {
		return "", false
	}
	results, err := store.Search(ctx, query, topology.SearchOpts{Limit: 100})
	if err != nil || len(results) == 0 {
		return "", false
	}
	nodes := make([]topology.Node, 0, len(results))
	for _, r := range results {
		if lang, ok := langsupport.ByName(r.Node.Language); ok && lang.Structural == langsupport.EngineTreeSitter {
			nodes = append(nodes, r.Node)
		}
	}
	if len(nodes) == 0 {
		return "", false
	}
	return formatTopologyFill(activeTopology(ctx, t.topo), fmt.Sprintf("Found %d symbol(s) matching %q", len(nodes), query), nodes), true
}

func hasSwiftWorkspaceSymbol(symbols []protocol.SymbolInformation) bool {
	for _, symbol := range symbols {
		if strings.HasSuffix(strings.ToLower(symbol.Location.URI), ".swift") {
			return true
		}
	}
	return false
}

// uriScoped anchors the uri and answers the one-file query; on a contested
// connection a relative uri is refused before anchoring.
func (t *WorkspaceSymbols) uriScoped(ctx context.Context, uri, query string) (string, error) {
	anchored, err := toFileURIAnchored(ctx, uri, t.ws, t.contested)
	if err != nil {
		return "", fmt.Errorf("workspace_symbols: %w", err)
	}
	return t.inFile(ctx, anchored, query)
}

func (t *WorkspaceSymbols) Execute(ctx context.Context, args json.RawMessage) (string, error) {
	var a workspaceSymbolsArgs
	if err := json.Unmarshal(args, &a); err != nil {
		return "", fmt.Errorf("workspace_symbols: invalid arguments: %w", err)
	}
	if a.Query == "" {
		return "", errors.New("workspace_symbols: query must not be empty")
	}
	if a.URI != "" {
		return t.uriScoped(ctx, a.URI, a.Query)
	}

	key := "wsSymbols:" + a.Query
	if t.cache != nil {
		if v, ok := t.cache.Get(key); ok {
			return v.(string), nil
		}
	}

	// The attempt is bounded strictly inside the caller's budget so the Map
	// fallback below — which runs on the live ctx, not lspCtx — has time left to
	// answer in. withLSPDeadline handed the server the whole budget whenever the
	// caller had already set a deadline.
	lspCtx, cancel, granted := withFallbackLSPDeadline(ctx, t.timeout)
	defer cancel()
	syms, err := t.client.WorkspaceSymbols(lspCtx, protocol.WorkspaceSymbolParams{Query: a.Query})
	if err != nil {
		waited := attemptBudget(granted, t.timeout)
		if out, ok := t.topologyFallback(ctx, lspFallbackReason(lspCtx), waited, a.Query); ok {
			return out, nil
		}
		return "", lspTimeoutErr("workspace_symbols", waited, err)
	}

	// Drop dependency-cache and stdlib hits so results stay focused on the
	// user's own code.
	worktreeHits := 0
	if t.ws != nil {
		syms, worktreeHits = keepWorkspaceSymbols(syms, t.ws(ctx))
	}

	recordXcodeProof(ctx, t.proof, hasSwiftWorkspaceSymbol(syms))
	var result string
	if len(syms) == 0 {
		if out, ok := t.topologyFillTreeSitter(ctx, a.Query); ok {
			return out, nil
		}
		result = appendXcodeHint(ctx, fmt.Sprintf("No symbols found matching %q.", a.Query), "", t.xcode)
	} else {
		result = formatWorkspaceSymbols(a.Query, syms)
	}
	if worktreeHits > 0 {
		result += fmt.Sprintf("\n(%d match(es) inside linked git worktrees under the workspace left out: "+
			"search from a worktree's own workspace to see its copy.)\n", worktreeHits)
	}

	if t.cache != nil {
		t.cache.Set(key, result, t.ttl)
	}
	return result, nil
}

// keepWorkspaceSymbols keeps the symbols inside ws and outside every linked
// worktree nested under it, and counts the ones dropped for being in such a
// worktree (dependency-cache and out-of-workspace hits are dropped silently, as
// before).
func keepWorkspaceSymbols(syms []protocol.SymbolInformation, ws string) (kept []protocol.SymbolInformation, worktreeHits int) {
	worktrees := newLinkedWorktreeFilter(ws)
	kept = syms[:0]
	for _, s := range syms {
		switch {
		case !isInWorkspace(s.Location.URI, ws):
		case worktrees.contains(s.Location.URI):
			worktreeHits++
		default:
			kept = append(kept, s)
		}
	}
	return kept, worktreeHits
}

// maxWorkspaceSymbols caps the listed matches. Language servers match fuzzily,
// so a precise query ("hibernateEntry") came back as 516 matches and 65 KB, the
// one wanted on the first line and the rest noise an agent cannot use.
const maxWorkspaceSymbols = 50

// formatWorkspaceSymbols lists syms, exact-name matches first and then in the
// server's own order (its ranking), capped at maxWorkspaceSymbols with a count
// of what was left out.
func formatWorkspaceSymbols(query string, syms []protocol.SymbolInformation) string {
	ordered := make([]protocol.SymbolInformation, 0, len(syms))
	for _, s := range syms {
		if namesExactly(s.Name, query) {
			ordered = append(ordered, s)
		}
	}
	exact := len(ordered)
	for _, s := range syms {
		if !namesExactly(s.Name, query) {
			ordered = append(ordered, s)
		}
	}
	var sb strings.Builder
	fmt.Fprintf(&sb, "Found %d symbol(s) matching %q", len(syms), query)
	if exact > 0 {
		fmt.Fprintf(&sb, " (%d named exactly %q, listed first)", exact, query)
	}
	sb.WriteString(":\n\n")
	shown := ordered
	if len(shown) > maxWorkspaceSymbols {
		shown = shown[:maxWorkspaceSymbols]
	}
	for _, s := range shown {
		fmt.Fprintf(&sb, "- %s (%s) at %s:%d\n",
			s.Name, symbolKindName(s.Kind),
			s.Location.URI, s.Location.Range.Start.Line+1)
	}
	var cut answer.Cut
	if rest := len(ordered) - len(shown); rest > 0 {
		what := "fuzzy match(es)"
		if exactLeft := exact - len(shown); exactLeft > 0 {
			what = fmt.Sprintf("match(es), %d of them named exactly,", exactLeft)
		}
		fmt.Fprintf(&sb, "\n(%d more %s not listed: use a more specific query, or pass uri to search one file.)\n", rest, what)
		cut = answer.Cut{
			Unit: "symbols", Shown: len(shown), Total: len(ordered),
			Regrow: "a more specific query, or uri to search one file", Narrow: []string{"query", "uri"},
		}
	}
	return withTruncationBanner(sb.String(), cut)
}

// namesExactly reports whether a symbol is the one query names, ignoring case
// as the search itself does: by its own name (`Start` for `pkg.Server.Start`,
// `foo` for Swift's `foo(a:)`), by its whole name, or by a qualified tail of
// it (`Server.Start`).
func namesExactly(name, query string) bool {
	if strings.EqualFold(symbolShortName(name), query) {
		return true
	}
	if qualifiedTail(name, query) {
		return true
	}
	// Box.foo names Box.foo(a:), as foo does.
	i := strings.IndexByte(name, '(')
	return i > 0 && qualifiedTail(name[:i], query)
}

// qualifiedTail reports whether query is name, or a dotted tail of it, case
// ignored.
func qualifiedTail(name, query string) bool {
	n := len(name) - len(query)
	return n >= 0 && (n == 0 || name[n-1] == '.') && strings.EqualFold(name[n:], query)
}

// symbolShortName is a symbol's own name without its package or receiver
// qualifier: gopls answers "pkg.Type.Method" and "Type.Method".
func symbolShortName(name string) string {
	if i := strings.IndexByte(name, '('); i > 0 {
		name = name[:i] // Swift's foo(a:b:)
	}
	if i := strings.LastIndexByte(name, '.'); i >= 0 {
		return name[i+1:]
	}
	return name
}

// inFile serves the uri-scoped mode: a single-document symbol search over the
// language server's documentSymbol tree, with the topology index as the
// fallback when the server errors or times out.
func (t *WorkspaceSymbols) inFile(ctx context.Context, uri, query string) (string, error) {
	lspCtx, cancel, granted := withFallbackLSPDeadline(ctx, t.timeout)
	defer cancel()
	waited := attemptBudget(granted, t.timeout)
	out, err := t.inDocument(lspCtx, uri, query, waited)
	if err != nil {
		if IsWorkspaceBoundaryError(err) {
			return "", err
		}
		if fb, ok := t.topologyFallbackInFile(ctx, lspFallbackReason(lspCtx), waited, uri, query); ok {
			return fb, nil
		}
		return "", err
	}
	return out, nil
}

// topologyFallbackInFile answers an in-file symbol search from the topology
// index. ok is false when topology is unavailable or has not indexed the file,
// so the caller surfaces the original LSP error instead. It is the file-scoped
// counterpart of topologyFallback, which searches the whole index.
func (t *WorkspaceSymbols) topologyFallbackInFile(ctx context.Context, reason symbolFallbackReason, waited time.Duration, uri, query string) (string, bool) {
	store := activeTopology(ctx, t.topo)
	if store == nil {
		return "", false
	}
	nodes, err := store.SymbolsInFile(ctx, uri)
	if err != nil || len(nodes) == 0 {
		return "", false
	}
	matches := filterTopologyByName(nodes, query)
	note := topologyFallbackNoteWhen(reason, activeTopology(ctx, t.topo), t.warmup, uri, waited)
	return formatTopologyMatches(note, fmt.Sprintf("Symbols matching %q in %s", query, uri), matches), true
}

// inDocument answers an in-file query from the server's documentSymbol tree.
// ctx is the ALREADY-BOUNDED server-attempt context (see inFile); waited is the
// budget it carries, quoted when the server misses it.
func (t *WorkspaceSymbols) inDocument(ctx context.Context, uri, query string, waited time.Duration) (string, error) {
	// Cache the full symbol list per document; filtering is client-side.
	key := uri + ":docSymbols"
	var syms []protocol.DocumentSymbol

	if t.cache != nil {
		if v, ok := t.cache.Get(key); ok {
			syms = v.([]protocol.DocumentSymbol)
		}
	}
	if syms == nil {
		var err error
		syms, err = t.client.DocumentSymbols(ctx, protocol.DocumentSymbolParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: uri},
		})
		if err != nil {
			return "", lspTimeoutErr("workspace_symbols", waited, err)
		}
		if t.cache != nil {
			t.cache.Set(key, syms, t.ttl)
		}
	}

	if len(syms) == 0 {
		// Server answered empty — fall back to the structural Map for file types
		// the workspace LSP does not cover (e.g. .html in a Go repo). The server
		// DID answer here, so no attempt budget was missed and the banner keeps
		// its historical wording.
		if fb, ok := t.topologyFallbackInFile(ctx, fallbackNotUsed, 0, uri, query); ok {
			return fb, nil
		}
	}
	matches := flatFilterSymbols(syms, query)
	if len(matches) == 0 {
		return fmt.Sprintf("No symbols matching %q in %s.", query, uri), nil
	}
	var sb strings.Builder
	fmt.Fprintf(&sb, "Symbols matching %q in %s:\n\n", query, uri)
	for _, s := range matches {
		fmt.Fprintf(&sb, "- %s (%s) at line %d\n",
			s.Name, symbolKindName(s.Kind), s.Range.Start.Line+1)
	}
	return sb.String(), nil
}
