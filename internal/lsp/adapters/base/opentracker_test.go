package base_test

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/plumbkit/plumb/internal/lsp/adapters/base"
	"github.com/plumbkit/plumb/internal/lsp/protocol"
	"github.com/plumbkit/plumb/internal/paths"
)

// writeTrackedDoc materialises a document under t.TempDir and returns its URI.
func writeTrackedDoc(t *testing.T, name, contents string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
		t.Fatalf("writing %s: %v", path, err)
	}
	return paths.PathToURI(path)
}

// openedDocs returns the text-document item of every didOpen the tracker sent,
// in order.
func openedDocs(t *testing.T, conn *stubCaller) []protocol.TextDocumentItem {
	t.Helper()
	var out []protocol.TextDocumentItem
	for _, r := range conn.sent() {
		if r.method != protocol.MethodDidOpen {
			continue
		}
		params, ok := r.params.(protocol.DidOpenTextDocumentParams)
		if !ok {
			t.Fatalf("didOpen params = %#v, want protocol.DidOpenTextDocumentParams", r.params)
		}
		out = append(out, params.TextDocument)
	}
	return out
}

// closedURIs returns the URI of every didClose the tracker sent, in order.
func closedURIs(t *testing.T, conn *stubCaller) []string {
	t.Helper()
	var out []string
	for _, r := range conn.sent() {
		if r.method != protocol.MethodDidClose {
			continue
		}
		params, ok := r.params.(protocol.DidCloseTextDocumentParams)
		if !ok {
			t.Fatalf("didClose params = %#v, want protocol.DidCloseTextDocumentParams", r.params)
		}
		out = append(out, params.TextDocument.URI)
	}
	return out
}

// TestOpenTracker_EnsureSendsDidOpenOnceWithTheLanguageID pins the wire shape of
// the lazy open: the document's on-disk text, version 1, and the tracker's own
// languageId — and exactly one didOpen however many times a query asks for it.
func TestOpenTracker_EnsureSendsDidOpenOnceWithTheLanguageID(t *testing.T) {
	conn := &stubCaller{}
	tracker := base.NewOpenTracker(base.New(conn, "stubls"), "swift")
	uri := writeTrackedDoc(t, "Greeter.swift", "struct Greeter {}\n")

	for range 3 {
		if err := tracker.Ensure(context.Background(), uri); err != nil {
			t.Fatalf("Ensure = %v, want nil error", err)
		}
	}

	opened := openedDocs(t, conn)
	if len(opened) != 1 {
		t.Fatalf("sent %d didOpen notifications, want exactly 1 — the tracker must cache", len(opened))
	}
	want := protocol.TextDocumentItem{URI: uri, LanguageID: "swift", Version: 1, Text: "struct Greeter {}\n"}
	if opened[0] != want {
		t.Fatalf("didOpen document = %#v, want %#v", opened[0], want)
	}
}

// TestOpenTracker_EnsureUsesItsOwnLanguageID proves the languageId is
// per-tracker state, not a package constant: the adapters sharing this
// type each send their own.
func TestOpenTracker_EnsureUsesItsOwnLanguageID(t *testing.T) {
	for _, languageID := range []string{"swift", "zig", "html"} {
		t.Run(languageID, func(t *testing.T) {
			conn := &stubCaller{}
			tracker := base.NewOpenTracker(base.New(conn, "stubls"), languageID)
			uri := writeTrackedDoc(t, "doc."+languageID, "x\n")

			if err := tracker.Ensure(context.Background(), uri); err != nil {
				t.Fatalf("Ensure = %v, want nil error", err)
			}
			if opened := openedDocs(t, conn); len(opened) != 1 || opened[0].LanguageID != languageID {
				t.Fatalf("didOpen languageId = %#v, want %q", opened, languageID)
			}
		})
	}
}

// TestOpenTracker_EnsureLabelsAnUnreadableDocument pins "<server> open <uri>",
// the label the lazy-open adapters surface when the file is not there.
// conformance.RunLazyOpenErrorContract pins the same string from the adapter
// side; this pins it where it is produced.
func TestOpenTracker_EnsureLabelsAnUnreadableDocument(t *testing.T) {
	conn := &stubCaller{}
	tracker := base.NewOpenTracker(base.New(conn, "stubls"), "swift")
	missing := paths.PathToURI(filepath.Join(t.TempDir(), "absent.swift"))

	err := tracker.Ensure(context.Background(), missing)
	if err == nil {
		t.Fatal("Ensure on a document that is not on disk = nil error, want the open failure")
	}
	// The cause is the operating system's own open error, whose wording is
	// platform-specific: the prefix pins the label, errors.Is pins the %w.
	if want := "stubls open " + missing + ": "; !strings.HasPrefix(err.Error(), want) {
		t.Fatalf("error = %q, want prefix %q", err, want)
	}
	if !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("error %q does not unwrap to fs.ErrNotExist — the %%w wrapping was lost", err)
	}
	if opened := openedDocs(t, conn); len(opened) != 0 {
		t.Fatalf("sent %#v, want nothing — an unreadable document must not reach the transport", opened)
	}
}

// TestOpenTracker_EnsureRetriesAfterAFailedDidOpen pins the tracking boundary: a
// document is recorded open only once the notification is away, so a transport
// failure does not leave the adapter believing a document is open that the
// server never saw.
func TestOpenTracker_EnsureRetriesAfterAFailedDidOpen(t *testing.T) {
	conn := &stubCaller{notifyErr: errTransport}
	tracker := base.NewOpenTracker(base.New(conn, "stubls"), "zig")
	uri := writeTrackedDoc(t, "main.zig", "pub fn main() void {}\n")
	ctx := context.Background()

	err := tracker.Ensure(ctx, uri)
	if want := "stubls didOpen: " + errTransport.Error(); err == nil || err.Error() != want {
		t.Fatalf("Ensure = %v, want %q", err, want)
	}
	if !errors.Is(err, errTransport) {
		t.Fatalf("error %q does not unwrap to the cause", err)
	}

	conn.mu.Lock()
	conn.notifyErr = nil
	conn.mu.Unlock()

	if err := tracker.Ensure(ctx, uri); err != nil {
		t.Fatalf("Ensure after the transport recovered = %v, want nil error", err)
	}
	if opened := openedDocs(t, conn); len(opened) != 2 {
		t.Fatalf("sent %d didOpen notifications, want 2 — the failed open must be retried", len(opened))
	}
}

// TestOpenTracker_RefreshClosesTrackedDocumentsSoTheNextEnsureReopens covers the
// whole staleness cycle: an open document that changes on disk is closed and
// forgotten, and the next query opens it again with the new content.
func TestOpenTracker_RefreshClosesTrackedDocumentsSoTheNextEnsureReopens(t *testing.T) {
	conn := &stubCaller{}
	tracker := base.NewOpenTracker(base.New(conn, "stubls"), "html")
	ctx := context.Background()
	uri := writeTrackedDoc(t, "index.html", "<p>one</p>\n")

	if err := tracker.Ensure(ctx, uri); err != nil {
		t.Fatalf("Ensure = %v, want nil error", err)
	}
	if err := os.WriteFile(paths.URIToPath(uri), []byte("<p>two</p>\n"), 0o600); err != nil {
		t.Fatalf("rewriting the document: %v", err)
	}
	tracker.Refresh(ctx, []protocol.FileEvent{{URI: uri, Type: protocol.FileChanged}})
	if err := tracker.Ensure(ctx, uri); err != nil {
		t.Fatalf("Ensure after Refresh = %v, want nil error", err)
	}

	if got := closedURIs(t, conn); len(got) != 1 || got[0] != uri {
		t.Fatalf("didClose URIs = %#v, want exactly [%s]", got, uri)
	}
	opened := openedDocs(t, conn)
	if len(opened) != 2 {
		t.Fatalf("sent %d didOpen notifications, want 2 — Refresh must force a reopen", len(opened))
	}
	if opened[1].Text != "<p>two</p>\n" {
		t.Fatalf("reopened text = %q, want the fresh on-disk content", opened[1].Text)
	}
}

// TestOpenTracker_CloseForgetsTheDocumentSoTheNextEnsureReopens covers a close
// that does not come from Refresh: a caller that opened the same document for one
// request closes it through the adapter. The tracker must forget it, or the next
// Ensure would skip the didOpen and the server would be asked about a document it
// no longer holds.
func TestOpenTracker_CloseForgetsTheDocumentSoTheNextEnsureReopens(t *testing.T) {
	conn := &stubCaller{}
	tracker := base.NewOpenTracker(base.New(conn, "stubls"), "zig")
	ctx := context.Background()
	uri := writeTrackedDoc(t, "main.zig", "pub fn main() void {}\n")

	if err := tracker.Ensure(ctx, uri); err != nil {
		t.Fatalf("Ensure = %v, want nil error", err)
	}
	params := protocol.DidCloseTextDocumentParams{TextDocument: protocol.TextDocumentIdentifier{URI: uri}}
	if err := tracker.Close(ctx, params); err != nil {
		t.Fatalf("Close = %v, want nil error", err)
	}
	if err := tracker.Ensure(ctx, uri); err != nil {
		t.Fatalf("Ensure after Close = %v, want nil error", err)
	}

	if got := closedURIs(t, conn); len(got) != 1 || got[0] != uri {
		t.Fatalf("didClose URIs = %#v, want exactly [%s]", got, uri)
	}
	if opened := openedDocs(t, conn); len(opened) != 2 {
		t.Fatalf("sent %d didOpen notifications, want 2 — Close must force a reopen", len(opened))
	}
}

// TestOpenTracker_CloseForADocumentItDoesNotTrackStillCloses proves Close, unlike
// Refresh, is not scoped to what the tracker opened: it is the caller's close, and
// the caller may have opened the document itself.
func TestOpenTracker_CloseForADocumentItDoesNotTrackStillCloses(t *testing.T) {
	conn := &stubCaller{}
	tracker := base.NewOpenTracker(base.New(conn, "stubls"), "swift")
	uri := writeTrackedDoc(t, "Greeter.swift", "struct Greeter {}\n")

	params := protocol.DidCloseTextDocumentParams{TextDocument: protocol.TextDocumentIdentifier{URI: uri}}
	if err := tracker.Close(context.Background(), params); err != nil {
		t.Fatalf("Close = %v, want nil error", err)
	}
	if got := closedURIs(t, conn); len(got) != 1 || got[0] != uri {
		t.Fatalf("didClose URIs = %#v, want exactly [%s]", got, uri)
	}
}

// TestOpenTracker_RefreshIgnoresUntrackedDocuments proves Refresh is scoped to
// what the tracker itself opened: plumb hands it every watched-file event, and
// closing a document the server never opened would be a spurious notification.
func TestOpenTracker_RefreshIgnoresUntrackedDocuments(t *testing.T) {
	conn := &stubCaller{}
	tracker := base.NewOpenTracker(base.New(conn, "stubls"), "swift")
	ctx := context.Background()
	tracked := writeTrackedDoc(t, "Greeter.swift", "struct Greeter {}\n")

	if err := tracker.Ensure(ctx, tracked); err != nil {
		t.Fatalf("Ensure = %v, want nil error", err)
	}
	tracker.Refresh(ctx, []protocol.FileEvent{
		{URI: "file:///elsewhere/Other.swift", Type: protocol.FileChanged},
		{URI: tracked, Type: protocol.FileChanged},
	})
	// A second Refresh over the same events must stay silent: the document was
	// dropped from the map by the first.
	tracker.Refresh(ctx, []protocol.FileEvent{{URI: tracked, Type: protocol.FileChanged}})

	if got := closedURIs(t, conn); len(got) != 1 || got[0] != tracked {
		t.Fatalf("didClose URIs = %#v, want exactly [%s]", got, tracked)
	}
}

// TestOpenTracker_ConcurrentEnsureAndRefresh is a race-detector target: the
// adapters call Ensure from concurrent queries while watched-file events arrive
// on another goroutine.
func TestOpenTracker_ConcurrentEnsureAndRefresh(t *testing.T) {
	conn := &stubCaller{}
	tracker := base.NewOpenTracker(base.New(conn, "stubls"), "swift")
	ctx := context.Background()
	uri := writeTrackedDoc(t, "Greeter.swift", "struct Greeter {}\n")

	var wg sync.WaitGroup
	for range 8 {
		wg.Add(2)
		go func() {
			defer wg.Done()
			if err := tracker.Ensure(ctx, uri); err != nil {
				t.Errorf("Ensure = %v, want nil error", err)
			}
		}()
		go func() {
			defer wg.Done()
			tracker.Refresh(ctx, []protocol.FileEvent{{URI: uri, Type: protocol.FileChanged}})
		}()
	}
	wg.Wait()
}

// openParams is the didOpen a tool sends for uri: its own guess at the languageId
// and the text it has just read.
func openParams(uri, text string) protocol.DidOpenTextDocumentParams {
	return protocol.DidOpenTextDocumentParams{
		TextDocument: protocol.TextDocumentItem{URI: uri, LanguageID: "plaintext", Version: 1, Text: text},
	}
}

func closeParams(uri string) protocol.DidCloseTextDocumentParams {
	return protocol.DidCloseTextDocumentParams{TextDocument: protocol.TextDocumentIdentifier{URI: uri}}
}

// TestOpenTracker_OverlappingHoldersShareOneDocumentAndTheLastCloseEndsIt is the
// race two tool calls on one file used to run: the first call to finish closed the
// document under the second, which then queried a server that no longer held it
// (an error from sourcekit-lsp, an empty answer from zls). The document stays open
// for as long as either call holds it.
func TestOpenTracker_OverlappingHoldersShareOneDocumentAndTheLastCloseEndsIt(t *testing.T) {
	conn := &stubCaller{}
	tracker := base.NewOpenTracker(base.New(conn, "stubls"), "zig")
	ctx := context.Background()
	uri := writeTrackedDoc(t, "main.zig", "pub fn main() void {}\n")

	for range 2 { // call A and call B each open the document for their requests
		if err := tracker.Open(ctx, openParams(uri, "pub fn main() void {}\n")); err != nil {
			t.Fatalf("Open = %v, want nil error", err)
		}
	}
	if opened := openedDocs(t, conn); len(opened) != 1 {
		t.Fatalf("sent %d didOpen notifications for two holders, want 1: a second didOpen would replace "+
			"a document the first call is mid-request on", len(opened))
	}

	if err := tracker.Close(ctx, closeParams(uri)); err != nil { // call A ends
		t.Fatalf("Close = %v, want nil error", err)
	}
	if got := closedURIs(t, conn); len(got) != 0 {
		t.Fatalf("didClose sent %v while call B still holds the document", got)
	}
	if err := tracker.Ensure(ctx, uri); err != nil { // call B's request
		t.Fatalf("Ensure = %v, want nil error", err)
	}
	if opened := openedDocs(t, conn); len(opened) != 1 {
		t.Fatalf("call B's query reopened the document (%d didOpen), want it still open", len(opened))
	}

	if err := tracker.Close(ctx, closeParams(uri)); err != nil { // call B ends
		t.Fatalf("Close = %v, want nil error", err)
	}
	if got := closedURIs(t, conn); len(got) != 1 || got[0] != uri {
		t.Fatalf("didClose URIs = %#v, want exactly [%s] once the last holder let go", got, uri)
	}
	if err := tracker.Ensure(ctx, uri); err != nil {
		t.Fatalf("Ensure after the last close = %v, want nil error", err)
	}
	if opened := openedDocs(t, conn); len(opened) != 2 {
		t.Fatalf("sent %d didOpen notifications, want 2: the closed document must be reopened", len(opened))
	}
}

// TestOpenTracker_ACallAfterTheLastCloseOpensTheDocumentAgain pins that the last
// holder's close ends the hold as well as the document: a later call is a first
// holder again, so it sends its own didOpen and its own didClose rather than
// sharing a copy the server no longer has.
func TestOpenTracker_ACallAfterTheLastCloseOpensTheDocumentAgain(t *testing.T) {
	conn := &stubCaller{}
	tracker := base.NewOpenTracker(base.New(conn, "stubls"), "zig")
	ctx := context.Background()
	uri := writeTrackedDoc(t, "main.zig", "pub fn main() void {}\n")

	for call := 1; call <= 2; call++ {
		if err := tracker.Open(ctx, openParams(uri, "pub fn main() void {}\n")); err != nil {
			t.Fatalf("call %d: Open = %v, want nil error", call, err)
		}
		if err := tracker.Close(ctx, closeParams(uri)); err != nil {
			t.Fatalf("call %d: Close = %v, want nil error", call, err)
		}
	}

	if opened := openedDocs(t, conn); len(opened) != 2 {
		t.Errorf("sent %d didOpen notifications for two calls in turn, want 2: the second call found a "+
			"hold left behind by the first and shared a document the server had closed", len(opened))
	}
	if got := closedURIs(t, conn); len(got) != 2 {
		t.Errorf("didClose URIs = %#v, want one per call", got)
	}
}

// TestOpenTracker_OpenSendsTheCallersTextUnderTheTrackersLanguageID pins what the
// first holder's didOpen carries: the text the caller read, and the languageId the
// server keys its parser off — which a generic tool guessing from an extension
// does not know.
func TestOpenTracker_OpenSendsTheCallersTextUnderTheTrackersLanguageID(t *testing.T) {
	conn := &stubCaller{}
	tracker := base.NewOpenTracker(base.New(conn, "stubls"), "swift")
	uri := writeTrackedDoc(t, "Greeter.swift", "on disk\n")

	if err := tracker.Open(context.Background(), openParams(uri, "the caller's text\n")); err != nil {
		t.Fatalf("Open = %v, want nil error", err)
	}

	opened := openedDocs(t, conn)
	if len(opened) != 1 || opened[0].Text != "the caller's text\n" || opened[0].LanguageID != "swift" {
		t.Fatalf("didOpen = %#v, want the caller's text under languageId swift", opened)
	}
}

// TestOpenTracker_OpenReplacesACopyTheTrackerOpenedEarlier covers a document an
// earlier query left open: the tracker's copy may be older than the file, and a
// second didOpen for an open document is not allowed, so it is closed and opened
// again with the caller's text.
func TestOpenTracker_OpenReplacesACopyTheTrackerOpenedEarlier(t *testing.T) {
	conn := &stubCaller{}
	tracker := base.NewOpenTracker(base.New(conn, "stubls"), "zig")
	ctx := context.Background()
	uri := writeTrackedDoc(t, "main.zig", "old\n")
	if err := tracker.Ensure(ctx, uri); err != nil {
		t.Fatalf("Ensure = %v", err)
	}

	if err := tracker.Open(ctx, openParams(uri, "new\n")); err != nil {
		t.Fatalf("Open = %v, want nil error", err)
	}

	sent := conn.sent()
	order := make([]string, 0, len(sent))
	for _, r := range sent {
		order = append(order, r.method)
	}
	if want := []string{protocol.MethodDidOpen, protocol.MethodDidClose, protocol.MethodDidOpen}; strings.Join(order, ",") != strings.Join(want, ",") {
		t.Fatalf("notifications = %v, want %v", order, want)
	}
	if opened := openedDocs(t, conn); opened[1].Text != "new\n" {
		t.Fatalf("second didOpen text = %q, want the caller's", opened[1].Text)
	}
}

// TestOpenTracker_FailedOpenHoldsNothing: a didOpen the transport refused leaves
// no hold behind, or the next holder's close would be counted against a ghost and
// the document would never close.
func TestOpenTracker_FailedOpenHoldsNothing(t *testing.T) {
	conn := &stubCaller{notifyErr: errTransport}
	tracker := base.NewOpenTracker(base.New(conn, "stubls"), "zig")
	ctx := context.Background()
	uri := writeTrackedDoc(t, "main.zig", "pub fn main() void {}\n")

	if err := tracker.Open(ctx, openParams(uri, "x")); !errors.Is(err, errTransport) {
		t.Fatalf("Open = %v, want the transport error", err)
	}
	conn.mu.Lock()
	conn.notifyErr = nil
	conn.mu.Unlock()
	if err := tracker.Open(ctx, openParams(uri, "x")); err != nil {
		t.Fatalf("Open after recovery = %v", err)
	}
	if err := tracker.Close(ctx, closeParams(uri)); err != nil {
		t.Fatalf("Close = %v", err)
	}

	// The refused open's own defensive close (see TestOpenTracker_ARefusedOpenIsClosedAgain),
	// then the recovered holder's. A ghost holder would leave the second one unsent.
	if got := closedURIs(t, conn); len(got) != 2 {
		t.Fatalf("didClose URIs = %#v, want 2: the failed open must not count as a holder", got)
	}
}

// TestOpenTracker_CloseAfterRefreshSendsNothingMore: a hold whose document was
// closed by Refresh (it changed on disk) has nothing left to close.
func TestOpenTracker_CloseAfterRefreshSendsNothingMore(t *testing.T) {
	conn := &stubCaller{}
	tracker := base.NewOpenTracker(base.New(conn, "stubls"), "zig")
	ctx := context.Background()
	uri := writeTrackedDoc(t, "main.zig", "pub fn main() void {}\n")
	if err := tracker.Open(ctx, openParams(uri, "x")); err != nil {
		t.Fatalf("Open = %v", err)
	}

	tracker.Refresh(ctx, []protocol.FileEvent{{URI: uri, Type: protocol.FileChanged}})
	if err := tracker.Close(ctx, closeParams(uri)); err != nil {
		t.Fatalf("Close = %v", err)
	}

	if got := closedURIs(t, conn); len(got) != 1 {
		t.Fatalf("didClose URIs = %#v, want only Refresh's: the document was already closed", got)
	}
}

// TestOpenTracker_ConcurrentHoldersCloseOnce runs many overlapping holders of one
// document and asserts one didOpen and one didClose in all — the count must hold
// under the race detector, not only in sequence.
func TestOpenTracker_ConcurrentHoldersCloseOnce(t *testing.T) {
	conn := &stubCaller{}
	tracker := base.NewOpenTracker(base.New(conn, "stubls"), "zig")
	ctx := context.Background()
	uri := writeTrackedDoc(t, "main.zig", "pub fn main() void {}\n")

	const holders = 16
	var opened, finished sync.WaitGroup
	opened.Add(holders)
	finished.Add(holders)
	for range holders {
		go func() {
			defer finished.Done()
			if err := tracker.Open(ctx, openParams(uri, "x")); err != nil {
				t.Errorf("Open = %v", err)
			}
			opened.Done()
			opened.Wait() // every holder is in before any lets go
			if err := tracker.Close(ctx, closeParams(uri)); err != nil {
				t.Errorf("Close = %v", err)
			}
		}()
	}
	finished.Wait()

	if got := len(openedDocs(t, conn)); got != 1 {
		t.Errorf("sent %d didOpen notifications for %d holders, want 1", got, holders)
	}
	if got := closedURIs(t, conn); len(got) != 1 {
		t.Errorf("sent %d didClose notifications for %d holders, want 1", len(got), holders)
	}
}

// TestOpenTracker_ASecondHolderAfterARefreshOpensTheDocumentAgain is the sequence
// Open(A), Refresh, Open(B): the file changed under A, so the server's copy was closed,
// and B must not be told it shares a copy that is gone. Before, B sent no didOpen
// because A still held the document, and B's diagnostics waited out their timeout for
// a document the server did not have.
func TestOpenTracker_ASecondHolderAfterARefreshOpensTheDocumentAgain(t *testing.T) {
	conn := &stubCaller{}
	tracker := base.NewOpenTracker(base.New(conn, "stubls"), "swift")
	ctx := context.Background()
	uri := writeTrackedDoc(t, "Greeter.swift", "struct Greeter {}\n")
	if err := tracker.Open(ctx, openParams(uri, "A\n")); err != nil {
		t.Fatal(err)
	}
	tracker.Refresh(ctx, []protocol.FileEvent{{URI: uri, Type: protocol.FileChanged}})

	if err := tracker.Open(ctx, openParams(uri, "B\n")); err != nil {
		t.Fatal(err)
	}

	opened := openedDocs(t, conn)
	if len(opened) != 2 || opened[1].Text != "B\n" {
		t.Fatalf("didOpen = %#v, want B's open sent after the refresh closed A's copy", opened)
	}

	// Both holders let go: the document is closed once more, by the last of them.
	for range 2 {
		if err := tracker.Close(ctx, protocol.DidCloseTextDocumentParams{TextDocument: protocol.TextDocumentIdentifier{URI: uri}}); err != nil {
			t.Fatal(err)
		}
	}
	if got := closedURIs(t, conn); len(got) != 2 {
		t.Fatalf("didClose sent %d times, want the refresh's and the last holder's", len(got))
	}
}
