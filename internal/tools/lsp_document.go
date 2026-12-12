package tools

import (
	"context"

	"github.com/plumbkit/plumb/internal/lsp"
	"github.com/plumbkit/plumb/internal/lsp/protocol"
)

// DocumentObserver is told when a tool opens or closes a document on a language
// server, so the diagnostics cache can tell the server's reaction to a close from
// an analysis of the file. Both calls come BEFORE the notification goes out; see
// cache.Invalidator.DocumentClosed for why the order matters.
//
// *cache.Invalidator is one, and so is the daemon's routing proxy over the
// per-language invalidators. A nil DocumentObserver is the no-op: not every
// tool has a diagnostics cache behind it.
type DocumentObserver interface {
	DocumentOpened(uri string)
	DocumentClosed(uri string)
}

// openDocument sends textDocument/didOpen for a document the calling tool opens
// itself, announcing it to docs first. The tool owns the matching closeDocument.
func openDocument(ctx context.Context, c fileOpener, docs DocumentObserver, item protocol.TextDocumentItem) error {
	if docs != nil {
		docs.DocumentOpened(item.URI)
	}
	return c.DidOpen(ctx, protocol.DidOpenTextDocumentParams{TextDocument: item})
}

// closeDocument sends textDocument/didClose for a document the calling tool
// opened itself, so the server drops its in-memory copy (lsp.CloseDocument says
// why that matters and how the notification outlives the call's deadline),
// announcing it to docs first.
//
// Close what the call opened, once. The call is one of possibly several that hold
// the document: a language server adapter that keeps documents open for its own
// queries counts the holders and only sends the close when the last one lets go
// (base.OpenTracker), so a document another call is still using stays open.
func closeDocument(ctx context.Context, c fileOpener, docs DocumentObserver, uri string) {
	if docs != nil {
		docs.DocumentClosed(uri)
	}
	_ = lsp.CloseDocument(ctx, c, uri)
}

// documentObserverOf returns src as a DocumentObserver when it is one, and nil
// when it is not (a bare diagnostics source in a test, say).
func documentObserverOf(src any) DocumentObserver {
	docs, _ := src.(DocumentObserver)
	return docs
}
