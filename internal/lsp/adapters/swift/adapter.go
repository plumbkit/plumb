package swift

import (
	"context"

	"github.com/plumbkit/plumb/internal/lsp"
	"github.com/plumbkit/plumb/internal/lsp/adapters/base"
	"github.com/plumbkit/plumb/internal/lsp/jsonrpc"
	"github.com/plumbkit/plumb/internal/lsp/protocol"
)

// Adapter implements lsp.Client for sourcekit-lsp.
//
// sourcekit-lsp expects a rootUri pointing at the SwiftPM package root (the
// directory containing Package.swift) and derives per-file compiler arguments
// from the package's build plan. It registers file watchers dynamically via
// client/registerCapability, which the embedded base answers so
// DidChangeWatchedFiles events are filtered to the registered globs.
//
// The 23 lsp.Client methods come from base.Adapter, which labels each error
// "sourcekit-lsp <label>: <cause>". This package overrides the ones that need
// the document open first (sourcekit-lsp replies -32001 "No language service
// for <uri> found" otherwise) and Definition, whose reply may be a bare single
// Location.
//
// Concurrency: all exported methods are safe for concurrent use.
type Adapter struct {
	*base.Adapter

	// open is held as a NAMED field, never embedded: embedding it would promote
	// Ensure and Refresh into this adapter's exported surface, which plumb
	// resolves structurally (see the base package doc).
	open *base.OpenTracker
}

// Compile-time contract check: a mis-signed method fails here, in this package,
// rather than as a confusing error wherever the adapter is used as an lsp.Client.
var _ lsp.Client = (*Adapter)(nil)

// New creates an Adapter wired to conn. The caller must call Initialize before
// any query method.
func New(conn jsonrpc.Caller) *Adapter {
	b := base.New(conn, "sourcekit-lsp")
	return &Adapter{Adapter: b, open: base.NewOpenTracker(b, "swift")}
}

// DefaultInitParams returns InitializeParams suitable for sourcekit-lsp.
// rootURI must be a file:// URI pointing to the SwiftPM package root.
// sourcekit-lsp needs no initialization options for plumb's use — it derives
// build settings from the package — so none are sent.
func DefaultInitParams(rootURI string) protocol.InitializeParams {
	return protocol.InitializeParams{
		ProcessID:    protocol.ProcessID(),
		ClientInfo:   &protocol.ClientInfo{Name: "plumb", Version: "dev"},
		RootURI:      rootURI,
		Capabilities: protocol.DefaultClientCapabilities(),
	}
}

// ── Document lifecycle ───────────────────────────────────────────────────────

// DidChangeWatchedFiles notifies sourcekit-lsp that one or more files changed on
// disk, first dropping any lazily-opened copy of a changed document so the next
// query reopens it with fresh content. The tracker sees the UNFILTERED changes:
// plumb's copy is stale whatever the server's watcher globs say. The base then
// filters and forwards, unaffected by this — params is a value.
func (a *Adapter) DidChangeWatchedFiles(ctx context.Context, params protocol.DidChangeWatchedFilesParams) error {
	a.open.Refresh(ctx, params.Changes)
	return a.Adapter.DidChangeWatchedFiles(ctx, params)
}

// DidOpen and DidClose open and close a document through the tracker, which
// counts the callers holding it: a tool call that opens a document for its
// requests and closes it again does not take it away from another call still
// querying it, and the next query reopens one that was closed rather than
// assuming it open: sourcekit-lsp answers -32001 for a document it does not hold.
func (a *Adapter) DidOpen(ctx context.Context, params protocol.DidOpenTextDocumentParams) error {
	return a.open.Open(ctx, params)
}

func (a *Adapter) DidClose(ctx context.Context, params protocol.DidCloseTextDocumentParams) error {
	return a.open.Close(ctx, params)
}

// ── Queries ──────────────────────────────────────────────────────────────────

// DocumentSymbols returns all symbols in the document.
func (a *Adapter) DocumentSymbols(ctx context.Context, params protocol.DocumentSymbolParams) ([]protocol.DocumentSymbol, error) {
	if err := a.open.Ensure(ctx, params.TextDocument.URI); err != nil {
		return nil, err
	}
	return a.Adapter.DocumentSymbols(ctx, params)
}

// Definition returns the definition location(s) for the symbol at pos.
func (a *Adapter) Definition(ctx context.Context, params protocol.DefinitionParams) ([]protocol.Location, error) {
	if err := a.open.Ensure(ctx, params.TextDocument.URI); err != nil {
		return nil, err
	}
	// definition returns Location | Location[] | LocationLink[] | null (and some
	// servers a bare single Location), so decode the union, not just []Location.
	raw, err := base.CallRaw(ctx, a.Adapter, "definition", protocol.MethodDefinition, params)
	if err != nil {
		return nil, err
	}
	locs, err := protocol.DecodeLocations(raw)
	if err != nil {
		return nil, base.Wrap(a.Adapter, "definition", err)
	}
	return locs, nil
}

// References returns all references to the symbol at pos.
func (a *Adapter) References(ctx context.Context, params protocol.ReferenceParams) ([]protocol.Location, error) {
	if err := a.open.Ensure(ctx, params.TextDocument.URI); err != nil {
		return nil, err
	}
	return a.Adapter.References(ctx, params)
}

// Hover returns hover information at pos.
func (a *Adapter) Hover(ctx context.Context, params protocol.HoverParams) (*protocol.Hover, error) {
	if err := a.open.Ensure(ctx, params.TextDocument.URI); err != nil {
		return nil, err
	}
	return a.Adapter.Hover(ctx, params)
}

// ── Edits ────────────────────────────────────────────────────────────────────

// PrepareRename checks whether rename is valid at pos.
func (a *Adapter) PrepareRename(ctx context.Context, params protocol.PrepareRenameParams) (*protocol.PrepareRenameResult, error) {
	if err := a.open.Ensure(ctx, params.TextDocument.URI); err != nil {
		return nil, err
	}
	return a.Adapter.PrepareRename(ctx, params)
}

// Rename performs a workspace-wide rename. It opens the document first, like
// Definition/References/PrepareRename: sourcekit-lsp answers a rename only for a
// document opened via didOpen, and a caller may invoke Rename without a
// preceding PrepareRename, so without this the server would reply -32001 "No
// language service found". The zls adapter deliberately does not.
func (a *Adapter) Rename(ctx context.Context, params protocol.RenameParams) (*protocol.WorkspaceEdit, error) {
	if err := a.open.Ensure(ctx, params.TextDocument.URI); err != nil {
		return nil, err
	}
	return a.Adapter.Rename(ctx, params)
}

// ── Call hierarchy ───────────────────────────────────────────────────────────

// PrepareCallHierarchy resolves the call-hierarchy item at pos.
func (a *Adapter) PrepareCallHierarchy(ctx context.Context, params protocol.PrepareCallHierarchyParams) ([]protocol.CallHierarchyItem, error) {
	if err := a.open.Ensure(ctx, params.TextDocument.URI); err != nil {
		return nil, err
	}
	return a.Adapter.PrepareCallHierarchy(ctx, params)
}

// ── Type hierarchy ───────────────────────────────────────────────────────────

// PrepareTypeHierarchy resolves the type-hierarchy item at pos.
func (a *Adapter) PrepareTypeHierarchy(ctx context.Context, params protocol.PrepareTypeHierarchyParams) ([]protocol.TypeHierarchyItem, error) {
	if err := a.open.Ensure(ctx, params.TextDocument.URI); err != nil {
		return nil, err
	}
	return a.Adapter.PrepareTypeHierarchy(ctx, params)
}
