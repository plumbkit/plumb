package base

import (
	"container/list"
	"context"
	"os"
	"time"

	"github.com/plumbkit/plumb/internal/paths"
)

// maxUnheldDocuments bounds how many documents the tracker keeps open for its own
// queries (Ensure and Hold) that nobody holds. A lazily opening adapter used to leave
// every document it opened open until the file changed on disk, so a session that
// asked about many files held them all: 600 documentSymbol calls left 600 documents
// open. The bound is on the open documents; how much server memory it saves depends
// on the server (measured, typescript-language-server grew about a third less over
// 600 files outside the project, and pyright no less). Past this many, each new
// document closes the least recently used one nothing holds.
const maxUnheldDocuments = 64

// fileStamp is what the tracker remembers of a file when it opened it, to see whether
// the file has changed since without being told. The watcher tells the tracker of a
// change (Refresh), except for the files it deliberately skips (vendor, node_modules,
// dist and the other build output, dot directories, anything outside the workspace),
// and for any event it lost: a document the tracker opened there would otherwise be
// served stale for as long as it stayed open.
type fileStamp struct {
	modTime time.Time
	size    int64
}

// same reports whether two stamps describe the same file content, as far as a stat can
// say: the same modification time and the same size.
func (s fileStamp) same(o fileStamp) bool {
	return s.modTime.Equal(o.modTime) && s.size == o.size
}

// stampOf stats the file at path.
func stampOf(path string) (fileStamp, error) {
	info, err := os.Stat(path)
	if err != nil {
		return fileStamp{}, err
	}
	return fileStamp{modTime: info.ModTime(), size: info.Size()}, nil
}

// ownedDoc is a document the tracker opened itself for a query, as opposed to one a
// caller opened and holds (Open): the stamp of the file it opened and its place in the
// recently-used order.
type ownedDoc struct {
	stamp fileStamp
	elem  *list.Element // in OpenTracker.recent; the element's value is the URI
}

// adoptLocked records uri as a document the tracker opened itself, as the most
// recently used. The caller holds t.mu.
func (t *OpenTracker) adoptLocked(uri string, stamp fileStamp) {
	t.forgetOwnLocked(uri)
	t.own[uri] = &ownedDoc{stamp: stamp, elem: t.recent.PushFront(uri)}
}

// forgetOwnLocked drops uri from the tracker's own documents, if it is one. The caller
// holds t.mu.
func (t *OpenTracker) forgetOwnLocked(uri string) {
	if o, ok := t.own[uri]; ok {
		t.recent.Remove(o.elem)
		delete(t.own, uri)
	}
}

// touchLocked marks uri as the most recently used of the tracker's own documents. The
// caller holds t.mu.
func (t *OpenTracker) touchLocked(uri string) {
	if o, ok := t.own[uri]; ok {
		t.recent.MoveToFront(o.elem)
	}
}

// unheldLocked reports whether nothing holds uri or has a request in flight on it, so
// that closing it takes the document from no one. The caller holds t.mu.
func (t *OpenTracker) unheldLocked(uri string) bool {
	return t.holds[uri] == 0 && t.requests[uri] == 0
}

// changedOnDiskLocked reports whether uri is a document the tracker opened itself,
// nothing holds, and whose file is no longer the one it opened: the next query must
// reopen it, as it would after a Refresh, rather than answer from a copy the server
// has not been told is out of date. A file that can no longer be read counts as
// changed, so the reopen reports it. The caller holds t.mu.
func (t *OpenTracker) changedOnDiskLocked(uri string) bool {
	o, ok := t.own[uri]
	if !ok || !t.unheldLocked(uri) {
		return false
	}
	stamp, err := stampOf(paths.URIToPath(uri))
	return err != nil || !stamp.same(o.stamp)
}

// trimLocked closes the least recently used of the tracker's own documents that
// nothing holds until no more than maxUnheldDocuments of them are left. Each close is
// announced like any other (see wire). ctx is detached from its caller's cancellation:
// a close the transport refuses leaves the server holding a document the tracker has
// forgotten. The caller holds t.mu.
func (t *OpenTracker) trimLocked(ctx context.Context) {
	ctx = context.WithoutCancel(ctx)
	unheld := 0
	for uri := range t.own {
		if t.unheldLocked(uri) {
			unheld++
		}
	}
	for e := t.recent.Back(); e != nil && unheld > maxUnheldDocuments; {
		prev := e.Prev() // closing e removes it from the list
		if uri := e.Value.(string); t.unheldLocked(uri) {
			_ = t.closeLocked(ctx, uri)
			unheld--
		}
		e = prev
	}
}
