package cache

import "github.com/plumbkit/plumb/internal/lsp/protocol"

// Complete pull reports (protocol.DocumentDiagnosticReport.Complete) come from a server
// that also pushes: gopls. Two answers about one document are then at hand, and which
// of them counts depends on what they are about:
//
//   - A push names no version for a document that is not open. All that is certain is
//     that it is about the files as the changes left them that the server had taken in
//     by then (takenIn), or as later ones did. If a complete report was asked for after
//     a later change, it stands alone; otherwise the two are merged, because each can
//     hold something the other does not.
//   - A report outlives a file change only until the server publishes for the document.
//     That is certain to happen for a document that itself changed, or was touched, so
//     until then the report is the latest known about it, and is kept. For any other
//     document the server publishes only if its findings differ from what it last
//     published, so a report kept for one could stay for ever: it is dropped, and the
//     push snapshot speaks again.

// filesChanged records that the server has been told that uris changed on disk.
func (inv *Invalidator) filesChanged(uris []string) {
	inv.diagsMu.Lock()
	defer inv.diagsMu.Unlock()
	inv.sweepClosesLocked()
	inv.changeSeq++
	for _, uri := range uris {
		inv.publishesDue[uri] = inv.now()
	}
	for uri := range inv.completeAt {
		if _, due := inv.publishesDue[uri]; !due {
			inv.dropPullLocked(uri)
		}
	}
}

// documentTouched records that the server has taken in every change announced so far but
// the latest notTakenIn, and that it will publish for uri though the file has not
// changed. What it published before may be about a text a caller had the document open
// with, so it is not evidence any more. It has also handled every didClose sent before, so
// the next empty publish for uri does not answer one.
func (inv *Invalidator) documentTouched(uri string, notTakenIn uint32) {
	inv.diagsMu.Lock()
	defer inv.diagsMu.Unlock()
	if notTakenIn <= inv.changeSeq {
		inv.takenIn = max(inv.takenIn, inv.changeSeq-notTakenIn)
	}
	delete(inv.pushedAt, uri)
	delete(inv.closes, uri)
	inv.publishesDue[uri] = inv.now()
}

// pushedLocked applies a push for uri: a complete report from before the latest file
// change has served its time. The caller must hold diagsMu.
func (inv *Invalidator) pushedLocked(uri string) {
	delete(inv.publishesDue, uri)
	if at, ok := inv.completeAt[uri]; ok && at != inv.changeSeq {
		inv.dropPullLocked(uri)
	}
	inv.pushedAt[uri] = inv.takenIn
}

// keepCompleteLocked reports whether a complete report on uri, asked for when changeSeq
// was askedAt, is worth keeping: it is about the files as they are, or it is the latest
// known about a document the server has yet to publish for. The caller must hold diagsMu.
func (inv *Invalidator) keepCompleteLocked(uri string, askedAt uint32) bool {
	if askedAt == inv.changeSeq {
		return true
	}
	_, due := inv.publishesDue[uri]
	held, ok := inv.completeAt[uri]
	return due && (!ok || held <= askedAt)
}

// pushedSinceLocked reports whether the latest push for uri is about the files as change
// number seq left them, or as a later one did. The caller must hold diagsMu.
func (inv *Invalidator) pushedSinceLocked(uri string, seq uint32) bool {
	at, ok := inv.pushedAt[uri]
	return ok && at >= seq
}

// PushedSince returns what the server has published for uri, and whether it has done so
// since it took in the files as they were when stamp was issued (PullGeneration). What a
// server restarted since then has published counts: it read the files later still.
func (inv *Invalidator) PushedSince(uri string, stamp uint64) ([]protocol.Diagnostic, bool) {
	inv.diagsMu.RLock()
	defer inv.diagsMu.RUnlock()
	if _, seq := splitPullStamp(stamp); !inv.pushedSinceLocked(uri, seq) {
		return nil, false
	}
	return cloneDiags(inv.diags[uri]), true
}

// Published returns what the server last published for each document, where that had
// findings. Diagnostics leaves a publish out while a later complete report stands alone,
// and from when the document is closed (DocumentClosed) until the server answers, but the
// errors in it may still be there: only the next publish says. Whoever asks what was
// wrong before a change must count these in, or an old error looks like the change's own.
func (inv *Invalidator) Published() map[string][]protocol.Diagnostic {
	inv.diagsMu.RLock()
	defer inv.diagsMu.RUnlock()
	out := make(map[string][]protocol.Diagnostic, len(inv.findings))
	for uri, ds := range inv.findings {
		out[uri] = cloneDiags(ds)
	}
	return out
}

// dropPullLocked forgets what was pulled for uri. The caller must hold diagsMu.
func (inv *Invalidator) dropPullLocked(uri string) {
	delete(inv.pullDiags, uri)
	delete(inv.pullResultIDs, uri)
	delete(inv.pullTimes, uri)
	delete(inv.completeAt, uri)
}
