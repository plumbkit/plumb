package cache

import (
	"time"

	"github.com/plumbkit/plumb/internal/lsp/protocol"
)

// closeReplyWindow is how long a close can go unanswered and a reopened document's
// publish still be taken for its answer, on a server that publishes no document
// versions. The servers that answer a close at all (pyright, zls, html,
// typescript-language-server, rust-analyzer) do so within milliseconds; the window
// is generous against a busy one, and short against one that never answers
// (sourcekit-lsp), whose analysis of a clean file would otherwise be mistaken for
// the answer to a close that never gets one.
const closeReplyWindow = 2 * time.Second

// maxPendingCloses bounds how many unanswered closes are remembered for one
// document, so a server that never answers them cannot build up a debt that
// swallows its later analyses.
const maxPendingCloses = 4

// closeGuard is what the Invalidator knows of the closes plumb has sent for one
// document that the server has not yet been heard to answer.
type closeGuard struct {
	pending int       // closes sent, answers not yet seen
	at      time.Time // when the latest was sent
	open    bool      // plumb has reopened the document since that close
}

// DocumentOpened tells the Invalidator that plumb is about to send didOpen for
// uri. It must be called BEFORE the notification goes out: the publish the open
// provokes can arrive before the caller's next line runs, and it is an analysis
// of the document that WaitDiagnostics is waiting for.
//
// It leaves what the server has already said about the document alone: a server
// that analyses closed files (gopls) has a report for it that stays good. It does
// not end the guard a close armed (see DocumentClosed): the server's answer to
// that close can still be on its way, and a reopened document makes it no more an
// analysis than before. It only notes that the document is open again, so that the
// answer does not take down a snapshot of the reopened document.
//
// The exception is a close nobody is going to answer: on a server that publishes
// no versions, one older than closeReplyWindow is forgotten, so the reopened
// document's own first publish counts.
func (inv *Invalidator) DocumentOpened(uri string) {
	inv.diagsMu.Lock()
	defer inv.diagsMu.Unlock()
	g, ok := inv.closes[uri]
	if !ok {
		return
	}
	if inv.staleLocked(g) {
		delete(inv.closes, uri)
		return
	}
	g.open = true
	inv.closes[uri] = g
}

// DocumentClosed tells the Invalidator that plumb is about to send didClose for
// uri. Like DocumentOpened it must be called BEFORE the notification goes out.
//
// A server that analyses only the documents that are open (pyright by default)
// answers the close by clearing the document: an empty publishDiagnostics,
// because nothing about it is open any more. That is not an analysis of the file,
// yet Handle used to record it as one, and the diagnostics tool then answered
// "tracked and clean" for a file with an error in it. So a close leaves the
// document not tracked, which is the state that makes the diagnostics tool verify
// it again (open, wait, close), and the first EMPTY publish for it afterwards is
// taken as the server's answer to the close: it is not recorded. A publish with
// diagnostics in it is recorded as usual, which is what a server that analyses
// closed files (gopls) sends.
//
// The answer can arrive after plumb has opened the document again: two tool calls
// on one file, back to back, do exactly that. What tells the answer from the
// reopened document's own analysis depends on the server:
//
//   - One that versions its publishes (pyright, gopls, rust-analyzer) sets the
//     document version on the analysis of an open document and leaves it off the
//     answer to a close. A publish with a version is therefore an analysis, always;
//     one without is the close's answer, however long ago the close was.
//   - One that does not (zls, html, typescript-language-server) answers a close at
//     once, ahead of the reopened document's analysis, so the first empty publish is
//     the answer and the empty one that follows is recorded. A server that neither
//     versions nor answers (sourcekit-lsp) has an analysis of a clean file taken
//     for the answer if it comes within closeReplyWindow of the close: the
//     diagnostics call waiting for it times out, and the next one, once the window
//     has passed, verifies the file.
//
// Only the push snapshot is affected. A pull report answers a request plumb made
// and is not withdrawn by a close.
func (inv *Invalidator) DocumentClosed(uri string) {
	inv.diagsMu.Lock()
	defer inv.diagsMu.Unlock()
	delete(inv.diags, uri)
	delete(inv.diagTimes, uri)
	g := inv.closes[uri]
	inv.closes[uri] = closeGuard{pending: min(g.pending+1, maxPendingCloses), at: inv.now()}
}

// answersCloseLocked reports whether p is the server's answer to a didClose plumb
// sent, and when it is, consumes it. While the document is closed the answer also
// drops the snapshot, so the document is not tracked: an answer that may sit
// behind a real publish (one the close crossed on the wire) must not leave that
// publish standing as the document's current state. Once the document has been
// reopened the snapshot is the reopened document's and stays. A publish with
// diagnostics is never the answer and leaves the guard armed for the empty one
// still to come, and neither is one carrying a document version. The caller must
// hold diagsMu.
func (inv *Invalidator) answersCloseLocked(p protocol.PublishDiagnosticsParams) bool {
	g, ok := inv.closes[p.URI]
	if !ok || len(p.Diagnostics) > 0 || p.Version != nil {
		return false
	}
	if g.open && inv.staleLocked(g) {
		delete(inv.closes, p.URI)
		return false
	}
	if g.pending--; g.pending > 0 {
		inv.closes[p.URI] = g
	} else {
		delete(inv.closes, p.URI)
	}
	if !g.open {
		delete(inv.diags, p.URI)
		delete(inv.diagTimes, p.URI)
	}
	return true
}

// staleLocked reports whether g is a close whose answer, on a server that
// publishes no document versions, can no longer be told from the analysis of a
// document opened since: it is older than closeReplyWindow. On a server that does
// publish versions the two are told apart by the version, so no close goes stale.
// The caller must hold diagsMu.
func (inv *Invalidator) staleLocked(g closeGuard) bool {
	return !inv.versioned && inv.now().Sub(g.at) > closeReplyWindow
}
