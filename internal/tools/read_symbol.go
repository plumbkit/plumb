package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/plumbkit/plumb/internal/cache"
	"github.com/plumbkit/plumb/internal/lsp"
	"github.com/plumbkit/plumb/internal/lsp/protocol"
)

var readSymbolSchema = json.RawMessage(`{
  "type": "object",
  "properties": {
    "path": {
      "type": "string",
      "description": "Absolute path, file:// URI, or workspace-relative path of the file containing the symbol"
    },
    "uri": {
      "type": "string",
      "description": "Alias for path (absolute path, file:// URI, or workspace-relative path). Used only when path is omitted."
    },
    "name": {
      "type": "string",
      "description": "Exact symbol name. Accepts plain name (e.g. \"handleConn\") or dotted ReceiverType.MethodName form (e.g. \"Model.renderDashboard\")."
    }
  },
  "required": ["name"],
  "additionalProperties": false
}`)

// ReadSymbol returns the source body of a named symbol in one call,
// collapsing the file_outline + read_file two-round-trip pattern.
// When multiple symbols share the name, all matches are returned.
// The mtime header matches read_file so callers can pass it as expected_mtime.
//
// Concurrency: Execute is safe for concurrent use.
type ReadSymbol struct {
	client       lsp.Client
	cache        *cache.Cache
	ttl          time.Duration
	timeout      time.Duration
	tracker      *ReadTracker
	readsFor     func(ctx context.Context) *ReadTracker // per-agent resolver; overrides tracker
	topo         topologyStoreFn
	warmup       LSPWarmupFn // may be nil; distinguishes a warming server from an unavailable one in the fallback note
	guard        BoundaryGuard
	clientNameFn func() string                                 // may be nil; gates the edit-lane hint to conflict-prone clients
	outsideFn    func(ctx context.Context, path string) string // may be nil; returns the CALLER's root label when the path is outside its workspace
	ws           WorkspaceFn                                   // may be nil; anchors a workspace-relative path/uri to the pinned root
	contested    ContestedFn                                   // may be nil; refuses a relative path/uri once the connection's pin is contested
}

func NewReadSymbol(client lsp.Client, c *cache.Cache, ttl, timeout time.Duration, tracker *ReadTracker) *ReadSymbol {
	return &ReadSymbol{client: client, cache: c, ttl: ttl, timeout: timeout, tracker: tracker}
}

// WithReadsFor wires a per-call ReadTracker resolver: on a shared
// connection each logical agent records its reads against its own tracker.
func (t *ReadSymbol) WithReadsFor(fn func(ctx context.Context) *ReadTracker) *ReadSymbol {
	t.readsFor = fn
	return t
}

// readTracker resolves the ReadTracker for this call.
func (t *ReadSymbol) readTracker(ctx context.Context) *ReadTracker {
	if t.readsFor != nil {
		if r := t.readsFor(ctx); r != nil {
			return r
		}
	}
	return t.tracker
}

// ReadDeps implements readRecordingTool (see read_deps.go). read_symbol has
// no WriteTracker dependency — it never renders a concurrent-edit-on-read
// warning — so writes reports writesNotApplicable rather than a false wiring
// gap.
func (t *ReadSymbol) ReadDeps() (tracker, readsFor, writes, client bool) {
	return t.tracker != nil, t.readsFor != nil, writesNotApplicable, t.clientNameFn != nil
}

// WithTopologyFallback wires the topology index so read_symbol can locate the
// symbol from a fresh tree-sitter parse when the language server is
// unavailable. Nil-safe; returns the tool for chaining.
func (t *ReadSymbol) WithTopologyFallback(fn topologyStoreFn) *ReadSymbol {
	t.topo = fn
	return t
}

// WithLSPWarmup wires the warm-up probe so the topology-fallback note says
// "still warming — retry shortly" instead of "LSP unavailable" while the
// server's handshake completes. Nil-safe; returns the tool for chaining.
func (t *ReadSymbol) WithLSPWarmup(fn LSPWarmupFn) *ReadSymbol {
	t.warmup = fn
	return t
}

func (t *ReadSymbol) WithBoundary(guard BoundaryGuard) *ReadSymbol {
	t.guard = guard
	return t
}

// WithWorkspace wires the pinned-workspace accessor so a relative path/uri is
// resolved against the workspace root rather than the daemon's working
// directory. Nil-safe.
func (t *ReadSymbol) WithWorkspace(ws WorkspaceFn) *ReadSymbol {
	t.ws = ws
	return t
}

// WithContested wires the connection's contested-pin reporter so a RELATIVE
// path/uri is refused once the pin is contested (issue #182). Nil-safe.
func (t *ReadSymbol) WithContested(fn ContestedFn) *ReadSymbol {
	t.contested = fn
	return t
}

// WithClient wires the MCP client-name accessor so read_symbol can append the
// edit-lane hint only for clients whose native Edit tool conflicts with plumb's
// read-state (see edit_lane.go). read_symbol returns a symbol body the agent is
// about to edit, so it is as much an edit precursor as read_file. Nil-safe;
// without it no hint is emitted.
func (t *ReadSymbol) WithClient(fn func() string) *ReadSymbol {
	t.clientNameFn = fn
	return t
}

// WithOutsideLabel wires an accessor returning a root label when a path lies
// outside the CALLER's workspace (read-only dependency or configured read root),
// so read_symbol can annotate out-of-workspace reads as not editable. It takes
// the caller's context because the roots are the calling agent's own. Nil-safe.
func (t *ReadSymbol) WithOutsideLabel(fn func(ctx context.Context, path string) string) *ReadSymbol {
	t.outsideFn = fn
	return t
}

func (t *ReadSymbol) outsideLabel(ctx context.Context, path string) string {
	if t.outsideFn == nil {
		return ""
	}
	return t.outsideFn(ctx, path)
}

func (t *ReadSymbol) Name() string                 { return "read_symbol" }
func (t *ReadSymbol) InputSchema() json.RawMessage { return readSymbolSchema }
func (t *ReadSymbol) Description() string {
	return "Read the source body of a named symbol (function, method, type) in one call. " +
		"Accepts plain name or dotted ReceiverType.MethodName form. " +
		"Returns all matches when the name is ambiguous. " +
		"Each body line carries a display-only 1-based file line-number gutter ('<n>\\t', cat -n style) " +
		"— strip it before reusing a line as an edit_file old_string. " +
		"Falls back to a tree-sitter parse when the language server is cold or absent."
}

type readSymbolArgs struct {
	Path string `json:"path"`
	URI  string `json:"uri"`
	Name string `json:"name"`
}

func (t *ReadSymbol) Execute(ctx context.Context, raw json.RawMessage) (string, error) {
	a, err := parseReadSymbolArgs(raw)
	if err != nil {
		return "", badArgument(err)
	}
	fpath, uri, err := resolveReadSymbolPaths(ctx, a.Path, t.ws, t.contested)
	if err != nil {
		return "", fmt.Errorf("read_symbol: %w", err)
	}
	if err := t.guard.check(ctx, fpath); err != nil {
		return "", fmt.Errorf("read_symbol: %w", err)
	}
	// The fallback paths below deliberately take ctx, NOT lspCtx: lspCtx is spent
	// once the server misses its attempt budget, and a fresh tree-sitter parse
	// cannot start on an expired context. See withFallbackLSPDeadline.
	lspCtx, cancel, waited := withFallbackLSPDeadline(ctx, t.timeout)
	defer cancel()
	syms, err := t.fetchReadSymbolSymbols(lspCtx, uri, waited)
	if err != nil {
		if fb, ok := t.topologyReadFallback(ctx, lspFallbackReason(lspCtx), waited, fpath, uri, a.Name); ok {
			return fb, nil
		}
		return "", err
	}
	matches := resolveSymbolsByName(syms, a.Name)
	if len(matches) == 0 {
		// The LSP answered but did not resolve the name (commonly a cold server
		// with an incomplete symbol tree). Try the structural Map before giving
		// up, so it resolves what the LSP missed. The server DID answer here, so
		// no attempt budget was missed and the banner keeps its historical
		// wording.
		if fb, ok := t.topologyReadFallback(ctx, fallbackNotUsed, 0, fpath, uri, a.Name); ok {
			return fb, nil
		}
		return t.noSymbolMessage(ctx, a.Name, fpath, syms), nil
	}
	return t.formatReadSymbolResult(ctx, fpath, a.Name, matches, nil, fileSnapshot{})
}

// topologyReadFallback locates the named symbol from a fresh tree-sitter parse
// when the language server cannot answer, and reads its source the same way the
// LSP path does. ok is false when topology is unavailable or has no match, so
// the caller surfaces the original LSP error.
func (t *ReadSymbol) topologyReadFallback(ctx context.Context, reason symbolFallbackReason, waited time.Duration, fpath, uri, name string) (string, bool) {
	nodes, ok := freshTopologyNodes(ctx, t.topo, uri)
	if !ok {
		return "", false
	}
	matchNodes := topologyNodesByName(nodes, name)
	if len(matchNodes) == 0 {
		return "", false
	}
	// The symbol ranges are computed from these very lines, so the version the read
	// records is theirs.
	lines, snap, err := snapshotLines(fpath)
	if err != nil {
		return "", false
	}
	matches := make([]protocol.DocumentSymbol, 0, len(matchNodes))
	for _, n := range matchNodes {
		matches = append(matches, nodeToDocSymbol(n, lines))
	}
	out, err := t.formatReadSymbolResult(ctx, fpath, name, matches, lines, snap)
	if err != nil {
		return "", false
	}
	return topologyFallbackNoteWhen(reason, activeTopology(ctx, t.topo), t.warmup, uri, waited) + "\n" + out, true
}

func parseReadSymbolArgs(raw json.RawMessage) (readSymbolArgs, error) {
	var a readSymbolArgs
	if err := json.Unmarshal(raw, &a); err != nil {
		return a, fmt.Errorf("read_symbol: invalid arguments: %w", err)
	}
	if a.Path == "" {
		a.Path = a.URI // uri is an alias for path
	}
	if a.Path == "" {
		return a, badArgument(errors.New("read_symbol: path (or uri) is required"))
	}
	if a.Name == "" {
		return a, badArgument(errors.New("read_symbol: name is required"))
	}
	return a, nil
}

// noSymbolMessage renders the not-found message, suggesting near-miss names
// from the already-fetched symbol list and adding a hint when the file is
// outside the workspace — neither the LSP nor the topology index covers those,
// so read_file is the right tool.
func (t *ReadSymbol) noSymbolMessage(ctx context.Context, name, fpath string, syms []protocol.DocumentSymbol) string {
	msg := fmt.Sprintf("No symbol named %q in %s.", name, fpath) + didYouMean(suggestSymbols(syms, name))
	if t.outsideLabel(ctx, fpath) != "" {
		msg += " (This file is outside the workspace; neither the language server nor the topology index covers it — use read_file with a line range instead.)"
	}
	return msg
}

func resolveReadSymbolPaths(ctx context.Context, path string, ws WorkspaceFn, contested ContestedFn) (fpath, uri string, err error) {
	fpath, err = resolvePath(ctx, path, ws, contested)
	if err != nil {
		return "", "", err
	}
	return fpath, toFileURI(fpath), nil
}

// fetchReadSymbolSymbols queries the document symbols for uri. waited is the
// attempt budget ctx carries, quoted in a timeout message so the operator is
// told the wait that actually happened rather than the full [lsp_query]
// timeout; zero means the cap was disabled and t.timeout is quoted instead.
func (t *ReadSymbol) fetchReadSymbolSymbols(ctx context.Context, uri string, waited time.Duration) ([]protocol.DocumentSymbol, error) {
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
		if waited <= 0 {
			waited = t.timeout
		}
		return nil, lspTimeoutErr("read_symbol", waited, err)
	}
	if t.cache != nil {
		t.cache.Set(key, syms, t.ttl)
	}
	return syms, nil
}

// formatReadSymbolResult prints the matched symbols from lines, and records the
// version of the file they were read from (snap, see read_snapshot.go). With no
// lines (the language-server path) the file is read here, once, so the bodies and
// the recorded version cannot come from two different writes.
func (t *ReadSymbol) formatReadSymbolResult(ctx context.Context, fpath, name string, matches []protocol.DocumentSymbol, lines []string, snap fileSnapshot) (string, error) {
	if lines == nil {
		var err error
		if lines, snap, err = snapshotLines(fpath); err != nil {
			return "", fmt.Errorf("read_symbol: %w", err)
		}
	}
	mtime, sha := snap.mtime, snap.sha
	t.readTracker(ctx).Record(fpath, mtime, sha)

	var sb strings.Builder
	mtimeStr := mtime.Format(time.RFC3339Nano)
	// baseline is the whole-file byte size: reading one symbol instead of the whole
	// file is the efficiency the savings scorer credits.
	if sha != "" {
		fmt.Fprintf(&sb, "# plumb-read mtime=%s sha256=%s baseline=%d\n", mtimeStr, sha, snap.size)
	} else {
		fmt.Fprintf(&sb, "# plumb-read mtime=%s baseline=%d\n", mtimeStr, snap.size)
	}
	// For clients whose native Edit tool conflicts with plumb's read-state
	// tracking, point at edit_file the moment the agent has the symbol body.
	outsideLabel := t.outsideLabel(ctx, fpath)
	// Suppress the edit-lane hint for out-of-workspace reads (not editable).
	if outsideLabel == "" && clientHasNativeEditConflict(t.clientNameFn) {
		sb.WriteString(nativeEditReadHint(mtimeStr))
	}
	if outsideLabel != "" {
		fmt.Fprintf(&sb, "# plumb-note: read-only — outside the workspace (%s); not editable\n", outsideLabel)
	}
	if len(matches) > 1 {
		fmt.Fprintf(&sb, "# %d matches for %q\n", len(matches), name)
	}

	for i, sym := range matches {
		start := int(sym.Range.Start.Line) + 1
		end := int(sym.Range.End.Line) + 1
		if len(matches) > 1 {
			fmt.Fprintf(&sb, "\n## %s (%s) lines %d–%d\n\n", sym.Name, symbolKindName(sym.Kind), start, end)
		} else {
			fmt.Fprintf(&sb, "# symbol: %s (%s) lines %d–%d\n\n", sym.Name, symbolKindName(sym.Kind), start, end)
		}
		sb.WriteString(readSymbolBody(start, end, lines))
		if i < len(matches)-1 {
			sb.WriteByte('\n')
		}
	}
	return sb.String(), nil
}

// readSymbolBody prints lines start..end (1-based, inclusive) of the snapshot
// formatReadSymbolResult read, with the line gutter.
func readSymbolBody(start, end int, lines []string) string {
	lo := max(0, start-1)
	hi := min(len(lines), end)
	if lo >= hi {
		return fmt.Sprintf("(no lines in range %d–%d)\n", start, end)
	}
	var sb strings.Builder
	// Terminate every line rather than join them: a joined body ending on a blank
	// line reads as a terminator to withLineGutter, which drops that row.
	for i := lo; i < hi; i++ {
		sb.WriteString(strings.TrimSuffix(lines[i], "\r"))
		sb.WriteByte('\n')
	}
	return withLineGutter(sb.String(), lo+1)
}
