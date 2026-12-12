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
// itself, announcing it to docs first. The tool owns the matching closeDocument,
// unless the open fails.
//
// A failed open is not necessarily one that never happened: the transport finishes
// a write the call's context has given up on. The adapter then sends the didClose
// itself (base.OpenTracker.Open), so the open is announced as closed too, for the
// server's answer to that close not to be mistaken for an analysis. Only the
// failure tells the tool, so the announcement follows the adapter's close rather
// than precedes it; an answer that beats it is not recorded either, because
// announcing a close drops the snapshot.
func openDocument(ctx context.Context, c fileOpener, docs DocumentObserver, item protocol.TextDocumentItem) error {
	if docs != nil {
		docs.DocumentOpened(item.URI)
	}
	if err := c.DidOpen(ctx, protocol.DidOpenTextDocumentParams{TextDocument: item}); err != nil {
		if docs != nil {
			docs.DocumentClosed(item.URI)
		}
		return err
	}
	return nil
}

// closeDocument sends textDocument/didClose for a document the calling tool
// opened itself, so the server drops its in-memory copy (lsp.CloseDocument says
// why that matters and how the notification outlives the call's deadline),
// announcing it to docs first.
//
// Close what the call opened, once. The call is one of possibly several that hold
// the document: every adapter counts the holders (base.OpenTracker) and sends the
// close only when the last one lets go, so a document another call is still using
// stays open.
func closeDocument(ctx context.Context, c fileOpener, docs DocumentObserver, uri string) {
	if docs != nil {
		docs.DocumentClosed(uri)
	}
	_ = lsp.CloseDocument(ctx, c, uri)
}
