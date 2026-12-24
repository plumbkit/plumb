package cache

import (
	"encoding/json"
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
//
// It is also how long an empty publish that might be such an answer is held back
// from being believed (see ambiguousSince).
const closeReplyWindow = 2 * time.Second

// settleQuiet is how long a server must have been silent about a document before an
// empty report for it is believed clean. gopls publishes a document's diagnostics
// in stages, and the first is an empty list carrying the document's version: the
// syntax pass, with the type errors still to come. Nothing in that publish says more
// is coming, so a clean verdict is given only after the server has stayed quiet.
// The stages follow one another within milliseconds, so this is generous.
const settleQuiet = 200 * time.Millisecond

// closeGuardTTL is how long a close is remembered. A server that never answers a
// close would otherwise leave an entry behind for every document ever closed.
const closeGuardTTL = 10 * time.Minute

// closeGuard is what the Invalidator knows of the closes the adapter has sent for one
// document that the server has not yet been heard to answer.
type closeGuard struct {
	// pending is the closes sent whose answers have not been seen. It is exact, never
	// capped: an answer beyond a cap finds no guard and is recorded as an analysis,
	// so a server that fell behind a burst of opens and closes had its last answers
	// read as "analysed and clean". A server that never answers builds the count up
	// until closeGuardTTL after its last close. What that can swallow is an empty,
	// unversioned report: on a closed document it stays untracked, so the
	// diagnostics tool verifies the file rather than trusting it, and on a reopened
	// one the guard goes stale (staleLocked).
	pending int
	at      time.Time // when the latest was sent
	open    bool      // the document has been opened again since that close
}

// handleDocumentEvent applies one of the adapter's own notifications about the
// documents it has told the server of. It reports whether method was
// one.
func (inv *Invalidator) handleDocumentEvent(method string, params json.RawMessage) bool {
	switch method {
	case protocol.MethodPlumbFilesChanged:
		var p protocol.FilesChangedParams
		if json.Unmarshal(params, &p) == nil {
			inv.filesChanged(p.URIs)
		}
		return true
	case protocol.MethodPlumbDocumentTouched:
		var p protocol.DocumentTouchedParams
		if json.Unmarshal(params, &p) == nil && p.URI != "" {
			inv.documentTouched(p.URI, p.NotTakenIn)
		}
		return true
	case protocol.MethodPlumbDocumentOpened, protocol.MethodPlumbDocumentClosed:
	default:
		return false
	}
	var p protocol.DocumentEventParams
	if err := json.Unmarshal(params, &p); err != nil || p.URI == "" {
		return true
	}
	if method == protocol.MethodPlumbDocumentOpened {
		inv.DocumentOpened(p.URI)
	} else {
		inv.DocumentClosed(p.URI)
	}
	return true
}

// DocumentOpened tells the Invalidator that the adapter is about to send didOpen
// for uri; it reaches Handle as protocol.MethodPlumbDocumentOpened, before the
// notification goes out, so the publish the open provokes cannot get here first.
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
	inv.sweepClosesLocked()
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

// DocumentClosed tells the Invalidator that the adapter is about to send didClose
// for uri; like DocumentOpened it reaches Handle before the notification goes out.
// It is told only of a didClose that is sent: callers share one open of a document,
// and a caller that lets go while another still holds it sends nothing.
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
// The answer can arrive after the document has been opened again: two tool calls
// on one file, back to back, do exactly that. What tells the answer from the
// reopened document's own analysis depends on the server:
//
//   - One that versions its publishes (pyright, gopls, rust-analyzer) sets the
//     document version on the analysis of an open document and leaves it off the
//     answer to a close. A publish with a version is therefore an analysis, always;
//     one without is the close's answer, however long ago the close was.
//   - One that does not (zls, html, typescript-language-server, sourcekit-lsp) gives
//     nothing to tell them by: an empty publish for the reopened document is the
//     answer or the analysis. It is recorded, so that a document that is clean is
//     not left waiting for a second publish that may never come (sourcekit-lsp
//     does not answer a close at all), but it is not believed clean until the server
//     has said nothing more for closeReplyWindow, which is long enough for an
//     answer to be followed by the analysis it was ahead of. A close that went
//     unanswered for that long is forgotten at the reopen.
//
// Only the push snapshot is affected. A pull report answers a request plumb made
// and is not withdrawn by a close.
func (inv *Invalidator) DocumentClosed(uri string) {
	inv.diagsMu.Lock()
	defer inv.diagsMu.Unlock()
	inv.sweepClosesLocked()
	delete(inv.diags, uri)
	delete(inv.diagTimes, uri)
	delete(inv.pushedAt, uri)
	delete(inv.ambiguousSince, uri)
	g := inv.closes[uri]
	inv.closes[uri] = closeGuard{pending: g.pending + 1, at: inv.now()}
}

// ResetDocuments forgets what is known of the documents the server has open and the
// closes it owes an answer to. The pool calls it when a language server (re)starts:
// the new process has been sent nothing, and owes nothing.
func (inv *Invalidator) ResetDocuments() {
	inv.diagsMu.Lock()
	defer inv.diagsMu.Unlock()
	clear(inv.closes)
	clear(inv.ambiguousSince)
	clear(inv.lastPush)
}

// answersCloseLocked reports whether p is the server's answer to a didClose the
// adapter sent, and when it is, consumes it. While the document is closed the
// answer also drops the snapshot, so the document is not tracked: an answer that
// may sit behind a real publish (one the close crossed on the wire) must not leave
// that publish standing as the document's current state. Once the document has been
// reopened the snapshot is the reopened document's and stays. A publish with
// diagnostics is never the answer and leaves the guard armed for the empty one
// still to come, and neither is one carrying a document version. The caller must
// hold diagsMu.
//
// A reopened document on a server that publishes no versions is the case with no
// way to tell: the empty publish is recorded all the same, and marked so that it is
// not believed until the server has been quiet for closeReplyWindow
// (ambiguousSince). The exception is a document that already has findings: an empty
// publish behind those is the answer, late, and recording it would erase them.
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
	switch {
	case !g.open:
		delete(inv.diags, p.URI)
		delete(inv.findings, p.URI) // it may as well say that the file is clean now
		delete(inv.diagTimes, p.URI)
		return true
	case inv.versioned || len(inv.diags[p.URI]) > 0:
		return true
	default:
		inv.ambiguousSince[p.URI] = inv.now()
		return false
	}
}

// staleLocked reports whether g is a close whose answer, on a server that
// publishes no document versions, can no longer be told from the analysis of a
// document opened since: it is older than closeReplyWindow. On a server that does
// publish versions the two are told apart by the version, so no close goes stale.
// The caller must hold diagsMu.
func (inv *Invalidator) staleLocked(g closeGuard) bool {
	return !inv.versioned && inv.now().Sub(g.at) > closeReplyWindow
}

// sweepClosesLocked forgets the closes, the ambiguous empty reports and the publish
// times older than closeGuardTTL. A server that never answers a close leaves its
// guard armed for good, so without this the map would hold an entry for every
// document that was ever closed; and a server that publishes for every file it
// analyses (gopls) would leave a publish time for each, for the life of the process.
// A document whose last publish is older than the TTL has been quiet for far longer
// than any settling period, so forgetting it changes no verdict (see
// quietWaitLocked). A publish still due after the TTL is for a file the server does not
// analyse. It runs at most once in a tenth of the TTL, on the next open, close or file
// change. A publish does not run it: a close's answer that arrives long after the close
// must still find the guard it answers (see answersCloseLocked). The caller must hold
// diagsMu.
func (inv *Invalidator) sweepClosesLocked() {
	now := inv.now()
	if now.Sub(inv.lastSweep) < closeGuardTTL/10 {
		return
	}
	inv.lastSweep = now
	for uri, g := range inv.closes {
		if now.Sub(g.at) > closeGuardTTL {
			delete(inv.closes, uri)
		}
	}
	for uri, at := range inv.ambiguousSince {
		if now.Sub(at) > closeGuardTTL {
			delete(inv.ambiguousSince, uri)
		}
	}
	for uri, at := range inv.lastPush {
		if now.Sub(at) > closeGuardTTL {
			delete(inv.lastPush, uri)
		}
	}
	for uri, at := range inv.publishesDue {
		if now.Sub(at) > closeGuardTTL {
			delete(inv.publishesDue, uri)
		}
	}
}

// quietWaitLocked is how much longer WaitDiagnostics must wait before it may give
// out diags, the document's recorded diagnostics, as the answer. A report with
// diagnostics in it is given out at once: a server that has found a problem has
// found one. An empty report is a claim that the file is clean, and is believed
// once the server has been quiet about the document for settleQuiet, or for
// closeReplyWindow when it might be a close's answer rather than an analysis
// (ambiguousSince). The caller must hold diagsMu.
func (inv *Invalidator) quietWaitLocked(uri string, diags []protocol.Diagnostic) time.Duration {
	if len(diags) > 0 || inv.settle <= 0 {
		return 0
	}
	last, ok := inv.lastPush[uri]
	if !ok {
		return 0 // not a push report: a pull answers a request and is not staged
	}
	now := inv.now()
	wait := inv.settle - now.Sub(last)
	if at, ambiguous := inv.ambiguousSince[uri]; ambiguous {
		wait = max(wait, inv.ambiguity-now.Sub(at))
	}
	return max(wait, 0)
}

// WithSettling sets how long the server must stay quiet before an empty report is
// believed (quiet), and before one that may be a close's answer is (ambiguity); the
// defaults are settleQuiet and closeReplyWindow. A test shortens them, or sets
// quiet to zero to have an empty report believed at once. It returns inv.
func (inv *Invalidator) WithSettling(quiet, ambiguity time.Duration) *Invalidator {
	inv.diagsMu.Lock()
	defer inv.diagsMu.Unlock()
	inv.settle, inv.ambiguity = quiet, ambiguity
	return inv
}
