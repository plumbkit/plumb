package base

import (
	"container/list"
	"context"
	"crypto/sha256"
	"os"
	"sync"

	"github.com/plumbkit/plumb/internal/lsp"
	"github.com/plumbkit/plumb/internal/lsp/protocol"
	"github.com/plumbkit/plumb/internal/paths"
)

// OpenTracker accounts for the documents an adapter has open on its server. Every
// Adapter has exactly one, and its DidOpen and DidClose go through it, so the
// accounting is the same for all nine adapters and lives in one place.
//
// # Holders
//
// A tool call that opens a document for the length of the call and closes it again
// (find_references and the diagnostics tool's open-and-wait do) is a holder. The
// first holder's didOpen goes out; later holders share that open and send nothing;
// the didClose goes out when the last holder lets go (Open and Close). Without the
// count, two calls on one file open it twice, and the first to finish closes it
// under the second, which then queries a server that no longer has it.
//
// # Lazy opening
//
// A few servers answer per-document requests only for open documents:
// sourcekit-lsp replies -32001 "No language service for <uri> found", zls
// resolves an unopened file to nothing, pyright and typescript-language-server
// answer a request for a closed document with no symbols, no definition and no
// references, and vscode-html-language-server has no filesystem access at all.
// plumb's external-edit model drives servers with
// didChangeWatchedFiles rather than the open-document lifecycle, so those
// adapters open a document lazily before a per-document request, keep it open,
// and drop it again when it changes on disk (Ensure, Hold and Refresh). Such an
// adapter takes the tracker from NewOpenTracker, which also names the languageId
// its didOpens carry. An adapter whose server needs exactly the set of requests
// pyright and typescript-language-server do embeds LazyAdapter, which holds that
// set once, instead of declaring the tracker and each override itself.
//
// A document the tracker opened for a query is the tracker's own, and two things bound
// it. At most maxUnheldDocuments of them are kept open that nothing holds: opening one
// more closes, and announces, the least recently used. And the file is statted at each
// query, so a copy whose file changed is opened again even where the watcher is not
// looking (vendor, node_modules, dist and the other directories it skips, and any
// event it lost): without that, such a document was served stale for as long as it
// stayed open. Documents a caller holds, and ones a request is in flight on, are the
// holder's and are never closed by either.
//
// # Hold it as a named field, never embed it
//
// An embedded *OpenTracker would promote Ensure, Hold and Refresh into the
// embedding adapter's exported surface, and plumb resolves optional adapter
// capabilities structurally (see the package doc). A lazy-opening adapter therefore
// declares the tracker as a named field and calls through it, which also keeps
// each ensure-open site visible in the concrete adapter — the set of methods that
// need one differs per server and is deliberately asymmetric.
//
// Concurrency: all methods are safe for concurrent use. OpenTracker holds a
// mutex and is used only through a pointer — never copy it.
type OpenTracker struct {
	base *Adapter

	// languageID, when set, names the LSP languageId every didOpen of a document is
	// tagged with ("swift", "zig", "html"; or, for a server that serves several
	// languages, one worked out from the document's own URI): servers key their parser
	// off it, and a caller that guesses it from an extension does not know it. Unset
	// leaves the caller's own.
	languageID func(uri string) string

	mu   sync.Mutex
	open map[string]bool // documents the server holds open, by plumb's account

	// sent holds the digest of the text each open document was last sent with (see
	// OutdatedDocuments).
	sent map[string][sha256.Size]byte

	// holds counts, per document, the callers that opened it through Open and have
	// not yet closed it. Documents the tracker opened itself (Ensure) hold nothing.
	holds map[string]int

	// requests counts, per document, the requests in flight under a Hold. A
	// document with a request in flight is not closed (see Close and Open).
	requests map[string]int

	// own holds the documents the tracker opened itself for a query (Ensure, Hold),
	// as opposed to the ones a caller opened and holds, and recent orders them by use,
	// most recent first. They are bounded (see maxUnheldDocuments) and checked for a
	// change on disk the watcher did not report (see changedOnDiskLocked).
	own    map[string]*ownedDoc
	recent *list.List
}

func newOpenTracker(a *Adapter) *OpenTracker {
	return &OpenTracker{
		base:     a,
		open:     make(map[string]bool),
		sent:     make(map[string][sha256.Size]byte),
		holds:    make(map[string]int),
		requests: make(map[string]int),
		own:      make(map[string]*ownedDoc),
		recent:   list.New(),
	}
}

// NewOpenTracker returns a's tracker for an adapter that opens documents lazily,
// tagging each didOpen with languageID. Call it while constructing the adapter,
// before it is shared. Errors the tracker returns carry a's server label.
func NewOpenTracker(a *Adapter, languageID string) *OpenTracker {
	if languageID == "" {
		return a.docs
	}
	return NewOpenTrackerFor(a, func(string) string { return languageID })
}

// NewOpenTrackerFor is NewOpenTracker for a server that serves more than one
// language (typescript-language-server: TypeScript and JavaScript, each with its JSX
// variant): languageID names the languageId of the document at uri.
func NewOpenTrackerFor(a *Adapter, languageID func(uri string) string) *OpenTracker {
	a.docs.languageID = languageID
	return a.docs
}

// wire sends the document notifications straight to the server, without the
// holder accounting Adapter.DidOpen and DidClose do through the tracker. It is
// what the tracker itself sends with, and an lsp.DocumentCloser, and it is the one
// place a didOpen or didClose leaves the adapter, which makes it the one place that
// tells the adapter's subscribers about it (see protocol.MethodPlumbDocumentOpened).
// The subscribers hear BEFORE the notification goes out, so that nothing the server
// answers it with can reach them first.
type wire struct{ a *Adapter }

func (w wire) DidOpen(ctx context.Context, params protocol.DidOpenTextDocumentParams) error {
	w.a.announce(protocol.MethodPlumbDocumentOpened, protocol.DocumentEventParams{URI: params.TextDocument.URI})
	return Notify(ctx, w.a, "didOpen", protocol.MethodDidOpen, params)
}

func (w wire) DidClose(ctx context.Context, params protocol.DidCloseTextDocumentParams) error {
	w.a.announce(protocol.MethodPlumbDocumentClosed, protocol.DocumentEventParams{URI: params.TextDocument.URI})
	return Notify(ctx, w.a, "didClose", protocol.MethodDidClose, params)
}

// Open opens a document for a caller that will Close it when its call ends: the
// caller holds the document, and the server's copy stays open for as long as any
// caller does. Adapter.DidOpen routes here.
//
// The first holder's text is sent — the caller has just read the file, so it is
// the freshest the server can have. A copy the tracker opened for an earlier query
// is closed first, because a second didOpen for an open document is not allowed;
// unless a request is in flight on it, in which case the copy is shared, because
// closing it would take the document out from under the request. A later holder
// shares the copy the first one opened and sends nothing: a second didOpen would
// replace a document the first holder is mid-request on, and its close would take
// the document away. That holds only while the server HAS the document: when a
// Refresh has closed it since (the file changed under the first holder), the later
// holder opens it again, because sharing a copy that is gone leaves it asking the
// server about a document the server does not hold.
//
// A failed open holds nothing, so the caller's Close for it is not owed. The
// transport finishes a write the caller's context has given up on, so a refused
// didOpen may still reach the server: the tracker then sends the didClose itself,
// rather than leave a document open that nobody holds.
func (t *OpenTracker) Open(ctx context.Context, params protocol.DidOpenTextDocumentParams) error {
	uri := params.TextDocument.URI
	t.mu.Lock()
	defer t.mu.Unlock()
	if !t.open[uri] || t.unheldLocked(uri) {
		if t.open[uri] {
			_ = t.closeLocked(ctx, uri)
		}
		if t.languageID != nil {
			params.TextDocument.LanguageID = t.languageID(uri)
		}
		if err := t.openLocked(ctx, params); err != nil {
			return err
		}
	}
	t.holds[uri]++
	return nil
}

// openLocked sends didOpen and records the document open. When the send fails its
// outcome is unknown, so it closes the document again (see Open). The caller holds
// t.mu.
func (t *OpenTracker) openLocked(ctx context.Context, params protocol.DidOpenTextDocumentParams) error {
	w := wire{t.base}
	if err := w.DidOpen(ctx, params); err != nil {
		_ = lsp.CloseDocument(ctx, w, params.TextDocument.URI)
		return err
	}
	t.open[params.TextDocument.URI] = true
	t.sent[params.TextDocument.URI] = sha256.Sum256([]byte(params.TextDocument.Text))
	return nil
}

// Ensure makes sure uri's current on-disk content is open on the server,
// reading the file and sending didOpen the first time it sees a URI.
// Already-open documents are left untouched, so repeated queries cost a stat of the
// file: a document the tracker opened itself is opened again if the file has changed
// since, which the watcher does not always say (see changedOnDiskLocked). The tracker
// keeps at most maxUnheldDocuments such documents open that nothing holds, closing the
// least recently used when a new one would exceed it.
//
// A document is recorded open only once the didOpen notification has been
// handed to the transport: a failure on either half (reading the file, sending
// the notification) leaves the URI untracked so the next query retries.
func (t *OpenTracker) Ensure(ctx context.Context, uri string) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.ensureLocked(ctx, uri)
}

func (t *OpenTracker) ensureLocked(ctx context.Context, uri string) error {
	if t.open[uri] {
		if !t.changedOnDiskLocked(uri) {
			t.touchLocked(uri)
			return nil
		}
		_ = t.closeLocked(ctx, uri) // the copy is out of date: open the file again below
	}
	path := paths.URIToPath(uri)
	stamp, _ := stampOf(path) // before the read: a file that changes between the two is reopened next time
	content, err := os.ReadFile(path)
	if err != nil {
		return Wrap(t.base, "open "+uri, err)
	}
	if err := t.openLocked(ctx, protocol.DidOpenTextDocumentParams{
		TextDocument: protocol.TextDocumentItem{URI: uri, LanguageID: t.languageIDOf(uri), Version: 1, Text: string(content)},
	}); err != nil {
		return err
	}
	t.adoptLocked(uri, stamp)
	t.trimLocked(ctx)
	return nil
}

// languageIDOf is the languageId a didOpen the tracker sends for uri carries: the
// adapter's own, or none when the adapter names none.
func (t *OpenTracker) languageIDOf(uri string) string {
	if t.languageID == nil {
		return ""
	}
	return t.languageID(uri)
}

// Hold is Ensure for the length of one request: it opens uri if it is not open,
// and the returned release ends the hold once the request is answered. While a
// request is in flight on the document, no caller's Close sends the didClose that
// would take the document out from under it. A request that only Ensured had no
// such protection: another call's last Close could pull the document between the
// Ensure and the request, and a symbol that exists was not found.
//
// Releasing does not close the document. It stays open, as an Ensure leaves it,
// until it changes on disk (Refresh) or a caller's Open finds no request on it and
// replaces it. So a Close that arrives while a request is in flight sends nothing,
// and a lazy-opening adapter's document can outlive the last holder that way. The
// next Open closes it first. Past maxUnheldDocuments such documents the least
// recently used is closed, and announced, when a request on it ends or a new one
// opens. release is safe to call more than once.
func (t *OpenTracker) Hold(ctx context.Context, uri string) (release func(), err error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if err := t.ensureLocked(ctx, uri); err != nil {
		return nil, err
	}
	t.requests[uri]++
	var once sync.Once
	return func() {
		once.Do(func() {
			t.mu.Lock()
			defer t.mu.Unlock()
			if t.requests[uri]--; t.requests[uri] <= 0 {
				delete(t.requests, uri)
			}
			t.trimLocked(ctx)
		})
	}, nil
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
// reopens it; while another caller still holds the document it sends nothing.
// Adapter.DidClose routes here: a caller that opened the document itself for one
// request (find_references does, so a server serving open documents from memory
// cannot go stale on it) then ends it without leaving the tracker believing a
// document the server dropped is still open, which would skip the next query's
// didOpen.
//
// That closes documents the tracker had open for an earlier query too, not only
// ones the call opened itself: a held document is the call's to release, and the
// next query reopens it for the cost of one didOpen. The exception is a document a
// request is in flight on (see Hold): it stays open.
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
	if t.requests[uri] > 0 {
		return nil
	}
	return t.closeLocked(ctx, uri)
}

// closeLocked forgets uri and sends didClose for it. The send stays under the
// lock so a concurrent Ensure cannot slot its didOpen between the two and be
// closed behind its own back. The caller holds t.mu.
func (t *OpenTracker) closeLocked(ctx context.Context, uri string) error {
	delete(t.open, uri)
	delete(t.sent, uri)
	t.forgetOwnLocked(uri)
	return wire{t.base}.DidClose(ctx, protocol.DidCloseTextDocumentParams{
		TextDocument: protocol.TextDocumentIdentifier{URI: uri},
	})
}
