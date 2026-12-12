package gopls

import (
	"context"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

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
// whatever watchedFileDelay is. The adapter does exactly that, once per batch of
// notifications and only while one is outstanding, so the sequence on the wire
// is didChangeWatchedFiles, didOpen, didClose, diagnostic.
//
// The document is closed again before the pull rather than held open across it,
// for two reasons. An open document is served from gopls's in-memory overlay,
// which a later on-disk change does not update, so leaving it open would turn the
// next write's pull into the stale answer this exists to prevent. And a closed
// file is answered exactly as it always was, so a file no package contains
// (excluded by build constraints, say) still gets the same "no package metadata"
// refusal, immediately, rather than being analysed as an open orphan.
//
// The flush covers only the file it opens, and only while a notification is
// outstanding, so it cannot repair a document some other flow left open: that
// document keeps its overlay through every later pull of it. Whatever opens a
// document therefore closes it again (find_references does, when its call ends).

// goLanguageID is the languageId sent with the flushing didOpen.
const goLanguageID = "go"

// watchedCloseTimeout bounds the didClose that ends a flush. It is sent on a
// context detached from the pull's, so a pull whose deadline has just passed
// still closes the document it opened.
const watchedCloseTimeout = 5 * time.Second

// watchedSync records whether a didChangeWatchedFiles has gone to gopls that no
// editor operation has flushed since. The zero value is ready to use.
//
// Concurrency: safe for concurrent use. changes and settled are atomics, so the
// notification path never waits on a flush in progress; barrier serialises the
// flushes themselves, so a pull that arrives while another is flushing waits for
// it and then finds nothing left to do.
type watchedSync struct {
	changes atomic.Uint64 // notifications handed to the transport
	settled atomic.Uint64 // value of changes covered by the last flush
	barrier sync.Mutex
}

// outstanding reports whether a notification has been sent since the last flush.
func (w *watchedSync) outstanding() bool { return w.changes.Load() != w.settled.Load() }

// DidChangeWatchedFiles forwards the notification, then records that gopls may
// hold changes it has not applied yet (see the section comment above).
//
// The record is made AFTER the send, and only for a notification that was sent: a
// failed one tells gopls nothing, and a flush that read the count first cannot
// claim to cover a notification written behind it — the worst case is one
// redundant flush, never a missed one. Events the base adapter filters out
// against the server's registered globs are counted too: the flush that follows
// costs one didOpen and didClose, and the alternative is to second-guess the
// filter here.
func (a *Adapter) DidChangeWatchedFiles(ctx context.Context, params protocol.DidChangeWatchedFilesParams) error {
	err := a.Adapter.DidChangeWatchedFiles(ctx, params)
	if err == nil && len(params.Changes) > 0 {
		a.watched.changes.Add(1)
	}
	return err
}

// flushWatchedFiles makes gopls apply any outstanding didChangeWatchedFiles
// before a pull for uri, by opening and closing uri (see the section comment
// above for why that works and why it closes again).
//
// It does nothing — and the pull proceeds exactly as before — when nothing is
// outstanding, when uri is not a Go file (gopls refuses to pull other kinds, and
// there is no language ID to open one with), or when the file cannot be read or
// the didOpen cannot be sent. In the last two cases the notification stays
// outstanding, so the next pull tries again.
func (a *Adapter) flushWatchedFiles(ctx context.Context, uri string) {
	w := &a.watched
	if !w.outstanding() {
		return
	}
	path := paths.URIToPath(uri)
	if !strings.HasSuffix(path, ".go") {
		return
	}

	w.barrier.Lock()
	defer w.barrier.Unlock()
	covered := w.changes.Load()
	if covered == w.settled.Load() {
		return // an earlier pull flushed it while this one waited
	}
	content, err := os.ReadFile(path)
	if err != nil {
		return
	}
	if err := a.DidOpen(ctx, protocol.DidOpenTextDocumentParams{
		TextDocument: protocol.TextDocumentItem{URI: uri, LanguageID: goLanguageID, Version: 1, Text: string(content)},
	}); err != nil {
		return
	}
	// Best-effort: a transport that cannot take a didClose cannot take the pull
	// that follows either.
	closeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), watchedCloseTimeout)
	defer cancel()
	_ = a.DidClose(closeCtx, protocol.DidCloseTextDocumentParams{
		TextDocument: protocol.TextDocumentIdentifier{URI: uri},
	})
	// Marked settled only once the document is closed again. A pull checks
	// outstanding without the barrier, so marking it any earlier would let a
	// concurrent pull see nothing outstanding and reach gopls between the didOpen
	// and the didClose, where it is answered from the open overlay.
	w.settled.Store(covered)
}
