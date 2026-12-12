package base

import (
	"context"
	"os"
	"sync"

	"github.com/plumbkit/plumb/internal/lsp/protocol"
	"github.com/plumbkit/plumb/internal/paths"
)

// OpenTracker keeps the set of documents an adapter has sent didOpen for, for
// the servers that answer per-document requests only for open documents:
// sourcekit-lsp replies -32001 "No language service for <uri> found", zls
// resolves an unopened file to nothing, and vscode-html-language-server has no
// filesystem access at all. plumb's external-edit model drives servers with
// didChangeWatchedFiles rather than the open-document lifecycle, so those three
// adapters open a document lazily before the first per-document query, keep it
// open, and drop it again when it changes on disk or the last caller holding it
// lets go (Open and Close).
//
// # Hold it as a named field, never embed it
//
// An embedded *OpenTracker would promote Ensure and Refresh into the embedding
// adapter's exported surface, and plumb resolves optional adapter capabilities
// structurally (see the package doc). The lazy-open adapters therefore
// declare it as a named field and call through it, which also keeps each
// ensure-open site visible in the concrete adapter — the set of methods that
// need one differs per server and is deliberately asymmetric.
//
// Concurrency: all methods are safe for concurrent use. OpenTracker holds a
// mutex and is used only through a pointer — never copy it.
type OpenTracker struct {
	base *Adapter

	// languageID is the LSP languageId sent in the didOpen text-document item
	// ("swift", "zig", "html"). Servers key their parser off it.
	languageID string

	mu   sync.Mutex
	open map[string]bool

	// holds counts, per document, the callers that opened it through Open and have
	// not yet closed it. Close sends didClose only when the last of them lets go,
	// so one tool call ending cannot pull a document out from under another that is
	// still querying it. Documents the tracker opened itself (Ensure) hold nothing.
	holds map[string]int
}

// NewOpenTracker creates a tracker that opens documents on a, tagging each
// didOpen with languageID. Errors it returns carry a's server label.
func NewOpenTracker(a *Adapter, languageID string) *OpenTracker {
	return &OpenTracker{base: a, languageID: languageID, open: make(map[string]bool), holds: make(map[string]int)}
}

// Open opens a document for a caller that will Close it when its call ends
// (find_references and the diagnostics tool do): the caller holds the document,
// and the server's copy stays open for as long as any caller does. An adapter
// routes its lsp.Client DidOpen here.
//
// The first holder's text is sent — the caller has just read the file, so it is
// the freshest the server can have — under the tracker's languageId, which the
// caller (a generic tool guessing from the extension) does not know. A copy the
// tracker opened for an earlier query is closed first, because a second didOpen
// for an open document is not allowed. A later holder shares the copy the first
// one opened and sends nothing: a second didOpen would replace a document the
// first holder is mid-request on, and its close would take the document away.
//
// A failed open holds nothing, so the caller's Close for it is not owed.
func (t *OpenTracker) Open(ctx context.Context, params protocol.DidOpenTextDocumentParams) error {
	uri := params.TextDocument.URI
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.holds[uri] == 0 {
		if t.open[uri] {
			_ = t.closeLocked(ctx, uri)
		}
		params.TextDocument.LanguageID = t.languageID
		if err := t.base.DidOpen(ctx, params); err != nil {
			return err
		}
		t.open[uri] = true
	}
	t.holds[uri]++
	return nil
}

// Ensure makes sure uri's current on-disk content is open on the server,
// reading the file and sending didOpen the first time it sees a URI.
// Already-open documents are left untouched, so repeated queries cost nothing.
//
// A document is recorded open only once the didOpen notification has been
// handed to the transport: a failure on either half (reading the file, sending
// the notification) leaves the URI untracked so the next query retries.
func (t *OpenTracker) Ensure(ctx context.Context, uri string) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.open[uri] {
		return nil
	}
	content, err := os.ReadFile(paths.URIToPath(uri))
	if err != nil {
		return Wrap(t.base, "open "+uri, err)
	}
	if err := t.base.DidOpen(ctx, protocol.DidOpenTextDocumentParams{
		TextDocument: protocol.TextDocumentItem{URI: uri, LanguageID: t.languageID, Version: 1, Text: string(content)},
	}); err != nil {
		return err
	}
	t.open[uri] = true
	return nil
}

// Refresh closes any tracked document that appears in changes and forgets it,
// so the next Ensure reopens it with fresh content — didChangeWatchedFiles does
// not update the server's open-document copy.
//
// Callers pass the UNFILTERED change list: the tracker's copy is stale whatever
// the server's watcher globs say, and a document plumb opened is one plumb must
// keep current. Close failures are ignored deliberately — the document is
// dropped from the map either way, and a transport that cannot take a didClose
// cannot take the query that would follow it.
func (t *OpenTracker) Refresh(ctx context.Context, changes []protocol.FileEvent) {
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, c := range changes {
		if t.open[c.URI] {
			_ = t.closeLocked(ctx, c.URI)
		}
	}
}

// Close ends a caller's hold on a document (see Open). When it is the last
// holder's, it sends didClose and forgets the document, so the next Ensure
// reopens it; while another caller still holds the document it sends nothing. An
// adapter routes its lsp.Client DidClose here: a caller that opened the document
// itself for one request (find_references does, so a server serving open
// documents from memory cannot go stale on it) then ends it without leaving the
// tracker believing a document the server dropped is still open, which would
// skip the next query's didOpen.
//
// That closes documents the tracker had open for an earlier query too, not only
// ones the call opened itself: a held document is the call's to release, and the
// next query reopens it for the cost of one didOpen. A request that only Ensures
// the document, holding nothing, is not counted — if it is mid-flight when the
// last holder closes, its answer comes from a document the server just dropped.
//
// A Close with no hold behind it (nothing was opened through Open) closes the
// document unconditionally: the close is the caller's, and the document may be one
// the caller opened some other way. A hold whose document Refresh has already
// closed has nothing left to close. The document is forgotten whether or not the
// notification went: a transport that cannot take a didClose cannot take the query
// that would follow it, and a reopen costs one didOpen.
func (t *OpenTracker) Close(ctx context.Context, params protocol.DidCloseTextDocumentParams) error {
	uri := params.TextDocument.URI
	t.mu.Lock()
	defer t.mu.Unlock()
	switch n := t.holds[uri]; {
	case n > 1:
		t.holds[uri] = n - 1
		return nil
	case n == 1:
		delete(t.holds, uri)
		if !t.open[uri] {
			return nil
		}
	}
	return t.closeLocked(ctx, uri)
}

// closeLocked forgets uri and sends didClose for it. The send stays under the
// lock so a concurrent Ensure cannot slot its didOpen between the two and be
// closed behind its own back. The caller holds t.mu.
func (t *OpenTracker) closeLocked(ctx context.Context, uri string) error {
	delete(t.open, uri)
	return t.base.DidClose(ctx, protocol.DidCloseTextDocumentParams{
		TextDocument: protocol.TextDocumentIdentifier{URI: uri},
	})
}
