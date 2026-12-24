package base

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"maps"
	"os"
	"time"

	"github.com/plumbkit/plumb/internal/lsp"
	"github.com/plumbkit/plumb/internal/lsp/jsonrpc"
	"github.com/plumbkit/plumb/internal/lsp/protocol"
	"github.com/plumbkit/plumb/internal/paths"
)

// touchBarrierTimeout bounds how long Touch waits for the server to say that it has
// handled the first half, and touchBarrierPerDocument how much longer it may take for
// each document: gopls needs about 17 ms for one on plumb's own source. The tracker is
// locked meanwhile.
const (
	touchBarrierTimeout     = 2 * time.Second
	touchBarrierPerDocument = 100 * time.Millisecond
)

// Touch opens documents and closes them again, for a server that analyses closed
// documents too and applies what it has been told of only when an editor does something
// (gopls). A document some caller holds open is closed and opened again instead, with
// the given text, so that the server stops answering from the text it was opened with.
// Either way each document ends as it was. Touch reports whether the server has handled
// it; if not, it has to be done again before the server's answers can be relied on.
//
// Between the two halves it waits until the server has handled the first, and then calls
// handled, in which the caller announces the touch (AnnounceTouched). By then the server
// has given up every analysis of the files as they were, and the second half makes it
// publish for the documents once more, so that what it publishes after the announcement
// is about the files as they are, and a publish is certain to come. Announced after the
// second half, the touch could come behind the only publish there is.
//
// It is not announced as an open and a close, after which the server's first empty
// publish is not believed: here that publish is an analysis.
//
// Nothing is sent once ctx has ended. From then on both halves go out whatever becomes
// of ctx: one without the other would leave a document in the wrong state.
func Touch(ctx context.Context, a *Adapter, docs []protocol.TextDocumentItem, handled func()) (bool, error) {
	t := a.docs
	t.mu.Lock()
	defer t.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return false, err // it ran out while waiting for the lock
	}
	var err error
	for _, doc := range docs {
		err = errors.Join(err, touchHalf(ctx, a, doc, !t.open[doc.URI]))
	}
	done := err == nil && handledSoFar(ctx, a, len(docs))
	if done {
		handled()
	}
	// Sent even when the first half failed: what became of that is not known (see
	// openLocked).
	for _, doc := range docs {
		err = errors.Join(err, touchHalf(ctx, a, doc, t.open[doc.URI]))
		if t.open[doc.URI] {
			t.sent[doc.URI] = sha256.Sum256([]byte(doc.Text))
		}
	}
	return done && err == nil, err
}

// OutdatedDocuments returns the URIs of the documents open on the server with a text that
// is no longer the one on disk: the file has changed since, or had when it was opened. A
// document whose file cannot be read is left out.
func OutdatedDocuments(a *Adapter) []string {
	a.docs.mu.Lock()
	sent := maps.Clone(a.docs.sent)
	a.docs.mu.Unlock()
	var uris []string
	for uri, digest := range sent {
		if content, err := os.ReadFile(paths.URIToPath(uri)); err == nil && sha256.Sum256(content) != digest {
			uris = append(uris, uri)
		}
	}
	return uris
}

// touchHalf sends doc's didOpen, or its didClose.
func touchHalf(ctx context.Context, a *Adapter, doc protocol.TextDocumentItem, open bool) error {
	if open {
		return notifyRegardless(ctx, a, "didOpen", protocol.MethodDidOpen, protocol.DidOpenTextDocumentParams{TextDocument: doc})
	}
	return notifyRegardless(ctx, a, "didClose", protocol.MethodDidClose, protocol.DidCloseTextDocumentParams{
		TextDocument: protocol.TextDocumentIdentifier{URI: doc.URI},
	})
}

// notifyRegardless sends a notification on a context that ctx cannot cancel.
func notifyRegardless(ctx context.Context, a *Adapter, op, method string, params any) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), lsp.CloseTimeout)
	defer cancel()
	return Notify(ctx, a, op, method, params)
}

// handledSoFar waits until the server has handled everything sent to it and a's
// subscribers have been told all it said until then, and reports whether that is so. A
// server that handles messages in order answers a request for a method it does not know
// as soon as it reaches it. docs is how many documents it has just been sent.
func handledSoFar(ctx context.Context, a *Adapter, docs int) bool {
	ctx, cancel := context.WithTimeout(ctx, touchBarrierTimeout+time.Duration(docs)*touchBarrierPerDocument)
	defer cancel()
	_, err := Call[json.RawMessage](ctx, a, "barrier", protocol.MethodPlumbBarrier, struct{}{})
	if err != nil && !jsonrpc.IsMethodNotFound(err) {
		return false
	}
	conn, ok := a.conn.(interface {
		NotificationsDelivered(ctx context.Context) error
	})
	return !ok || conn.NotificationsDelivered(ctx) == nil
}
