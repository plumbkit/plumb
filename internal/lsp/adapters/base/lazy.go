package base

import (
	"context"

	"github.com/plumbkit/plumb/internal/lsp"
	"github.com/plumbkit/plumb/internal/lsp/jsonrpc"
	"github.com/plumbkit/plumb/internal/lsp/protocol"
)

// LazyAdapter is an Adapter for a server that answers per-document requests only for
// documents it holds open, and answers a request for any other with nothing at all:
// pyright and typescript-language-server, measured against the real servers, return
// no symbols, no definition, no references and an empty rename edit for a document
// that is not open, so that find_references by symbol_name reported a symbol that
// exists as "No symbol named". It opens the document before each such request, holds it
// open for the length of the request (OpenTracker.Hold), and drops its copy when the
// file changes on disk (OpenTracker.Refresh), so the set of requests that open a
// document, and the guard against another call's close, live here once for every
// adapter that needs them rather than in each.
//
// The requests are the ones those two servers were measured to need, and no others:
// prepareRename answers the same either way, and neither implements the type
// hierarchy. A server with a different need (sourcekit-lsp, zls, the HTML server,
// kotlin-lsp) holds the tracker itself and says which of its methods hold; the table
// in the conformance package records each server's measured need, in both directions.
//
// A LazyAdapter exports exactly the lsp.Client surface, and the adapters that embed it
// add only their own optional methods: it keeps the tracker as a named field, never an
// embedded one, for the reason given on OpenTracker.
//
// Concurrency: all exported methods are safe for concurrent use.
type LazyAdapter struct {
	*Adapter

	open *OpenTracker
}

// Compile-time contract check, as for Adapter: a mis-signed override fails here.
var _ lsp.Client = (*LazyAdapter)(nil)

// LazyOption configures a LazyAdapter at construction.
type LazyOption func(*LazyAdapter)

// WithPublishWatch makes the adapter re-sync a document its server stays quiet about
// (see PublishWatch). A watch that does nothing (a zero After or Max) is not started.
func WithPublishWatch(cfg PublishWatch) LazyOption {
	return withPublishWatch(cfg, realTimer)
}

func withPublishWatch(cfg PublishWatch, timer timerFunc) LazyOption {
	return func(a *LazyAdapter) {
		if cfg.enabled() {
			newPublishWatcher(a.open, cfg, timer)
		}
	}
}

// NewLazyAdapter creates a LazyAdapter wired to conn, labelling every error it returns
// with server. languageID names the languageId of each document it opens itself; the
// caller must call Initialize before any query method.
func NewLazyAdapter(conn jsonrpc.Caller, server string, languageID func(uri string) string, opts ...LazyOption) *LazyAdapter {
	a := New(conn, server)
	l := &LazyAdapter{Adapter: a, open: NewOpenTrackerFor(a, languageID)}
	for _, opt := range opts {
		opt(l)
	}
	return l
}

// held runs call with uri held open on t for as long as it takes: the document is
// opened if it is not, and no caller's close takes it from under the request.
func held[T any](ctx context.Context, t *OpenTracker, uri string, call func() (T, error)) (T, error) {
	release, err := t.Hold(ctx, uri)
	if err != nil {
		var zero T
		return zero, err
	}
	defer release()
	return call()
}

// DidChangeWatchedFiles forwards the change to the server after dropping any copy of
// a changed document this adapter opened itself, so the next request reopens it with
// the new content. The tracker sees the UNFILTERED changes: its copy is stale whatever
// the server's watcher globs say.
func (a *LazyAdapter) DidChangeWatchedFiles(ctx context.Context, params protocol.DidChangeWatchedFilesParams) error {
	a.open.Refresh(ctx, params.Changes)
	return a.Adapter.DidChangeWatchedFiles(ctx, params)
}

// DocumentSymbols returns all symbols in the document.
func (a *LazyAdapter) DocumentSymbols(ctx context.Context, params protocol.DocumentSymbolParams) ([]protocol.DocumentSymbol, error) {
	return held(ctx, a.open, params.TextDocument.URI, func() ([]protocol.DocumentSymbol, error) {
		return a.Adapter.DocumentSymbols(ctx, params)
	})
}

// Definition returns the definition location(s) for the symbol at pos.
func (a *LazyAdapter) Definition(ctx context.Context, params protocol.DefinitionParams) ([]protocol.Location, error) {
	return held(ctx, a.open, params.TextDocument.URI, func() ([]protocol.Location, error) {
		return a.Adapter.Definition(ctx, params)
	})
}

// References returns all references to the symbol at pos.
func (a *LazyAdapter) References(ctx context.Context, params protocol.ReferenceParams) ([]protocol.Location, error) {
	return held(ctx, a.open, params.TextDocument.URI, func() ([]protocol.Location, error) {
		return a.Adapter.References(ctx, params)
	})
}

// Hover returns hover information at pos.
func (a *LazyAdapter) Hover(ctx context.Context, params protocol.HoverParams) (*protocol.Hover, error) {
	return held(ctx, a.open, params.TextDocument.URI, func() (*protocol.Hover, error) {
		return a.Adapter.Hover(ctx, params)
	})
}

// PrepareCallHierarchy resolves the call-hierarchy item at pos.
func (a *LazyAdapter) PrepareCallHierarchy(ctx context.Context, params protocol.PrepareCallHierarchyParams) ([]protocol.CallHierarchyItem, error) {
	return held(ctx, a.open, params.TextDocument.URI, func() ([]protocol.CallHierarchyItem, error) {
		return a.Adapter.PrepareCallHierarchy(ctx, params)
	})
}

// Rename performs a workspace-wide rename. The server answers it with an empty edit
// for a document that is not open, which a caller reads as a rename that changes
// nothing.
func (a *LazyAdapter) Rename(ctx context.Context, params protocol.RenameParams) (*protocol.WorkspaceEdit, error) {
	return held(ctx, a.open, params.TextDocument.URI, func() (*protocol.WorkspaceEdit, error) {
		return a.Adapter.Rename(ctx, params)
	})
}
