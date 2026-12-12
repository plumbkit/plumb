package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/plumbkit/plumb/internal/lsp"
	"github.com/plumbkit/plumb/internal/lsp/protocol"
	"github.com/plumbkit/plumb/internal/paths"
)

// diagnosticsSource is satisfied by *cache.Invalidator and by the daemon's
// session-level invProxy, which delegates to a shared pool Invalidator.
type diagnosticsSource interface {
	Diagnostics(uri string) []protocol.Diagnostic
	AllDiagnostics() map[string][]protocol.Diagnostic
	Tracked(uri string) bool
}

// timedDiagnosticsSource extends diagnosticsSource with per-URI timestamps so
// the tool can warn about entries that may be stale relative to the file mtime.
type timedDiagnosticsSource interface {
	diagnosticsSource
	AllDiagnosticTimes() map[string]time.Time
}

// waitableDiagnosticsSource extends diagnosticsSource with on-demand analysis, and
// with the means to hold a report back until the server has finished with it.
type waitableDiagnosticsSource interface {
	diagnosticsSource
	WaitDiagnostics(ctx context.Context, uri string) ([]protocol.Diagnostic, error)
	SettledDiagnostics(ctx context.Context, uri string) ([]protocol.Diagnostic, bool)
}

// ctxDiagnosticsSource is the ctx-aware extension of diagnosticsSource, used by
// the WHOLE-WORKSPACE (URI-less) query. The daemon's routing inv proxy
// implements it so the aggregate is scoped to the CALLING agent's workspace; a
// *cache.Invalidator has no routing and needs nothing here.
type ctxDiagnosticsSource interface {
	AllDiagnosticsFor(ctx context.Context) map[string][]protocol.Diagnostic
	AllDiagnosticTimesFor(ctx context.Context) map[string]time.Time
}

// allDiagnosticsAt prefers the ctx-aware aggregate when the source has one. A
// URI-less query on a shared connection must answer from the calling agent's
// project, not the connection's attach-time primary.
func allDiagnosticsAt(ctx context.Context, src diagnosticsSource) map[string][]protocol.Diagnostic {
	if c, ok := src.(ctxDiagnosticsSource); ok {
		return c.AllDiagnosticsFor(ctx)
	}
	return src.AllDiagnostics()
}

// allDiagnosticTimesAt is the timestamp half of allDiagnosticsAt.
func allDiagnosticTimesAt(ctx context.Context, src diagnosticsSource) map[string]time.Time {
	if c, ok := src.(ctxDiagnosticsSource); ok {
		return c.AllDiagnosticTimesFor(ctx)
	}
	if ts, ok := src.(timedDiagnosticsSource); ok {
		return ts.AllDiagnosticTimes()
	}
	return nil
}

// fileOpener triggers language-server analysis for a single file.
type fileOpener interface {
	DidOpen(ctx context.Context, params protocol.DidOpenTextDocumentParams) error
	DidClose(ctx context.Context, params protocol.DidCloseTextDocumentParams) error
}

// pullDiagnoser is the negotiated LSP 3.17 textDocument/diagnostic request
// surface. The tool only uses it when DiagnosticsMode resolves to pull or
// hybrid. Push mode never issues a pull request, even if the server happens to
// advertise diagnosticProvider or a connection was downgraded from pull.
type pullDiagnoser interface {
	Diagnostic(ctx context.Context, params protocol.DocumentDiagnosticParams) (*protocol.DocumentDiagnosticReport, error)
}

var diagnosticsSchema = json.RawMessage(`{
  "type": "object",
  "properties": {
    "uris": {
      "type": "array",
      "items": { "type": "string" },
      "description": "Absolute paths, file:// URIs, or workspace-relative paths to fetch diagnostics for. Omit or pass [] to return diagnostics for all files that have issues. Pass one for a single-file query. Pass multiple to check a specific set of files in one call."
    },
    "uri": {
      "type": "string",
      "description": "Deprecated — use uris instead. Single file:// URI; equivalent to uris: [uri]."
    }
  },
  "additionalProperties": false
}`)

// Diagnostics exposes LSP diagnostic notifications (errors, warnings, hints)
// that gopls pushes as files are analysed. Results reflect the last snapshot
// received; they may be empty until gopls has finished indexing.
//
// When opener is non-nil and a requested URI is not yet tracked, the tool
// sends textDocument/didOpen to trigger analysis and waits up to 10 s for
// gopls to push publishDiagnostics before returning.
//
// Concurrency: Execute is safe for concurrent use.
type Diagnostics struct {
	inv       waitableDiagnosticsSource
	opener    fileOpener // nil when no LSP client is available
	guard     BoundaryGuard
	warmup    LSPWarmupFn      // optional; flags a report taken while the server is still warming
	ws        WorkspaceFn      // may be nil; anchors workspace-relative uris to the pinned root
	contested ContestedFn      // may be nil; refuses a relative uri once the pin is contested
	routed    RoutedLanguageFn // may be nil; names the server each file went to, for a clean verdict
}

func NewDiagnostics(inv waitableDiagnosticsSource) *Diagnostics {
	return &Diagnostics{inv: inv}
}

func NewDiagnosticsWithOpener(inv waitableDiagnosticsSource, opener fileOpener) *Diagnostics {
	return &Diagnostics{inv: inv, opener: opener}
}

func (t *Diagnostics) WithBoundary(guard BoundaryGuard) *Diagnostics {
	t.guard = guard
	return t
}

// WithLSPWarmup wires the warm-up probe so a report taken while the language
// server is still completing its handshake is labelled INCOMPLETE. This matters
// more here than on any other cold-LSP path: the other tools fail or say "not
// found", but a cold diagnostics query returns a confident CLEAN report, which
// an agent reads as "my change compiles". Nil-safe.
func (t *Diagnostics) WithLSPWarmup(fn LSPWarmupFn) *Diagnostics {
	t.warmup = fn
	return t
}

// WithWorkspace wires the pinned-workspace accessor so relative uri/uris
// resolve against the workspace root rather than the daemon's working
// directory. Nil-safe.
func (t *Diagnostics) WithWorkspace(ws WorkspaceFn) *Diagnostics {
	t.ws = ws
	return t
}

// WithContested wires the contested-pin reporter so a RELATIVE uri is refused
// once the pin is contested (issue #182). Nil-safe.
func (t *Diagnostics) WithContested(fn ContestedFn) *Diagnostics {
	t.contested = fn
	return t
}

// WithRoutedLanguage wires the routing lookup so a clean verdict names the server a
// file without a checker of its own actually went to, not one guessed from its type.
// Without it such a file is reported as unconfirmed with no server named. Nil-safe.
func (t *Diagnostics) WithRoutedLanguage(fn RoutedLanguageFn) *Diagnostics {
	t.routed = fn
	return t
}

func (t *Diagnostics) Name() string                 { return "diagnostics" }
func (t *Diagnostics) InputSchema() json.RawMessage { return diagnosticsSchema }
func (t *Diagnostics) Description() string {
	return "Return LSP errors, warnings, and hints for one file, several files, or the whole workspace. " +
		"Pass uris (a list of file:// URIs) to check specific files — omit or pass [] to query all files. " +
		"A single call with multiple URIs replaces multiple single-file calls. " +
		"Results are pushed by the language server as it analyses code; they may be empty " +
		"if the server has not yet sent any diagnostics — a report taken while the server is " +
		"still warming is labelled INCOMPLETE, so a clean result then is not proof the code compiles."
}

func (t *Diagnostics) Execute(ctx context.Context, raw json.RawMessage) (string, error) {
	var a struct {
		URIs []string `json:"uris"`
		URI  string   `json:"uri"` // backward-compat: treated as uris:[uri] when uris is absent
	}
	if err := json.Unmarshal(raw, &a); err != nil {
		return "", fmt.Errorf("diagnostics: invalid arguments: %w", err)
	}
	var rerr error
	a.URI, rerr = toFileURIAnchored(ctx, a.URI, t.ws, t.contested)
	if rerr != nil {
		return "", fmt.Errorf("diagnostics: %w", rerr)
	}
	for i := range a.URIs {
		a.URIs[i], rerr = toFileURIAnchored(ctx, a.URIs[i], t.ws, t.contested)
		if rerr != nil {
			return "", fmt.Errorf("diagnostics: %w", rerr)
		}
	}

	// Backward-compat: scalar uri field is treated as uris:[uri].
	if len(a.URIs) == 0 && a.URI != "" {
		a.URIs = []string{a.URI}
	}
	for _, uri := range a.URIs {
		if err := t.guard.check(ctx, paths.URIToPath(uri)); err != nil {
			return "", fmt.Errorf("diagnostics: %w", err)
		}
	}

	// The warm-up caveat is appended to EVERY outcome, not just an empty one: a
	// report from a server mid-handshake is incomplete whichever way it reads —
	// clean means "nothing published yet", and a non-empty set may still be
	// missing the errors the server has not reached.
	// The probe runs AFTER the query, so it reflects the server state the report
	// was actually assembled from.
	switch len(a.URIs) {
	case 0:
		out := t.allFiles(ctx)
		return out + coldLSPIncompleteNoteFor(t.warmup, nil), nil
	case 1:
		out := t.singleURI(ctx, a.URIs[0])
		return out + coldLSPIncompleteNoteFor(t.warmup, a.URIs), nil
	default:
		out := t.multiURI(ctx, a.URIs)
		return out + coldLSPIncompleteNoteFor(t.warmup, a.URIs), nil
	}
}

// coldLSPIncompleteNoteFor returns the incomplete-report caveat for the first of
// uris whose server is still warming, or "" when every one of them is ready. A
// batch can span languages and roots — hence several servers — so probing only
// uris[0] would miss a warming server behind any later URI and hand back a
// report that reads complete. An empty list probes the connection's primary
// server (the whole-workspace query). WarmupStatus is resolution-only and never
// starts a server, so the loop costs nothing.
func coldLSPIncompleteNoteFor(fn LSPWarmupFn, uris []string) string {
	if len(uris) == 0 {
		return coldLSPIncompleteNote(fn, "")
	}
	for _, uri := range uris {
		if note := coldLSPIncompleteNote(fn, uri); note != "" {
			return note
		}
	}
	return ""
}

// singleURI dispatches a single-file query by the connection's resolved
// diagnostics mode for that URI: pull/hybrid pulls on demand
// (diagnostics_pull.go); everything else — push, unresolved, or an opener
// without mode awareness — keeps the historical push behaviour byte for byte.
func (t *Diagnostics) singleURI(ctx context.Context, uri string) string {
	if pullModeActive(t.modeFor(uri)) {
		if _, ok := t.opener.(pullDiagnoser); ok {
			return t.singleURIPull(ctx, uri)
		}
	}
	return t.singleURIPush(ctx, uri)
}

func (t *Diagnostics) singleURIPush(ctx context.Context, uri string) string {
	// Distinguish "analysed and clean" from "not analysed": a file the server has
	// not reported on, or one plumb has since closed on it, has no answer to give.
	diags, tracked := t.trackedSnapshot(ctx, uri)
	if !tracked {
		if t.opener != nil {
			return t.openAndWait(ctx, uri)
		}
		path := paths.URIToPath(uri)
		return fmt.Sprintf("File %s is not yet tracked by the language server. "+
			"No LSP client is available to trigger analysis.", path)
	}
	if len(diags) == 0 {
		return "No issues found — file is tracked and clean."
	}
	return formatDiagnostics(map[string][]protocol.Diagnostic{uri: diags}, t.routed)
}

// settleBound caps how long an empty snapshot is given to settle (see
// trackedSnapshot) before the file is verified afresh instead.
const settleBound = 5 * time.Second

// trackedSnapshot returns the cache's diagnostics for uri and whether the cache
// holds an analysis of it. A call elsewhere that closes the document drops its
// snapshot (cache.Invalidator.DocumentClosed), so the answer is read between two
// checks that the document is tracked: a snapshot emptied by a close is never
// returned as an empty, clean answer.
//
// An empty snapshot is not believed at once either: the server may not have
// finished (gopls publishes an empty list ahead of the errors it is still
// working out), so it is held until the server has been quiet about the file
// (cache.Invalidator.SettledDiagnostics). One that does not settle, or is closed
// meanwhile, is not an answer.
func (t *Diagnostics) trackedSnapshot(ctx context.Context, uri string) ([]protocol.Diagnostic, bool) {
	if !t.inv.Tracked(uri) {
		return nil, false
	}
	diags := t.inv.Diagnostics(uri)
	if len(diags) == 0 {
		settleCtx, cancel := context.WithTimeout(ctx, settleBound)
		defer cancel()
		settled, ok := t.inv.SettledDiagnostics(settleCtx, uri)
		if !ok {
			return nil, false
		}
		diags = settled
	}
	return diags, t.inv.Tracked(uri)
}

// openAndWait sends textDocument/didOpen for uri, waits up to 10 s for gopls
// to push publishDiagnostics, then sends didClose and returns the result.
func (t *Diagnostics) openAndWait(ctx context.Context, uri string) string {
	diags, err := t.openAndWaitVerify(ctx, uri)
	if err != nil {
		return err.Error()
	}
	return formatDiagnostics(map[string][]protocol.Diagnostic{uri: diags}, t.routed)
}

// openAndWaitVerify is the core of openAndWait: it sends textDocument/didOpen for
// uri to trigger analysis, waits up to 10 s for the resulting publishDiagnostics
// to land in the cache, then sends didClose. It returns the diagnostics the wait
// delivered (clean or not) and a nil error once the file has been verified, and a
// non-nil error when verification could not complete (unreadable file, DidOpen
// failure, or timeout) so the caller can surface the file as UNVERIFIED rather
// than clean. The multi-URI batch path uses this so an untracked push-mode file is
// verified the same way the single-URI path is, never rendered clean without a
// check.
//
// The caller reports from the returned diagnostics, not from the cache: closing
// the document leaves it not tracked (cache.Invalidator.DocumentClosed), so the
// cache no longer holds the answer this call just obtained.
func (t *Diagnostics) openAndWaitVerify(ctx context.Context, uri string) ([]protocol.Diagnostic, error) {
	path := paths.URIToPath(uri)
	if t.opener == nil {
		return nil, fmt.Errorf("no language-server client is available to verify %s", path)
	}
	content, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("cannot read %s: %w", path, err)
	}
	if openErr := t.opener.DidOpen(ctx, protocol.DidOpenTextDocumentParams{TextDocument: protocol.TextDocumentItem{
		URI:        uri,
		LanguageID: languageIDFromURI(uri),
		Version:    1,
		Text:       string(content),
	}}); openErr != nil {
		return nil, fmt.Errorf("DidOpen failed for %s: %w", path, openErr)
	}
	waitCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	diags, waitErr := t.inv.WaitDiagnostics(waitCtx, uri)
	_ = lsp.CloseDocument(ctx, t.opener, uri)
	if waitErr != nil {
		return nil, fmt.Errorf("timed out waiting for diagnostics for %s (gopls may still be indexing)", path)
	}
	return diags, nil
}

func languageIDFromURI(uri string) string {
	lower := strings.ToLower(uri)
	switch {
	case strings.HasSuffix(lower, ".go"):
		return "go"
	case strings.HasSuffix(lower, ".py"):
		return "python"
	case strings.HasSuffix(lower, ".java"):
		return "java"
	default:
		return "plaintext"
	}
}

// FormatDiagnostics renders a URI→diagnostics map as a human-readable string.
// It is exported so the daemon's control-socket handler can produce live output
// without going through the MCP tool layer.
func FormatDiagnostics(byURI map[string][]protocol.Diagnostic) string {
	return formatDiagnostics(byURI, nil)
}

// formatDiagnosticsWithTimes renders diagnostics with a staleness warning for
// files that have been modified on disk after their last publishDiagnostics.
func formatDiagnosticsWithTimes(byURI map[string][]protocol.Diagnostic, times map[string]time.Time, routed RoutedLanguageFn) string {
	if len(byURI) == 0 {
		return "No diagnostics received yet. The language server may still be indexing."
	}

	uris := make([]string, 0, len(byURI))
	for uri := range byURI {
		uris = append(uris, uri)
	}
	sort.Strings(uris)

	total := 0
	for _, uri := range uris {
		total += len(byURI[uri])
	}
	if total == 0 {
		return cleanVerdict(uris, routed)
	}

	// Identify files with errors whose mtime is newer than the diagnostic timestamp.
	staleURIs := make(map[string]bool)
	for uri, diagTime := range times {
		if len(byURI[uri]) == 0 {
			continue
		}
		path := paths.URIToPath(uri)
		fi, err := os.Stat(path)
		if err == nil && fi.ModTime().After(diagTime) {
			staleURIs[uri] = true
		}
	}

	var sb strings.Builder
	fmt.Fprintf(&sb, "%d issue(s) across %d file(s)\n", total, len(byURI))
	if len(staleURIs) > 0 {
		fmt.Fprintf(&sb, "Note: %d file(s) modified since last analysis — diagnostics may not reflect current state.\n", len(staleURIs))
	}

	for _, uri := range uris {
		diags := byURI[uri]
		if len(diags) == 0 {
			continue
		}
		path := paths.URIToPath(uri)
		if staleURIs[uri] {
			fmt.Fprintf(&sb, "\n%s  (file modified after last analysis — may be stale)\n", path)
		} else {
			fmt.Fprintf(&sb, "\n%s\n", path)
		}
		for _, d := range diags {
			sev := severityLabel(d.Severity)
			line := d.Range.Start.Line + 1
			col := d.Range.Start.Character + 1
			fmt.Fprintf(&sb, "  %s  %d:%d  %s\n", sev, line, col, d.Message)
		}
	}
	return sb.String()
}

func formatDiagnostics(byURI map[string][]protocol.Diagnostic, routed RoutedLanguageFn) string {
	if len(byURI) == 0 {
		return "No diagnostics received yet. The language server may still be indexing."
	}

	// Sort URIs for deterministic output.
	uris := make([]string, 0, len(byURI))
	for uri := range byURI {
		uris = append(uris, uri)
	}
	sort.Strings(uris)

	var sb strings.Builder
	total := 0
	for _, uri := range uris {
		total += len(byURI[uri])
	}

	if total == 0 {
		return cleanVerdict(uris, routed)
	}

	fmt.Fprintf(&sb, "%d issue(s) across %d file(s)\n", total, len(byURI))

	for _, uri := range uris {
		diags := byURI[uri]
		if len(diags) == 0 {
			continue
		}
		path := paths.URIToPath(uri)
		fmt.Fprintf(&sb, "\n%s\n", path)
		for _, d := range diags {
			sev := severityLabel(d.Severity)
			line := d.Range.Start.Line + 1
			col := d.Range.Start.Character + 1
			fmt.Fprintf(&sb, "  %s  %d:%d  %s\n", sev, line, col, d.Message)
		}
	}
	return sb.String()
}

func severityLabel(s protocol.DiagnosticSeverity) string {
	switch s {
	case protocol.SevError:
		return "ERROR  "
	case protocol.SevWarning:
		return "WARN   "
	case protocol.SevInformation:
		return "INFO   "
	case protocol.SevHint:
		return "HINT   "
	default:
		return "UNKNOWN"
	}
}
