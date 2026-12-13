package lsp

import (
	"context"
	"time"

	"github.com/plumbkit/plumb/internal/lsp/protocol"
)

// CloseTimeout bounds the didClose CloseDocument sends.
const CloseTimeout = 5 * time.Second

// DocumentCloser is the part of a Client that ends a document: DidClose, and
// nothing a caller closing a document it opened could misuse.
type DocumentCloser interface {
	DidClose(ctx context.Context, params protocol.DidCloseTextDocumentParams) error
}

// CloseDocument sends textDocument/didClose for a document the caller opened
// itself, so the server drops its in-memory copy. A server keeps serving an open
// document from that copy, and a later write to the file on disk does not update
// it: a flow that opens a document for one request and walks away leaves the next
// answer built on text that is no longer there.
//
// The notification goes out on ctx's values but not its cancellation. It is needed
// most when the caller's deadline has just passed, and a didClose refused for that
// reason would leave the document open. CloseTimeout bounds it instead.
//
// What to close is the caller's call: this sends the notification it is asked to.
// A document some other flow holds open is not the caller's to close.
//
// The returned error is the transport's. Callers close on a path out of a request
// that has already succeeded or failed, so they typically drop it — a transport
// that cannot take a didClose cannot take the next request either.
func CloseDocument(ctx context.Context, c DocumentCloser, uri string) error {
	closeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), CloseTimeout)
	defer cancel()
	return c.DidClose(closeCtx, protocol.DidCloseTextDocumentParams{
		TextDocument: protocol.TextDocumentIdentifier{URI: uri},
	})
}
