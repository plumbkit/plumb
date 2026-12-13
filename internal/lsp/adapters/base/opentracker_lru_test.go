package base_test

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/plumbkit/plumb/internal/lsp/adapters/base"
	"github.com/plumbkit/plumb/internal/lsp/protocol"
	"github.com/plumbkit/plumb/internal/paths"
)

// writeDocs writes n small files under one directory and returns their URIs in order.
func writeDocs(t *testing.T, n int) []string {
	t.Helper()
	dir := t.TempDir()
	uris := make([]string, n)
	for i := range n {
		path := filepath.Join(dir, fmt.Sprintf("doc%03d.zz", i))
		if err := os.WriteFile(path, []byte(fmt.Sprintf("doc %d\n", i)), 0o600); err != nil {
			t.Fatal(err)
		}
		uris[i] = paths.PathToURI(path)
	}
	return uris
}

// holdAndRelease is one query on uri: the request is held for its length and let go.
func holdAndRelease(t *testing.T, tracker *base.OpenTracker, uri string) {
	t.Helper()
	release, err := tracker.Hold(context.Background(), uri)
	if err != nil {
		t.Fatalf("Hold(%s) = %v", filepath.Base(uri), err)
	}
	release()
}

// announcedCloses subscribes to ad's document announcements and returns the URIs it
// is told were closed, in order.
func announcedCloses(ad *base.Adapter) func() []string {
	var (
		mu     sync.Mutex
		closed []string
	)
	ad.Subscribe(func(method string, params json.RawMessage) {
		if method != protocol.MethodPlumbDocumentClosed {
			return
		}
		var p protocol.DocumentEventParams
		if err := json.Unmarshal(params, &p); err != nil {
			return
		}
		mu.Lock()
		defer mu.Unlock()
		closed = append(closed, p.URI)
	})
	return func() []string {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(closed)
	}
}

// TestOpenTracker_UnheldDocumentsAreBoundedAndTheLeastRecentlyUsedIsClosed is the leak
// found by asking about many files: 600 documentSymbol calls left 600 documents open
// and 0 closed, and the language server's memory climbed with them. Past the bound each
// new document closes the least recently used one, and says so.
func TestOpenTracker_UnheldDocumentsAreBoundedAndTheLeastRecentlyUsedIsClosed(t *testing.T) {
	const extra = 6
	conn := &stubCaller{}
	ad := base.New(conn, "stubls")
	tracker := base.NewOpenTracker(ad, "zig")
	closedByAnnouncement := announcedCloses(ad)
	uris := writeDocs(t, base.MaxUnheldDocuments+extra)

	for i, uri := range uris {
		holdAndRelease(t, tracker, uri)
		if i == 10 {
			holdAndRelease(t, tracker, uris[0]) // used again: no longer the oldest
		}
	}

	if got := len(openedDocs(t, conn)); got != len(uris) {
		t.Fatalf("sent %d didOpen for %d documents, want one each", got, len(uris))
	}
	want := uris[1 : 1+extra] // 0 was used again at 10; the others went in order
	if got := closedURIs(t, conn); !slices.Equal(got, want) {
		t.Fatalf("closed %v, want the %d least recently used documents %v", got, extra, want)
	}
	if got := closedByAnnouncement(); !slices.Equal(got, want) {
		t.Fatalf("announced %d closes %v, want every eviction announced (%v): the diagnostics cache learns of closes there", len(got), got, want)
	}
}

// TestOpenTracker_ADocumentSomeoneHoldsOrIsMidRequestOnIsNeverEvicted pins what the
// bound may not take: a document a request is in flight on, and one a caller holds.
// The first goes when its request ends.
func TestOpenTracker_ADocumentSomeoneHoldsOrIsMidRequestOnIsNeverEvicted(t *testing.T) {
	conn := &stubCaller{}
	tracker := base.NewOpenTracker(base.New(conn, "stubls"), "zig")
	ctx := context.Background()
	uris := writeDocs(t, base.MaxUnheldDocuments+3)
	inFlight, held := uris[0], uris[1]

	release, err := tracker.Hold(ctx, inFlight) // the oldest, with a request that has not finished
	if err != nil {
		t.Fatal(err)
	}
	if err := tracker.Open(ctx, openParams(held, "held\n")); err != nil {
		t.Fatal(err)
	}
	for _, uri := range uris[2:] {
		holdAndRelease(t, tracker, uri)
	}

	closed := closedURIs(t, conn)
	if slices.Contains(closed, inFlight) || slices.Contains(closed, held) {
		t.Fatalf("closed %v: the document with a request in flight or one a caller holds was evicted", closed)
	}
	if len(closed) == 0 {
		t.Fatal("nothing was closed although the unheld documents are past the bound")
	}

	release()

	if closed = closedURIs(t, conn); !slices.Contains(closed, inFlight) {
		t.Fatalf("closed %v after the request ended, want the oldest unheld document, %s, to go", closed, filepath.Base(inFlight))
	}
	if slices.Contains(closed, held) {
		t.Fatalf("closed %v: the document a caller holds was evicted", closed)
	}
}

// TestLazyAdapter_ManyQueriesDoNotLeaveTheirDocumentsOpen is the leak at the adapter a
// user meets it on: a query per file, over many files.
func TestLazyAdapter_ManyQueriesDoNotLeaveTheirDocumentsOpen(t *testing.T) {
	conn := &stubCaller{}
	ad := base.NewLazyAdapter(conn, "stubls", languageOfExtension)
	uris := writeDocs(t, 3*base.MaxUnheldDocuments)

	for _, uri := range uris {
		if _, err := ad.DocumentSymbols(context.Background(), protocol.DocumentSymbolParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: uri},
		}); err != nil {
			t.Fatalf("DocumentSymbols = %v", err)
		}
	}

	opens, closes := len(openedDocs(t, conn)), len(closedURIs(t, conn))
	if opens != len(uris) || opens-closes != base.MaxUnheldDocuments {
		t.Fatalf("%d queries sent %d didOpen and %d didClose, want every document opened and all but %d closed again",
			len(uris), opens, closes, base.MaxUnheldDocuments)
	}
}

// TestOpenTracker_ADocumentChangedWhereTheWatcherDoesNotLookIsOpenedAgain covers the
// files the watcher skips (vendor, node_modules, dist and the like): nothing tells the
// tracker they changed, so the next query checks the file itself. An unchanged file
// costs no didOpen.
func TestOpenTracker_ADocumentChangedWhereTheWatcherDoesNotLookIsOpenedAgain(t *testing.T) {
	conn := &stubCaller{}
	tracker := base.NewOpenTracker(base.New(conn, "stubls"), "zig")
	uri := writeDocs(t, 1)[0]
	path := paths.URIToPath(uri)
	holdAndRelease(t, tracker, uri)
	holdAndRelease(t, tracker, uri)
	if got := len(openedDocs(t, conn)); got != 1 {
		t.Fatalf("sent %d didOpen for an unchanged file, want 1", got)
	}

	if err := os.WriteFile(path, []byte("a longer text than before\n"), 0o600); err != nil { // a new size
		t.Fatal(err)
	}
	holdAndRelease(t, tracker, uri)

	opened := openedDocs(t, conn)
	if len(opened) != 2 || opened[1].Text != "a longer text than before\n" {
		t.Fatalf("didOpen after the file changed = %#v, want a second open carrying the new text", opened)
	}
	if got := closedURIs(t, conn); len(got) != 1 || got[0] != uri {
		t.Fatalf("closed %v, want the out-of-date copy closed before it was opened again", got)
	}

	later := time.Now().Add(time.Hour) // the same size, a new modification time
	if err := os.Chtimes(path, later, later); err != nil {
		t.Fatal(err)
	}
	holdAndRelease(t, tracker, uri)
	if got := len(openedDocs(t, conn)); got != 3 {
		t.Fatalf("sent %d didOpen after a change of modification time only, want 3", got)
	}

	// A new size under the modification time it had: an editor that restores the time,
	// or two writes inside one tick of the file system's clock.
	if err := os.WriteFile(path, []byte("shorter\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, later, later); err != nil {
		t.Fatal(err)
	}
	holdAndRelease(t, tracker, uri)
	if got := len(openedDocs(t, conn)); got != 4 {
		t.Fatalf("sent %d didOpen after a change of size only, want 4", got)
	}
}

// TestOpenTracker_AChangeUnderACallersHoldIsTheCallersToHandle pins what the check
// leaves alone: a document a caller opened with its own text and still holds.
func TestOpenTracker_AChangeUnderACallersHoldIsTheCallersToHandle(t *testing.T) {
	conn := &stubCaller{}
	tracker := base.NewOpenTracker(base.New(conn, "stubls"), "zig")
	ctx := context.Background()
	uri := writeDocs(t, 1)[0]
	if err := tracker.Open(ctx, openParams(uri, "the caller's text\n")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(paths.URIToPath(uri), []byte("changed under the holder\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	holdAndRelease(t, tracker, uri)

	if got := len(openedDocs(t, conn)); got != 1 || len(closedURIs(t, conn)) != 0 {
		t.Fatalf("a query reopened a document a caller holds (%d didOpen, %d didClose)", got, len(closedURIs(t, conn)))
	}
}

// TestOpenTracker_ADeletedDocumentTheWatcherDidNotReportIsReportedByTheNextQuery pins
// the failure: the stale copy is closed, and the query says the file cannot be opened,
// rather than being answered from a document that no longer exists.
func TestOpenTracker_ADeletedDocumentTheWatcherDidNotReportIsReportedByTheNextQuery(t *testing.T) {
	conn := &stubCaller{}
	tracker := base.NewOpenTracker(base.New(conn, "stubls"), "zig")
	uri := writeDocs(t, 1)[0]
	holdAndRelease(t, tracker, uri)
	if err := os.Remove(paths.URIToPath(uri)); err != nil {
		t.Fatal(err)
	}

	_, err := tracker.Hold(context.Background(), uri)

	if err == nil {
		t.Fatal("Hold on a deleted file = nil error, want the open failure")
	}
	if got := closedURIs(t, conn); len(got) != 1 || got[0] != uri {
		t.Fatalf("closed %v, want the stale copy closed", got)
	}
}

// TestOpenTracker_AChangeWhileARequestIsInFlightIsLeftToThatRequest pins the other half
// of the check: a document a request is in flight on is not swapped under it, so a
// second query that finds the file changed shares the copy, and the next one after both
// have finished opens the new file.
func TestOpenTracker_AChangeWhileARequestIsInFlightIsLeftToThatRequest(t *testing.T) {
	conn := &stubCaller{}
	tracker := base.NewOpenTracker(base.New(conn, "stubls"), "zig")
	ctx := context.Background()
	uri := writeDocs(t, 1)[0]
	releaseFirst, err := tracker.Hold(ctx, uri)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(paths.URIToPath(uri), []byte("changed while the first request is in flight\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	releaseSecond, err := tracker.Hold(ctx, uri)
	if err != nil {
		t.Fatal(err)
	}

	if opens, closes := len(openedDocs(t, conn)), len(closedURIs(t, conn)); opens != 1 || closes != 0 {
		t.Fatalf("%d didOpen and %d didClose with a request in flight, want the one open left alone", opens, closes)
	}
	releaseFirst()
	releaseSecond()

	holdAndRelease(t, tracker, uri)

	opened := openedDocs(t, conn)
	if len(opened) != 2 || opened[1].Text != "changed while the first request is in flight\n" {
		t.Fatalf("didOpen = %#v, want the changed file opened once nothing was using the old copy", opened)
	}
}

// TestOpenTracker_EnsureAloneKeepsTheUnheldDocumentsBounded is the bound for a caller
// that only Ensures (it never releases anything): the 65th document opened closes the
// least recently used with no request ending to trigger it.
func TestOpenTracker_EnsureAloneKeepsTheUnheldDocumentsBounded(t *testing.T) {
	const extra = 3
	conn := &stubCaller{}
	tracker := base.NewOpenTracker(base.New(conn, "stubls"), "zig")
	uris := writeDocs(t, base.MaxUnheldDocuments+extra)

	for _, uri := range uris {
		if err := tracker.Ensure(context.Background(), uri); err != nil {
			t.Fatal(err)
		}
	}

	if got, want := closedURIs(t, conn), uris[:extra]; !slices.Equal(got, want) {
		t.Fatalf("closed %v, want the %d least recently used %v", got, extra, want)
	}
}

// cancelAwareCaller is a transport that refuses a notification once the context it was
// sent under is done, as a connection being torn down does.
type cancelAwareCaller struct{ *stubCaller }

func (c cancelAwareCaller) Notify(ctx context.Context, method string, params any) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return c.stubCaller.Notify(ctx, method, params)
}

// TestOpenTracker_AnEvictionIsSentWhoseRequestsContextIsAlreadyDone pins why the
// eviction is detached from its caller: a request releases its hold after its context
// ended (the tool's deadline passed, or the client went away), and the close it owes
// the server must still go out, or the server keeps a document the tracker has
// forgotten.
func TestOpenTracker_AnEvictionIsSentWhoseRequestsContextIsAlreadyDone(t *testing.T) {
	conn := &stubCaller{}
	tracker := base.NewOpenTracker(base.New(cancelAwareCaller{conn}, "stubls"), "zig")
	uris := writeDocs(t, base.MaxUnheldDocuments+1)
	ctx, cancel := context.WithCancel(context.Background())
	release, err := tracker.Hold(ctx, uris[0]) // the oldest, held while the others are opened
	if err != nil {
		t.Fatal(err)
	}
	for _, uri := range uris[1:] {
		holdAndRelease(t, tracker, uri)
	}
	cancel()

	release() // the 65th unheld document: the oldest is closed, under a context that is done

	if got := closedURIs(t, conn); len(got) != 1 || got[0] != uris[0] {
		t.Fatalf("closed %v, want the oldest, %s, closed although its request's context was done", got, filepath.Base(uris[0]))
	}
}
