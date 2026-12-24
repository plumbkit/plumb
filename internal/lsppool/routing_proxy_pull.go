package lsppool

import (
	"context"
	"errors"
	"fmt"

	"github.com/plumbkit/plumb/internal/lsp/jsonrpc"
	"github.com/plumbkit/plumb/internal/lsp/protocol"
	"github.com/plumbkit/plumb/internal/paths"
)

// ─── Pull diagnostics (textDocument/diagnostic, workspace/diagnostic) ────────
//
// RoutingProxy is the per-connection LSP handle the diagnostics tool is
// constructed with. The tool type-asserts that handle to its pull interfaces
// (DiagnosticsMode / Diagnostic / DiagnosticCapabilities / WorkspaceDiagnostic)
// and consults the per-URI resolved mode to decide between pulling on demand
// and the push open-and-wait path. Pull is a negotiated, config-gated mode
// ([lsp.<lang>] diagnostics): no currently-validated server requires it, and a
// server that advertised it but answers -32601 (typescript-language-server)
// is downgraded to push for the session (see downgradeDiagMode).

// pullCapableClient is the optional document-pull surface an underlying
// adapter may expose. Resolved structurally from the routed lsp.Client.
type pullCapableClient interface {
	SupportsPullDiagnostics() bool
	Diagnostic(ctx context.Context, params protocol.DocumentDiagnosticParams) (*protocol.DocumentDiagnosticReport, error)
}

// workspacePullCapableClient is the optional workspace-pull surface an adapter
// may expose (only gopls implements it today). Resolved structurally from the
// routed lsp.Client.
type workspacePullCapableClient interface {
	WorkspaceDiagnostic(ctx context.Context, params protocol.WorkspaceDiagnosticParams) (*protocol.WorkspaceDiagnosticReport, error)
}

// owningKey resolves the (root, language) pool key of the entry that owns uri,
// mirroring route()'s resolution (Detect for the root, file extension for the
// language, primary fallback throughout). An empty uri resolves to the
// connection's primary — the same fallback every URI-less RoutingProxy method
// uses.
func (r *RoutingProxy) owningKey(uri string) (root, language string) {
	r.mu.RLock()
	primaryRoot := r.primaryRoot
	primaryLang := r.primaryLang
	r.mu.RUnlock()
	if uri == "" {
		return primaryRoot, primaryLang
	}
	// One policy resolution for both halves — see resolveFileTarget.
	detRoot, targetLang, err := r.pool.resolveFileTarget(paths.URIToPath(uri))
	if err != nil {
		return primaryRoot, primaryLang
	}
	if targetLang == "" || targetLang == LanguageNone {
		return primaryRoot, primaryLang
	}
	return detRoot, targetLang
}

// DiagnosticsMode returns the resolved diagnostics mode (push / pull / hybrid /
// pull-requested-but-unavailable) of the pooled entry owning uri, or "" when no
// entry exists or its mode is not yet resolved. An empty uri reports the
// primary's mode. The mode is the negotiation outcome recorded at Initialize —
// never inferred from cache contents — except that a file its server does not
// answer pulls for is reported as push.
func (r *RoutingProxy) DiagnosticsMode(uri string) string {
	root, language := r.owningKey(uri)
	if root == "" || language == "" {
		return ""
	}
	mode := r.pool.diagModeFor(root, language)
	if (mode == DiagModePull || mode == DiagModeHybrid) && !answersPullFor(language, uri) {
		return diagModePush
	}
	return mode
}

// PushesWhilePulling reports whether the server owning uri answers pulls and is known to
// push everything it finds in the workspace as well.
func (r *RoutingProxy) PushesWhilePulling(uri string) bool {
	_, language := r.owningKey(uri)
	return r.DiagnosticsMode(uri) == DiagModeHybrid && pushesWhilePulling(language)
}

// SupportsPullDiagnostics reports whether the connection's primary adapter
// supports the LSP 3.17 pull model. URI-less by nature (kept for back-compat
// with the tool's legacy structural gate), so it consults the primary — the
// same fallback every URI-less RoutingProxy method uses. Nil/err-safe: returns
// false whenever the primary is not ready or does not implement pull. New
// callers should prefer the per-URI DiagnosticsMode.
func (r *RoutingProxy) SupportsPullDiagnostics() bool {
	c, done, err := r.primaryClient(context.Background())
	if err != nil {
		return false
	}
	defer done()
	pc, ok := c.(pullCapableClient)
	return ok && pc.SupportsPullDiagnostics()
}

// DiagnosticCapabilities reports the pull-diagnostics options detail advertised
// by the server owning uri: interFileDependencies (an edit in one file can
// surface diagnostics in others) and workspaceDiagnostics (the server answers
// workspace/diagnostic). Both false when the entry is absent, not ready, or the
// server advertised no options object. An empty uri consults the primary.
func (r *RoutingProxy) DiagnosticCapabilities(uri string) (interFileDependencies, workspaceDiagnostics bool) {
	root, language := r.owningKey(uri)
	e := r.pool.lookup(root, language)
	if e == nil {
		return false, false
	}
	c := e.Client.get()
	if c == nil {
		return false, false
	}
	caps := c.Capabilities()
	if caps == nil {
		return false, false
	}
	opts, ok := caps.DiagnosticOptions()
	if !ok || opts == nil {
		return false, false
	}
	return opts.InterFileDependencies, opts.WorkspaceDiagnostics
}

// Diagnostic routes the document pull request to the adapter owning params'
// URI and delegates. Returns a wrapped error when the routed adapter does not
// implement the pull model, so the diagnostics tool falls back to its push
// (open-and-wait) path rather than surfacing a hard failure.
//
// Downgrade: when the server answers method-not-found (-32601) on a connection
// whose negotiated mode is pull or hybrid, the owning entry is flipped to push
// for the session (one log; see downgradeDiagMode) before the error is
// returned — the caller re-reads the mode, sees push, and falls back.
func (r *RoutingProxy) Diagnostic(ctx context.Context, params protocol.DocumentDiagnosticParams) (*protocol.DocumentDiagnosticReport, error) {
	uri := params.TextDocument.URI
	c, done, err := r.route(ctx, uri, true)
	if err != nil {
		return nil, err
	}
	defer done()
	pc, ok := c.(pullCapableClient)
	if !ok {
		return nil, fmt.Errorf("pull diagnostics unsupported for %s", uri)
	}
	rep, err := pc.Diagnostic(ctx, params)
	if jsonrpc.IsMethodNotFound(err) {
		root, language := r.owningKey(uri)
		r.pool.downgradeDiagMode(root, language)
	}
	return rep, err
}

// WorkspaceDiagnostic routes a workspace-wide pull to the adapter owning uri
// (empty uri: the primary — the common case, since the request is not
// document-scoped) and delegates. Callers must gate on DiagnosticCapabilities'
// workspaceDiagnostics; an adapter without the surface returns a wrapped
// error. The same -32601 downgrade as Diagnostic applies.
func (r *RoutingProxy) WorkspaceDiagnostic(ctx context.Context, uri string, params protocol.WorkspaceDiagnosticParams) (*protocol.WorkspaceDiagnosticReport, error) {
	c, done, err := r.route(ctx, uri, true)
	if err != nil {
		return nil, err
	}
	defer done()
	wc, ok := c.(workspacePullCapableClient)
	if !ok {
		return nil, errors.New("workspace pull diagnostics unsupported")
	}
	rep, err := wc.WorkspaceDiagnostic(ctx, params)
	if jsonrpc.IsMethodNotFound(err) {
		root, language := r.owningKey(uri)
		r.pool.downgradeDiagMode(root, language)
	}
	return rep, err
}
