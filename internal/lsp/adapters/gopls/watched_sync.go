package gopls

import (
	"context"
	"os"
	"slices"
	"strings"
	"sync"

	"github.com/plumbkit/plumb/internal/lsp/adapters/base"
	"github.com/plumbkit/plumb/internal/lsp/protocol"
	"github.com/plumbkit/plumb/internal/paths"
)

// ── Watched-file ordering ────────────────────────────────────────────────────
//
// plumb tells gopls about an external write with workspace/didChangeWatchedFiles
// and then pulls textDocument/diagnostic, relying on the server handling the two
// in order. gopls up to v0.24 did: the notification was applied before the next
// message was read. From v0.25 it debounces the notification (the watchedFileDelay
// setting, 50ms by default) and applies it from a timer, so a pull that follows
// straight away is answered from the snapshot that does not contain the write.
// Two things go wrong there, and retrying the pull fixes neither:
//
//   - A file the write edited is served with its previous content. The pull
//     succeeds, so the post-write report is a confident answer about the wrong
//     text: an introduced error is simply missing.
//   - A file the write created is not part of the snapshot, the pull fails with
//     "no package metadata for file", and gopls remembers the file as unloadable.
//     The debounced change then arrives for a file whose content the failed pull
//     already read, so it looks like no change and the mark is never cleared:
//     pulling again for seconds still fails (measured against gopls v0.25.0).
//
// gopls drains the debounce queue, in order, before it applies any editor
// operation (didOpen, didChange, didSave, didClose). Opening a document therefore
// flushes every pending change synchronously, ahead of whatever message follows,
// whatever watchedFileDelay is. The adapter does exactly that, so the sequence on the
// wire is didChangeWatchedFiles, didOpen, barrier, didClose, diagnostic.
//
// It does so for each document it pulls, once after every batch of notifications and
// before the first pull, though one document would drain the queue for all. gopls
// publishes for a document that has not changed only if its findings have, so from its
// silence nobody can tell whether what it last published still holds. For a document it
// was made to look at it always publishes, and the pull's reader needs that: a name
// declared in a file and again in its _test.go is an error only the publish reports.
//
// The document is closed again before the pull rather than held open across it,
// for two reasons. An open document is served from gopls's in-memory overlay,
// which a later on-disk change does not update, so leaving it open would turn the
// next write's pull into the stale answer this exists to prevent. And a closed
// file is answered exactly as it always was, so a file no package contains
// (excluded by build constraints, say) still gets the same "no package metadata"
// refusal, immediately, rather than being analysed as an open orphan.
//
// A document some caller holds open while the flush comes (find_references does, for as
// long as its call runs) is closed and opened again with what is on disk, and stays
// open: otherwise pulls would be answered from the text it was first opened with, that of
// its own file and those of the files that depend on it.
//
// The same change to gopls's state ends whatever diagnosis it had under way: it
// publishes nothing more about the files as they were before. And it publishes for every
// file it is told has changed, in one batch with the files that depend on it. The
// post-write report rests on both (settlePushes in internal/tools).

// goLanguageID is the languageId sent with the flushing didOpen.
const goLanguageID = "go"

// onDiskVersion is the version the flush opens a document with: the one gopls gives a
// file that is not open. It keeps its findings by version, and while a document it has
// checked as version 1 is closed again it publishes an empty list for it before the real
// one.
const onDiskVersion = 0

// watchedSync records which documents gopls has been made to look at since it was last
// told of a change on disk.
//
// Concurrency: safe for concurrent use. mu is held only to look at the fields and to
// announce, so the notification path never waits on a flush in progress; flushing, a
// one-slot semaphore, serialises the flushes themselves, so a pull that arrives while
// another flushes waits for it: gopls would answer it from the text of a document the
// flush has open, and may leave it nothing to do. A pull whose time runs out stops
// waiting.
type watchedSync struct {
	flushing chan struct{}

	mu      sync.Mutex
	changes uint64 // notifications handed to the transport
	current map[string]struct{}
}

// changed counts a notification that was sent. Counting and announcing it are one step,
// for the flush that tells the subscribers which of the announced changes it covers.
func (w *watchedSync) changed(announce func()) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.changes++
	clear(w.current)
	announce()
}

// restart makes every document due for another look.
func (w *watchedSync) restart() {
	w.mu.Lock()
	defer w.mu.Unlock()
	clear(w.current)
}

// behind reports whether gopls has yet to be made to look at uri, and the count to hand
// to caughtUp once it has.
func (w *watchedSync) behind(uri string) (bool, uint64) {
	w.mu.Lock()
	defer w.mu.Unlock()
	_, ok := w.current[uri]
	return !ok, w.changes
}

// caughtUp records that gopls has looked at docs, unless a change has come since.
func (w *watchedSync) caughtUp(docs []protocol.TextDocumentItem, changes uint64) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if changes != w.changes {
		return
	}
	for _, doc := range docs {
		w.current[doc.URI] = struct{}{}
	}
}

// DidChangeWatchedFiles forwards the notification, then records that gopls may
// hold changes it has not applied yet (see the section comment above).
//
// The record is made AFTER the send, and only for a notification that was sent: one the
// transport refused tells gopls nothing, and a flush that read the count first cannot
// claim to cover a notification written behind it — the worst case is one redundant
// flush, never a missed one. A notification whose context ended is counted, because the
// transport finishes a write its caller gave up on. Events the base adapter filters out
// against the server's registered globs are counted too: the flush that follows
// costs one didOpen and didClose, and the alternative is to second-guess the
// filter here.
func (a *Adapter) DidChangeWatchedFiles(ctx context.Context, params protocol.DidChangeWatchedFilesParams) error {
	err := a.Adapter.DidChangeWatchedFiles(ctx, params)
	if (err == nil || ctx.Err() != nil) && len(params.Changes) > 0 {
		a.watched.changed(func() { base.AnnounceFilesChanged(a.Adapter, params.Changes) })
	}
	return err
}

// flushWatchedFiles makes gopls apply any outstanding didChangeWatchedFiles
// before a pull for uri, and look at uri afresh, by opening and closing it (see the
// section comment above for why that works and why it closes again). Documents callers
// hold open with a text that is out of date are refreshed with it.
//
// It does nothing — and the pull proceeds exactly as before — when all of them are up to
// date, when uri is not a Go file (gopls refuses to pull other kinds, and there is no
// language ID to open one with), when none can be read, or when ctx has ended.
// Whenever gopls has not confirmed the flush, the next pull repeats it.
//
// The two are sent as a touch, not as an open and a close (see base.Touch): gopls goes
// on analysing the file once it is closed, so what it publishes next is its verdict on
// the file, and what it published before is still the latest known.
func (a *Adapter) flushWatchedFiles(ctx context.Context, uri string) {
	if _, ok := goSource(uri); !ok {
		return
	}
	w := &a.watched
	// Taken before looking at the open documents, whose tracker is locked for as long as
	// another pull's flush lasts: here the wait ends with ctx.
	select {
	case w.flushing <- struct{}{}:
		defer func() { <-w.flushing }()
	case <-ctx.Done():
		return
	}
	stale := base.OutdatedDocuments(a.Adapter)
	if len(stale) > 0 {
		w.restart() // files that depend on them were checked against the old text
	}
	behind, changes := w.behind(uri)
	if behind && !slices.Contains(stale, uri) {
		stale = append(stale, uri)
	}
	docs := onDisk(stale)
	if len(docs) == 0 {
		return // all up to date, an earlier pull may have seen to it, or none can be read
	}
	touched, err := base.Touch(ctx, a.Adapter, docs, func() {
		w.mu.Lock()
		defer w.mu.Unlock()
		for _, doc := range docs {
			base.AnnounceTouched(a.Adapter, doc.URI, uint32(w.changes-changes)) //nolint:gosec // G115: changes sent during one round trip
		}
	})
	if err != nil || !touched {
		return
	}
	w.caughtUp(docs, changes)
}

// onDisk returns the Go files among uris that can be read, as documents to open.
func onDisk(uris []string) []protocol.TextDocumentItem {
	docs := make([]protocol.TextDocumentItem, 0, len(uris))
	for _, uri := range uris {
		path, ok := goSource(uri)
		if !ok {
			continue
		}
		if content, err := os.ReadFile(path); err == nil {
			docs = append(docs, protocol.TextDocumentItem{URI: uri, LanguageID: goLanguageID, Version: onDiskVersion, Text: string(content)})
		}
	}
	return docs
}

// goSource returns the path of uri, and whether it names a Go file.
func goSource(uri string) (string, bool) {
	path := paths.URIToPath(uri)
	return path, strings.HasSuffix(path, ".go")
}
