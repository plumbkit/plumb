package base

import (
	"context"
	"encoding/json"
	"os"
	"sync"
	"time"

	"github.com/plumbkit/plumb/internal/lsp"
	"github.com/plumbkit/plumb/internal/lsp/protocol"
	"github.com/plumbkit/plumb/internal/paths"
)

// PublishWatch tells a LazyAdapter to re-sync a document its server has gone quiet
// about. typescript-language-server is the server that needs it: it publishes a
// document's diagnostics only when they differ from the last it held for the file, and
// it keeps that record for a file it has closed. When the analysis of a document
// finishes after the document was closed (a busy server, or a short-lived open) the
// record is complete and empty; the document, opened again and analysed again, is still
// empty, and the server publishes nothing for as long as it stays open. A caller waiting
// for diagnostics then waits out its whole timeout for a report that is not coming.
//
// Closing the document drops the record, so the watch re-syncs a document that has
// stayed open for After without a single publish for it: it closes it and opens it
// again (see OpenTracker.resync).
type PublishWatch struct {
	// After is how long a document may stay open with no publish for it before it is
	// re-synced, and how long the watch waits between one re-sync and the next.
	After time.Duration

	// Max is how many times a document is re-synced before the watch gives up on it.
	// A publish for the document ends the watch and starts the count again. Re-syncing
	// closes and opens the document, so the bound keeps a server that has nothing to
	// publish for a document from being asked to open it for ever.
	Max int
}

// enabled reports whether the watch does anything.
func (c PublishWatch) enabled() bool { return c.After > 0 && c.Max > 0 }

// timerFunc runs f once after d and returns the function that cancels it, reporting
// whether it did so before f began. realTimer is the one in use; a test supplies its own
// to fire a timer without waiting.
type timerFunc func(d time.Duration, f func()) (stop func() bool)

func realTimer(d time.Duration, f func()) func() bool { return time.AfterFunc(d, f).Stop }

// waiting is a document that is open and has not been published for yet: the function
// that cancels the timer that will re-sync it, which arming of the timer that is (so that
// a timer that fires as it is disarmed finds it is no longer the one), and how many times
// the document has been re-synced since the server last published for it.
type waiting struct {
	stop  func() bool
	id    uint64
	tries int
}

// publishWatcher is the watch behind PublishWatch. It hears of every document the
// adapter opens and closes, and of every publish, through the adapter's own
// subscription, and re-syncs a document that no publish has followed.
type publishWatcher struct {
	tracker *OpenTracker
	cfg     PublishWatch
	timer   timerFunc

	mu      sync.Mutex
	next    uint64
	pending map[string]waiting // documents open with no publish yet
	carry   map[string]int     // the count the open a re-sync is sending starts from
}

// newPublishWatcher starts watching the documents t's adapter opens.
func newPublishWatcher(t *OpenTracker, cfg PublishWatch, timer timerFunc) *publishWatcher {
	w := &publishWatcher{
		tracker: t,
		cfg:     cfg,
		timer:   timer,
		pending: make(map[string]waiting),
		carry:   make(map[string]int),
	}
	t.base.Subscribe(w.handle)
	return w
}

// handle is the adapter's subscriber. The announcements reach it on the goroutine
// that sends the notification, under the tracker's lock, so it only arms and disarms
// timers and never calls back into the adapter.
func (w *publishWatcher) handle(method string, params json.RawMessage) {
	switch method {
	case protocol.MethodPlumbDocumentOpened, protocol.MethodPlumbDocumentClosed, protocol.MethodPublishDiagnostics:
	default:
		return
	}
	var p protocol.DocumentEventParams // the uri of a publish is named the same way
	if json.Unmarshal(params, &p) != nil || p.URI == "" {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if method == protocol.MethodPlumbDocumentOpened {
		// The open a re-sync sends carries on the count its close ended.
		w.armLocked(p.URI, w.carry[p.URI])
		delete(w.carry, p.URI)
		return
	}
	// A close ends the watch for the document, and a publish for it is the server
	// speaking: nothing is wrong, and the count starts again at the next open.
	w.disarmLocked(p.URI)
}

// armLocked starts the timer that re-syncs uri, replacing any already running, for a
// document that has been re-synced tries times, and returns which arming it is. The
// caller must hold w.mu.
func (w *publishWatcher) armLocked(uri string, tries int) uint64 {
	w.disarmLocked(uri)
	w.next++
	id := w.next
	w.pending[uri] = waiting{id: id, tries: tries, stop: w.timer(w.cfg.After, func() { w.fire(uri, id) })}
	return id
}

// disarmLocked cancels the timer for uri, if there is one, and forgets the document.
// The caller must hold w.mu.
func (w *publishWatcher) disarmLocked(uri string) {
	if p, ok := w.pending[uri]; ok {
		p.stop()
		delete(w.pending, uri)
	}
}

// fire is the timer, started by the arming id. A document that has been published for,
// or closed, since is left alone.
//
// The watch is armed again before the document is touched, so that a publish or a close
// that arrives meanwhile (it ends the watch, as any does) is not undone afterwards: what
// is left armed when the re-sync returns is only what nothing has ended. A re-sync that
// closes and opens the document replaces that arming itself, through the announcements,
// with the count one higher.
func (w *publishWatcher) fire(uri string, id uint64) {
	w.mu.Lock()
	p, ok := w.pending[uri]
	if !ok || p.id != id {
		w.mu.Unlock()
		return
	}
	if p.tries >= w.cfg.Max {
		w.disarmLocked(uri)
		w.mu.Unlock()
		return
	}
	again := w.armLocked(uri, p.tries)
	w.carry[uri] = p.tries + 1
	w.mu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), lsp.CloseTimeout)
	defer cancel()
	outcome := w.tracker.resync(ctx, uri)

	w.mu.Lock()
	defer w.mu.Unlock()
	if outcome != resyncDone {
		delete(w.carry, uri) // no open took the count, and a later one must not
	}
	if cur, ok := w.pending[uri]; ok && cur.id == again && outcome == resyncSkipped {
		w.disarmLocked(uri) // nothing to watch: the document is gone or cannot be read
	}
	// resyncBusy: a request is in flight on the document, nothing was sent or counted,
	// and the watch stays armed to look again once the request may be over.
}

// resyncOutcome is what OpenTracker.resync did.
type resyncOutcome int

const (
	resyncSkipped resyncOutcome = iota // the document is not open, or its file cannot be read
	resyncBusy                         // a request is in flight on the document
	resyncDone                         // the document was closed and opened again
)

// resync closes uri on the server and opens it again from the file on disk, under the
// holds it has: holders and requests are not told, and the accounting of them does not
// change. It makes a server that has stopped publishing for a document analyse it
// afresh (see PublishWatch). Both notifications are announced like any other, so the
// diagnostics cache hears of the close and of the open.
//
// A document a request is in flight on is left alone, because a server cancels what it
// is working on for a document that closes. The text sent is the file's, as for every
// document the tracker opens itself: plumb opens a file's saved content.
func (t *OpenTracker) resync(ctx context.Context, uri string) resyncOutcome {
	t.mu.Lock()
	defer t.mu.Unlock()
	if !t.open[uri] {
		return resyncSkipped
	}
	if t.requests[uri] > 0 {
		return resyncBusy
	}
	path := paths.URIToPath(uri)
	stamp, _ := stampOf(path)
	content, err := os.ReadFile(path)
	if err != nil {
		return resyncSkipped
	}
	_, own := t.own[uri]
	_ = t.closeLocked(ctx, uri)
	if err := t.openLocked(ctx, protocol.DidOpenTextDocumentParams{
		TextDocument: protocol.TextDocumentItem{URI: uri, LanguageID: t.languageIDOf(uri), Version: 1, Text: string(content)},
	}); err != nil {
		return resyncSkipped
	}
	if own {
		t.adoptLocked(uri, stamp)
	}
	return resyncDone
}
