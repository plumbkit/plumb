package lsppool

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"time"

	"github.com/plumbkit/plumb/internal/lsp"
	"github.com/plumbkit/plumb/internal/lsp/protocol"
	"github.com/plumbkit/plumb/internal/paths"
)

// RoutingProxy implements lsp.Client by dispatching each call to the gopls
// instance for the workspace containing the URI in the method's params.
//
// Methods without a natural URI argument (Initialize, Shutdown, WorkspaceSymbols,
// Subscribe, Capabilities) fall back to the connection's "primary" workspace —
// the first one resolved for the connection. This preserves the existing
// behaviour for workspace-wide queries while making URI-bearing tools
// multi-workspace aware: a single MCP connection can query and edit symbols
// in any number of projects without pre-declaring an "active" one.
//
// Pool acquisition is idempotent and fast (map lookup + mutex) for workspaces
// already started; new workspaces incur a one-time gopls startup cost.
//
// Concurrency: all methods are safe for concurrent use.
type RoutingProxy struct {
	pool *Pool

	mu          sync.RWMutex
	primaryRoot string
	primaryLang string
	primary     *clientProxy
	guard       func(context.Context, string) error
	// workspaceFn resolves the CALLING logical agent's pinned workspace, or ""
	// when there is no per-agent accessor or the call carries no identity. It is
	// consulted only by URI-less queries, which otherwise fall back to the
	// connection's attach-time root.
	workspaceFn func(context.Context) string
	// onActivate, when set, is invoked the first time a secondary language
	// server under the primary root serves a request, so the session can list
	// every active LSP. Guarded by mu; nil-safe.
	onActivate func(language string)
	// activated is the set of non-primary languages this connection has actually
	// been served by, so daemon_info and session_start can report a live routed
	// server on a connection that has no primary at all (a LanguageNone root that
	// serves files purely through per-file routing never acquires one). Guarded by
	// mu; cleared by ResetPrimary, since a deliberate workspace switch starts with
	// a clean set.
	activated map[string]struct{}
	// wsRoot is the connection's workspace root and discovered the child language
	// roots found beneath it at attach (the monorepo case: core/build.zig +
	// app/Package.swift under one .plumb/ root). They drive WorkspaceSymbols
	// fan-out so a no-file symbol query spans every detected language, not just
	// the elected primary. Both guarded by mu; nil/empty for a single-language root.
	wsRoot     string
	discovered []DiscoveredRoot
	// warmCap bounds the block-and-retry wait for a still-warming routed server
	// (see awaitEntryReady). A field so tests shorten it; set once at construction.
	warmCap time.Duration

	// borrowed holds the entries beyond the primary this connection has a session
	// lease on (routing_proxy_lease.go). Guarded by leaseMu, which is taken before
	// the pool mutex and never while holding mu.
	leaseMu  sync.Mutex
	borrowed map[*Entry]struct{}
}

// NewRoutingProxy returns a session's client over pool, with no primary yet.
func NewRoutingProxy(pool *Pool) *RoutingProxy {
	return &RoutingProxy{
		pool:    pool,
		primary: &clientProxy{},
		warmCap: warmReadyCap,
	}
}

// SetBoundaryGuard wires the ctx-aware workspace boundary guard.
//
// It MUST be ctx-aware rather than a bare func(path). This proxy is shared by
// every logical agent multiplexing a connection, and several LSP-backed tools
// (get_definition, find_references, call_hierarchy, type_hierarchy,
// explain_symbol) carry no boundary guard of their own — this is their ONLY
// guard. A ctx-less guard therefore resolves the connection's pin, so when that
// pin named a different project every one of those tools refused a declared
// agent's own workspace. Passing the per-agent guard keeps the proxy's routing
// decision keyed on the CALLING agent, which is also what stops one agent
// reaching another's adapter.
func (r *RoutingProxy) SetBoundaryGuard(guard func(context.Context, string) error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.guard = guard
}

// SetWorkspaceFn wires the per-call workspace accessor so a URI-less query
// resolves the CALLING agent's project instead of the connection's own root.
// Nil-safe.
func (r *RoutingProxy) SetWorkspaceFn(fn func(context.Context) string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.workspaceFn = fn
}

// SetDiscovered records the connection's workspace root and the child language
// roots discovered beneath it, for WorkspaceSymbols fan-out. Always called at
// attach/re-pin (with nil for a single-language root) so a deliberate switch
// clears any stale set. Guarded by mu.
func (r *RoutingProxy) SetDiscovered(wsRoot string, ds []DiscoveredRoot) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.wsRoot = wsRoot
	r.discovered = ds
}

// SetPrimary records the connection's primary workspace. Idempotent — only
// the first call wins so the fallback target stays stable across the
// connection's lifetime.
func (r *RoutingProxy) SetPrimary(root, language string, p *clientProxy) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.primaryRoot == "" {
		r.primaryRoot = root
		r.primaryLang = language
		r.primary = p
	}
}

// ResetPrimary unconditionally repoints the primary workspace. Unlike
// SetPrimary (first-wins, kept stable for the connection's lifetime), this is
// used by a deliberate workspace re-pin — session_start called with an explicit
// workspace that differs from the current one — to switch the connection's LSP
// routing to a different project.
func (r *RoutingProxy) ResetPrimary(root, language string, p *clientProxy) {
	// The previous workspace's borrowed servers are returned as well; any this
	// workspace still uses are borrowed again by its next call.
	defer r.ReleaseBorrowed()
	r.mu.Lock()
	defer r.mu.Unlock()
	r.primaryRoot = root
	r.primaryLang = language
	r.primary = p
	// A switched connection starts with a clean routed set, mirroring the adapter
	// list the re-pin path clears via SetActivateHook(nil): the previous project's
	// servers are not serving this workspace.
	r.activated = nil
}

// primaryClient returns the primary workspace's adapter or an error. If the
// pinned primary entry is hibernated (the idle janitor / LRU eviction stopped
// its server — only Java hibernates today), it is woken via Acquire,
// mirroring route()'s on-demand acquire — so a URI-less call (WorkspaceSymbols,
// the lifecycle methods) wakes the server instead of failing with the
// misleading "not yet ready". A genuinely cold first start (no primary pinned
// yet) still returns that error.
//
// The returned done ends the call lease (see clientProxy.begin): call it when the
// call made through the client returns. It is nil exactly when err is non-nil.
func (r *RoutingProxy) primaryClient(ctx context.Context) (lsp.Client, func(), error) {
	return r.primaryClientWait(ctx, true)
}

// primaryClientWait is primaryClient with an explicit readiness policy. wait=true
// blocks up to warmCap for a still-warming primary (the query path — the caller
// needs an answer now); wait=false takes the fast, pre-fe9111d behaviour (a single
// non-blocking handle check, warmingErr on miss) for the LSP notify path, where a
// notify to a warming server is redundant — its initial scan reads current
// on-disk content — so blocking would only stack latency, not correctness.
func (r *RoutingProxy) primaryClientWait(ctx context.Context, wait bool) (lsp.Client, func(), error) {
	r.mu.RLock()
	p := r.primary
	root := r.primaryRoot
	lang := r.primaryLang
	r.mu.RUnlock()
	if c, done := p.begin(); c != nil {
		return c, done, nil
	}
	if root == "" || lang == "" {
		return nil, nil, warmingErr(0, "")
	}
	e, done, err := r.pool.acquireCall(ctx, root, lang)
	if err != nil {
		return nil, nil, fmt.Errorf("waking primary %s for %s: %w", lang, root, err)
	}
	if c := r.entryClient(ctx, e, wait); c != nil {
		return c, done, nil
	}
	done()
	_, elapsed := r.pool.warmupFor(e.root, e.language)
	return nil, nil, warmingErr(elapsed, "")
}

// route returns the Client responsible for the workspace containing uri.
// Falls back to the primary if uri is empty or workspace resolution fails.
// wait selects the readiness policy (see primaryClientWait): query methods pass
// true to block-and-retry a warming server, notify methods pass false to keep the
// prior fast behaviour.
//
// Like primaryClient it returns the call lease's done, which the caller runs when
// its call returns.
func (r *RoutingProxy) route(ctx context.Context, uri string, wait bool) (lsp.Client, func(), error) {
	if uri == "" {
		return r.primaryClientWait(ctx, wait)
	}
	path := paths.URIToPath(uri)
	r.mu.RLock()
	guard := r.guard
	r.mu.RUnlock()
	if guard != nil {
		if err := guard(ctx, path); err != nil {
			return nil, nil, err
		}
	}
	// Root and language together, in one project-policy resolution: the file's own
	// language by extension (so a .html file in a Go root reaches the HTML server),
	// falling back to the root's detected language for files no active language
	// owns (a .md next to .go still goes to gopls, which simply ignores it).
	// Resolving them separately walked the ancestor chain twice per request — see
	// resolveFileTarget. When neither yields a real language, there is no server
	// for this file — defer to the primary.
	root, targetLang, err := r.pool.resolveFileTarget(path)
	if err != nil {
		return r.primaryClientWait(ctx, wait)
	}
	if targetLang == "" || targetLang == LanguageNone {
		return r.primaryClientWait(ctx, wait)
	}

	r.mu.RLock()
	primaryRoot := r.primaryRoot
	primaryLang := r.primaryLang
	primary := r.primary
	r.mu.RUnlock()

	if root == primaryRoot && targetLang == primaryLang {
		if c, done := primary.begin(); c != nil {
			return c, done, nil
		}
	}
	// On-demand routing acquire: a call lease for this call, and a borrowed
	// session lease that keeps the server for the rest of the connection. The
	// entry is reaped idleGrace after the last of both is gone.
	e, done, err := r.pool.acquireCall(ctx, root, targetLang)
	if err != nil {
		return nil, nil, fmt.Errorf("acquiring %s for %s: %w", targetLang, root, err)
	}
	r.borrowEntry(e)
	if c := r.entryClient(ctx, e, wait); c != nil {
		r.NoteActivated(root, targetLang)
		return c, done, nil
	}
	done()
	_, elapsed := r.pool.warmupFor(e.root, e.language)
	return nil, nil, warmingErr(elapsed, root)
}

// ─── lsp.Client implementation ─────────────────────────────────────────

// Workspace-wide / lifecycle methods stick to the primary.
func (r *RoutingProxy) Initialize(ctx context.Context, params protocol.InitializeParams) (*protocol.InitializeResult, error) {
	c, done, err := r.primaryClient(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	return c.Initialize(ctx, params)
}

func (r *RoutingProxy) Initialized(ctx context.Context) error {
	c, done, err := r.primaryClient(ctx)
	if err != nil {
		return err
	}
	defer done()
	return c.Initialized(ctx)
}

func (r *RoutingProxy) Shutdown(ctx context.Context) error {
	c, done, err := r.primaryClient(ctx)
	if err != nil {
		return err
	}
	defer done()
	return c.Shutdown(ctx)
}

func (r *RoutingProxy) Exit(ctx context.Context) error {
	c, done, err := r.primaryClient(ctx)
	if err != nil {
		return err
	}
	defer done()
	return c.Exit(ctx)
}

// errNoCallerWorkspace refuses a URI-less query from a caller placed in no
// workspace.
var errNoCallerWorkspace = errors.New("no workspace resolved for this caller; call session_start with an absolute " +
	"`workspace` (and your session_id) to attach")

func (r *RoutingProxy) WorkspaceSymbols(ctx context.Context, params protocol.WorkspaceSymbolParams) ([]protocol.SymbolInformation, error) {
	r.mu.RLock()
	discovered := r.discovered
	wsRoot := r.wsRoot
	fn := r.workspaceFn
	r.mu.RUnlock()

	// A declared agent pinned away from the connection's own root gets ITS
	// workspace's symbols. The pool is already daemon-wide and keyed by
	// (root, language), so the only wrong thing was which root this URI-less
	// query chose: it used the connection's attach-time primary, and a symbol a
	// URI-scoped query finds was reported missing.
	// A caller placed in NO workspace (an anonymous caller on a shared
	// connection, or one whose declaration was refused) is not the connection's
	// owner, and is answered with nothing rather than the connection's symbols.
	if fn != nil {
		switch agentRoot := fn(ctx); {
		case agentRoot == "" && wsRoot != "":
			return nil, errNoCallerWorkspace
		case agentRoot != "" && agentRoot != wsRoot:
			return r.agentWorkspaceSymbols(ctx, params, agentRoot)
		}
	}

	// Single-language root: keep the primary-only behaviour.
	if len(discovered) == 0 {
		c, done, err := r.primaryClient(ctx)
		if err != nil {
			return nil, err
		}
		defer done()
		return c.WorkspaceSymbols(ctx, params)
	}
	return r.fanOutWorkspaceSymbols(ctx, params, wsRoot, discovered)
}

// agentWorkspaceSymbols answers a URI-less symbol query for the calling agent's
// own root. It acquires that root's language first — a no-op once a URI-scoped
// call has done so — because the fan-out only visits servers already attached
// under the root, and an agent whose first call is the URI-less one would
// otherwise be told its own symbols do not exist.
//
// BOTH the acquire and the fan-out are scoped to the AGENT'S root, never to an
// ancestor Detect may have walked up to. A module root above the workspace can
// cover a sibling project — on a shared connection, the connection's own root —
// and querying it would answer with that project's symbols, which is the
// connection-versus-agent leak this whole path exists to fix.
func (r *RoutingProxy) agentWorkspaceSymbols(ctx context.Context, params protocol.WorkspaceSymbolParams, root string) ([]protocol.SymbolInformation, error) {
	if _, language, err := r.pool.Detect(root); err == nil && language != "" && language != LanguageNone {
		if e, done, err := r.pool.acquireCall(ctx, root, language); err == nil {
			r.borrowEntry(e)
			done()
		}
	}
	return r.fanOutWorkspaceSymbols(ctx, params, root, nil)
}

func (r *RoutingProxy) Capabilities() *protocol.ServerCapabilities {
	c, done, err := r.primaryClient(context.Background())
	if err != nil {
		return nil
	}
	defer done()
	return c.Capabilities()
}

// CapabilitiesFor returns the capabilities of the server that answers uri, the one
// route would pick, or nil when that server is not ready. Capabilities alone is
// the PRIMARY server's, which is the wrong server for a file another language
// owns: in a Go workspace holding a Zig directory it would report gopls for a
// .zig file, and a banner built on that would call a server that lacks call
// hierarchy capable of it.
//
// It does not wait for a server that is merely warming (wait=false), but it is
// not a free lookup: it takes the same routed acquire a request does, so for a
// file whose server is not running it starts one, and for one whose first start
// failed it evicts the failure and spawns again, waiting up to the pool's start
// grace for the handshake. A caller that asks after its own routed request has
// already started the server pays nothing; one that asks for a file it never
// queried does not. Ask only where the answer is printed.
func (r *RoutingProxy) CapabilitiesFor(ctx context.Context, uri string) *protocol.ServerCapabilities {
	c, done, err := r.route(ctx, uri, false)
	if err != nil {
		return nil
	}
	defer done()
	return c.Capabilities()
}

func (r *RoutingProxy) Subscribe(handler func(string, json.RawMessage)) func() {
	c, done, err := r.primaryClient(context.Background())
	if err != nil {
		return func() {}
	}
	defer done()
	return c.Subscribe(handler)
}

// URI-bearing document methods route by URI.
func (r *RoutingProxy) DidOpen(ctx context.Context, params protocol.DidOpenTextDocumentParams) error {
	c, done, err := r.route(ctx, params.TextDocument.URI, false)
	if err != nil {
		return err
	}
	defer done()
	return c.DidOpen(ctx, params)
}

func (r *RoutingProxy) DidChange(ctx context.Context, params protocol.DidChangeTextDocumentParams) error {
	c, done, err := r.route(ctx, params.TextDocument.URI, false)
	if err != nil {
		return err
	}
	defer done()
	return c.DidChange(ctx, params)
}

func (r *RoutingProxy) DidClose(ctx context.Context, params protocol.DidCloseTextDocumentParams) error {
	c, done, err := r.route(ctx, params.TextDocument.URI, false)
	if err != nil {
		return err
	}
	defer done()
	return c.DidClose(ctx, params)
}

// DidChangeWatchedFiles groups events by routed workspace so each gopls instance
// only sees the events for files inside the workspace it manages.
func (r *RoutingProxy) DidChangeWatchedFiles(ctx context.Context, params protocol.DidChangeWatchedFilesParams) error {
	if len(params.Changes) == 0 {
		return nil
	}
	groups := make(map[lsp.Client][]protocol.FileEvent, 1)
	for _, ev := range params.Changes {
		path := paths.URIToPath(ev.URI)
		_, language, err := r.pool.Detect(filepath.Dir(path))
		if err == nil && language == LanguageNone {
			continue
		}
		c, done, err := r.route(ctx, ev.URI, false)
		if err != nil {
			return err
		}
		defer done()
		groups[c] = append(groups[c], ev)
	}
	var firstErr error
	for c, evs := range groups {
		if err := c.DidChangeWatchedFiles(ctx, protocol.DidChangeWatchedFilesParams{Changes: evs}); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

func (r *RoutingProxy) DocumentSymbols(ctx context.Context, params protocol.DocumentSymbolParams) ([]protocol.DocumentSymbol, error) {
	c, done, err := r.route(ctx, params.TextDocument.URI, true)
	if err != nil {
		return nil, err
	}
	defer done()
	return c.DocumentSymbols(ctx, params)
}

func (r *RoutingProxy) Definition(ctx context.Context, params protocol.DefinitionParams) ([]protocol.Location, error) {
	c, done, err := r.route(ctx, params.TextDocument.URI, true)
	if err != nil {
		return nil, err
	}
	defer done()
	return c.Definition(ctx, params)
}

func (r *RoutingProxy) References(ctx context.Context, params protocol.ReferenceParams) ([]protocol.Location, error) {
	c, done, err := r.route(ctx, params.TextDocument.URI, true)
	if err != nil {
		return nil, err
	}
	defer done()
	return c.References(ctx, params)
}

func (r *RoutingProxy) Hover(ctx context.Context, params protocol.HoverParams) (*protocol.Hover, error) {
	c, done, err := r.route(ctx, params.TextDocument.URI, true)
	if err != nil {
		return nil, err
	}
	defer done()
	return c.Hover(ctx, params)
}

func (r *RoutingProxy) PrepareRename(ctx context.Context, params protocol.PrepareRenameParams) (*protocol.PrepareRenameResult, error) {
	c, done, err := r.route(ctx, params.TextDocument.URI, true)
	if err != nil {
		return nil, err
	}
	defer done()
	return c.PrepareRename(ctx, params)
}

func (r *RoutingProxy) Rename(ctx context.Context, params protocol.RenameParams) (*protocol.WorkspaceEdit, error) {
	c, done, err := r.route(ctx, params.TextDocument.URI, true)
	if err != nil {
		return nil, err
	}
	defer done()
	return c.Rename(ctx, params)
}

func (r *RoutingProxy) PrepareCallHierarchy(ctx context.Context, params protocol.PrepareCallHierarchyParams) ([]protocol.CallHierarchyItem, error) {
	c, done, err := r.route(ctx, params.TextDocument.URI, true)
	if err != nil {
		return nil, err
	}
	defer done()
	return c.PrepareCallHierarchy(ctx, params)
}

func (r *RoutingProxy) IncomingCalls(ctx context.Context, params protocol.CallHierarchyIncomingCallsParams) ([]protocol.CallHierarchyIncomingCall, error) {
	c, done, err := r.route(ctx, params.Item.URI, true)
	if err != nil {
		return nil, err
	}
	defer done()
	return c.IncomingCalls(ctx, params)
}

func (r *RoutingProxy) OutgoingCalls(ctx context.Context, params protocol.CallHierarchyOutgoingCallsParams) ([]protocol.CallHierarchyOutgoingCall, error) {
	c, done, err := r.route(ctx, params.Item.URI, true)
	if err != nil {
		return nil, err
	}
	defer done()
	return c.OutgoingCalls(ctx, params)
}

func (r *RoutingProxy) PrepareTypeHierarchy(ctx context.Context, params protocol.PrepareTypeHierarchyParams) ([]protocol.TypeHierarchyItem, error) {
	c, done, err := r.route(ctx, params.TextDocument.URI, true)
	if err != nil {
		return nil, err
	}
	defer done()
	return c.PrepareTypeHierarchy(ctx, params)
}

func (r *RoutingProxy) Supertypes(ctx context.Context, params protocol.TypeHierarchySupertypesParams) ([]protocol.TypeHierarchyItem, error) {
	c, done, err := r.route(ctx, params.Item.URI, true)
	if err != nil {
		return nil, err
	}
	defer done()
	return c.Supertypes(ctx, params)
}

func (r *RoutingProxy) Subtypes(ctx context.Context, params protocol.TypeHierarchySubtypesParams) ([]protocol.TypeHierarchyItem, error) {
	c, done, err := r.route(ctx, params.Item.URI, true)
	if err != nil {
		return nil, err
	}
	defer done()
	return c.Subtypes(ctx, params)
}

var _ lsp.Client = (*RoutingProxy)(nil)
