package base_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/plumbkit/plumb/internal/lsp/adapters/base"
	"github.com/plumbkit/plumb/internal/lsp/protocol"
	"github.com/plumbkit/plumb/internal/paths"
)

func mustHold(t *testing.T, tracker *base.OpenTracker, uri string) (release func()) {
	t.Helper()
	release, err := tracker.Hold(context.Background(), uri)
	if err != nil {
		t.Fatalf("Hold = %v, want nil error", err)
	}
	return release
}

// TestOpenTracker_ARequestInFlightKeepsTheDocumentOpen is the race a by-name
// find_references lost on a lazy-opening server: its documentSymbol request only
// Ensured the document, so another call's last Close, arriving between the Ensure
// and the request, took the document away and the symbol that exists was not found.
// A Hold marks the request in flight, and nobody's Close ends the document under it.
func TestOpenTracker_ARequestInFlightKeepsTheDocumentOpen(t *testing.T) {
	conn := &stubCaller{}
	tracker := base.NewOpenTracker(base.New(conn, "stubls"), "zig")
	ctx := context.Background()
	uri := writeTrackedDoc(t, "main.zig", "pub fn main() void {}\n")

	release := mustHold(t, tracker, uri)                            // call A's documentSymbol request
	if err := tracker.Open(ctx, openParams(uri, "x")); err != nil { // call B, start to finish
		t.Fatalf("Open = %v", err)
	}
	if err := tracker.Close(ctx, closeParams(uri)); err != nil {
		t.Fatalf("Close = %v", err)
	}

	if got := closedURIs(t, conn); len(got) != 0 {
		t.Fatalf("didClose sent %v while a request was in flight on the document", got)
	}
	if opened := openedDocs(t, conn); len(opened) != 1 {
		t.Fatalf("sent %d didOpen notifications, want 1: a second would replace the document under the request", len(opened))
	}
	release()
	if got := closedURIs(t, conn); len(got) != 0 {
		t.Fatalf("releasing the request sent didClose %v: it only ends the request's protection", got)
	}
}

// TestOpenTracker_ReleaseEndsTheProtectionOnce: a release called twice must not
// take the protection of a second request still in flight away with it.
func TestOpenTracker_ReleaseEndsTheProtectionOnce(t *testing.T) {
	conn := &stubCaller{}
	tracker := base.NewOpenTracker(base.New(conn, "stubls"), "zig")
	ctx := context.Background()
	uri := writeTrackedDoc(t, "main.zig", "pub fn main() void {}\n")

	first := mustHold(t, tracker, uri)
	_ = mustHold(t, tracker, uri) // a second request, still in flight
	first()
	first()

	if err := tracker.Open(ctx, openParams(uri, "x")); err != nil {
		t.Fatalf("Open = %v", err)
	}
	if err := tracker.Close(ctx, closeParams(uri)); err != nil {
		t.Fatalf("Close = %v", err)
	}
	if got := closedURIs(t, conn); len(got) != 0 {
		t.Fatalf("didClose sent %v with a request still in flight: the second release of the first request "+
			"ended the second request's protection", got)
	}
}

// TestOpenTracker_ACloseAfterTheRequestsEndClosesTheDocument: the protection ends
// with the request, not with the document, so the next call finds the tracker in
// its ordinary state and closes what it opened.
func TestOpenTracker_ACloseAfterTheRequestsEndClosesTheDocument(t *testing.T) {
	conn := &stubCaller{}
	tracker := base.NewOpenTracker(base.New(conn, "stubls"), "zig")
	ctx := context.Background()
	uri := writeTrackedDoc(t, "main.zig", "pub fn main() void {}\n")

	mustHold(t, tracker, uri)() // a request that has finished
	if err := tracker.Open(ctx, openParams(uri, "x")); err != nil {
		t.Fatalf("Open = %v", err)
	}
	if err := tracker.Close(ctx, closeParams(uri)); err != nil {
		t.Fatalf("Close = %v", err)
	}

	sent := conn.sent()
	order := make([]string, 0, len(sent))
	for _, r := range sent {
		order = append(order, r.method)
	}
	// The request's copy is replaced by the caller's, which the caller then closes.
	want := []string{protocol.MethodDidOpen, protocol.MethodDidClose, protocol.MethodDidOpen, protocol.MethodDidClose}
	if strings.Join(order, ",") != strings.Join(want, ",") {
		t.Fatalf("notifications = %v, want %v", order, want)
	}
}

// TestOpenTracker_AHoldThatFailsProtectsNothing: a Hold whose open failed has no
// request behind it, so it must not leave the document unclosable.
func TestOpenTracker_AHoldThatFailsProtectsNothing(t *testing.T) {
	conn := &stubCaller{}
	tracker := base.NewOpenTracker(base.New(conn, "stubls"), "zig")
	ctx := context.Background()
	gone := paths.PathToURI(filepath.Join(t.TempDir(), "gone.zig"))

	release, err := tracker.Hold(ctx, gone)
	if err == nil || release != nil {
		t.Fatalf("Hold of an unreadable document = (%v, %v), want an error and no release", release != nil, err)
	}
	if !strings.Contains(err.Error(), "stubls") {
		t.Errorf("Hold error = %q, want it to name the server", err)
	}

	if err := os.WriteFile(paths.URIToPath(gone), []byte("pub fn main() void {}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := tracker.Open(ctx, openParams(gone, "x")); err != nil {
		t.Fatalf("Open = %v", err)
	}
	if err := tracker.Close(ctx, closeParams(gone)); err != nil {
		t.Fatalf("Close = %v", err)
	}
	if got := closedURIs(t, conn); len(got) != 1 {
		t.Fatalf("didClose URIs = %#v, want 1: the failed Hold left a request behind", got)
	}
}

// TestAdapter_EveryAdapterCountsItsHolders is the accounting the lazy-opening
// adapters used to have to themselves: an adapter with no tracker of its own (the
// TypeScript one, and every other that reads from disk) is held to the same count,
// so two overlapping find_references calls on one file do not close the document
// under each other. The caller's languageId is left as the caller gave it.
func TestAdapter_EveryAdapterCountsItsHolders(t *testing.T) {
	conn := &stubCaller{}
	a := base.New(conn, "stubls")
	ctx := context.Background()
	uri := writeTrackedDoc(t, "main.ts", "export const x = 1\n")

	for range 2 {
		if err := a.DidOpen(ctx, openParams(uri, "export const x = 1\n")); err != nil {
			t.Fatalf("DidOpen = %v", err)
		}
	}
	if err := a.DidClose(ctx, closeParams(uri)); err != nil {
		t.Fatalf("DidClose = %v", err)
	}
	if got := closedURIs(t, conn); len(got) != 0 {
		t.Fatalf("didClose sent %v while the second call still holds the document", got)
	}
	if err := a.DidClose(ctx, closeParams(uri)); err != nil {
		t.Fatalf("DidClose = %v", err)
	}

	opened := openedDocs(t, conn)
	if len(opened) != 1 || opened[0].LanguageID != "plaintext" {
		t.Errorf("didOpen = %#v, want one, under the caller's languageId", opened)
	}
	if got := closedURIs(t, conn); len(got) != 1 {
		t.Errorf("didClose URIs = %#v, want one, from the last holder", got)
	}
}

// TestOpenTracker_ARefusedOpenIsClosedAgain: a didOpen the caller's context gave up
// on can still reach the server, because the transport finishes the write. The
// caller then skips its close (it was told the open failed), and the document
// would stay open with nobody holding it, so the tracker closes it itself.
func TestOpenTracker_ARefusedOpenIsClosedAgain(t *testing.T) {
	conn := &stubCaller{notifyErr: errTransport}
	a := base.New(conn, "stubls")
	uri := writeTrackedDoc(t, "main.ts", "export const x = 1\n")

	err := a.DidOpen(context.Background(), openParams(uri, "x"))
	if !errors.Is(err, errTransport) {
		t.Fatalf("DidOpen = %v, want the transport error", err)
	}

	if got := closedURIs(t, conn); len(got) != 1 || got[0] != uri {
		t.Fatalf("didClose URIs = %#v, want [%s]: an open whose outcome is unknown must be closed", got, uri)
	}
}
