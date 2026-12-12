package tools

import (
	"context"
	"time"

	"github.com/plumbkit/plumb/internal/lsp/protocol"
)

// documentCloseTimeout bounds the didClose that ends a call's use of a document
// it opened, which is sent on a context the call's own deadline cannot cancel.
const documentCloseTimeout = 5 * time.Second

// closeDocument sends textDocument/didClose for a document the calling tool
// opened itself, so the server drops its in-memory copy. A server keeps serving
// an open document from that copy, and a later write to the file on disk does
// not update it: a tool that opens a document for one request and walks away
// leaves the next diagnostics answer built on text that is no longer there.
//
// Close only what the call opened. A document some other flow holds open (a
// language server adapter keeping documents open for its own queries, say) is
// not this call's to close, and a call that never opened one has nothing to send.
//
// The notification goes out on ctx's values but not its cancellation: it is
// needed most when the call's deadline has just passed, and a didClose refused
// for that reason would leave the document open. It is best-effort — a transport
// that cannot take a didClose cannot take the next request either.
func closeDocument(ctx context.Context, c fileOpener, uri string) {
	closeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), documentCloseTimeout)
	defer cancel()
	_ = c.DidClose(closeCtx, protocol.DidCloseTextDocumentParams{
		TextDocument: protocol.TextDocumentIdentifier{URI: uri},
	})
}
