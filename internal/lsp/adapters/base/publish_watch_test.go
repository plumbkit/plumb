package base_test

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"reflect"
	"testing"
	"time"

	"github.com/plumbkit/plumb/internal/lsp/adapters/base"
	"github.com/plumbkit/plumb/internal/lsp/protocol"
	"github.com/plumbkit/plumb/internal/paths"
)

const watchAfter = 1500 * time.Millisecond

// newWatchedAdapter is a lazy adapter whose publish watch gives up after maxResyncs re-syncs
// and whose timers the test fires.
func newWatchedAdapter(t *testing.T, maxResyncs int) (*base.LazyAdapter, *stubCaller, *base.ManualTimers) {
	t.Helper()
	conn := &stubCaller{}
	timers := &base.ManualTimers{}
	ad := base.NewLazyAdapter(conn, "stubls", func(string) string { return "typescript" },
		base.WithManualPublishWatch(base.PublishWatch{After: watchAfter, Max: maxResyncs}, timers))
	return ad, conn, timers
}

// publishFor is the server publishing diagnostics for uri.
func publishFor(t *testing.T, conn *stubCaller, uri string) {
	t.Helper()
	conn.push(t, protocol.MethodPublishDiagnostics, json.RawMessage(fmt.Sprintf(`{"uri":%q,"diagnostics":[]}`, uri)))
}

// TestPublishWatch_ADocumentTheServerNeverPublishesForIsClosedAndOpenedAgain is the
// stall itself, as typescript-language-server has it: a document opened, and then no
// publish for it. The watch closes it and opens it again, from the file, once the
// timer fires, and leaves the holder's accounting alone: the holder's own close still
// ends the document.
func TestPublishWatch_ADocumentTheServerNeverPublishesForIsClosedAndOpenedAgain(t *testing.T) {
	ad, conn, timers := newWatchedAdapter(t, 2)
	ctx := context.Background()
	uri := writeTrackedDoc(t, "clean.ts", "export const x = 1\n")
	log := newEventLog(t, ad.Adapter, conn)
	if err := ad.DidOpen(ctx, openParams(uri, "caller's text\n")); err != nil {
		t.Fatal(err)
	}
	if got := timers.Delays(); !reflect.DeepEqual(got, []time.Duration{watchAfter}) {
		t.Fatalf("timers running after an open = %v, want one of %v", got, watchAfter)
	}

	timers.Fire()

	opened := openedDocs(t, conn)
	if len(opened) != 2 || opened[1].Text != "export const x = 1\n" || opened[1].LanguageID != "typescript" || opened[1].Version != 1 {
		t.Fatalf("didOpen = %#v, want the document opened again from the file under its language", opened)
	}
	if got := closedURIs(t, conn); len(got) != 1 || got[0] != uri {
		t.Fatalf("didClose = %v, want the one re-sync's", got)
	}
	if want := []string{"opened@0", "closed@1", "opened@2"}; !reflect.DeepEqual(log.snapshot(), want) {
		t.Fatalf("announced %q, want %q: the diagnostics cache must hear of the close and the open", log.snapshot(), want)
	}
	if err := ad.DidClose(ctx, closeParams(uri)); err != nil {
		t.Fatal(err)
	}
	if got := closedURIs(t, conn); len(got) != 2 {
		t.Fatalf("didClose sent %d times, want the re-sync's and the holder's: the holder still holds the document", len(got))
	}
}

func TestPublishWatch_APublishEndsTheWatch(t *testing.T) {
	ad, conn, timers := newWatchedAdapter(t, 2)
	uri := writeTrackedDoc(t, "clean.ts", "export const x = 1\n")
	if err := ad.DidOpen(context.Background(), openParams(uri, "x")); err != nil {
		t.Fatal(err)
	}

	publishFor(t, conn, uri)

	if got := timers.Armed(); got != 0 {
		t.Fatalf("%d timers running after the server published, want none", got)
	}
	timers.Fire()
	if got := closedURIs(t, conn); len(got) != 0 {
		t.Fatalf("didClose = %v for a document the server published for", got)
	}
}

func TestPublishWatch_APublishForAnotherDocumentDoesNotEndIt(t *testing.T) {
	ad, conn, timers := newWatchedAdapter(t, 2)
	uri := writeTrackedDoc(t, "clean.ts", "export const x = 1\n")
	if err := ad.DidOpen(context.Background(), openParams(uri, "x")); err != nil {
		t.Fatal(err)
	}

	publishFor(t, conn, "file:///elsewhere/other.ts")

	if got := timers.Armed(); got != 1 {
		t.Fatalf("%d timers running after a publish for another document, want the one", got)
	}
}

func TestPublishWatch_ClosingTheDocumentEndsTheWatch(t *testing.T) {
	ad, _, timers := newWatchedAdapter(t, 2)
	uri := writeTrackedDoc(t, "clean.ts", "export const x = 1\n")
	if err := ad.DidOpen(context.Background(), openParams(uri, "x")); err != nil {
		t.Fatal(err)
	}

	if err := ad.DidClose(context.Background(), closeParams(uri)); err != nil {
		t.Fatal(err)
	}

	if got := timers.Armed(); got != 0 {
		t.Fatalf("%d timers running for a closed document, want none", got)
	}
}

// TestPublishWatch_GivesUpAfterMaxResyncs bounds the churn on a server that has
// nothing to publish: it is asked to open the document Max more times, and no more.
func TestPublishWatch_GivesUpAfterMaxResyncs(t *testing.T) {
	ad, conn, timers := newWatchedAdapter(t, 2)
	uri := writeTrackedDoc(t, "clean.ts", "export const x = 1\n")
	if err := ad.DidOpen(context.Background(), openParams(uri, "x")); err != nil {
		t.Fatal(err)
	}

	for range 5 {
		timers.Fire()
	}

	if opens, closes := len(openedDocs(t, conn)), len(closedURIs(t, conn)); opens != 3 || closes != 2 {
		t.Fatalf("%d didOpen and %d didClose after five timers, want the open and two re-syncs (3 and 2)", opens, closes)
	}
	if got := timers.Armed(); got != 0 {
		t.Fatalf("%d timers running after the watch gave up, want none", got)
	}
}

// TestPublishWatch_ANewOpenStartsTheCountAgain: Max is per stall, not per document for
// the life of the process.
func TestPublishWatch_ANewOpenStartsTheCountAgain(t *testing.T) {
	ad, conn, timers := newWatchedAdapter(t, 1)
	ctx := context.Background()
	uri := writeTrackedDoc(t, "clean.ts", "export const x = 1\n")
	if err := ad.DidOpen(ctx, openParams(uri, "x")); err != nil {
		t.Fatal(err)
	}
	timers.Fire()
	timers.Fire() // the watch has given up
	if err := ad.DidClose(ctx, closeParams(uri)); err != nil {
		t.Fatal(err)
	}
	if err := ad.DidOpen(ctx, openParams(uri, "x")); err != nil {
		t.Fatal(err)
	}
	before := len(closedURIs(t, conn))

	timers.Fire()

	if got := len(closedURIs(t, conn)); got != before+1 {
		t.Fatalf("didClose sent %d times, want %d: a document opened afresh is watched afresh", got, before+1)
	}
}

// TestPublishWatch_AResyncWaitsForARequestInFlight: closing a document cancels the
// server's work on it, so the watch looks again once the request is over.
func TestPublishWatch_AResyncWaitsForARequestInFlight(t *testing.T) {
	ad, conn, timers := newWatchedAdapter(t, 2)
	ctx := context.Background()
	uri := writeTrackedDoc(t, "clean.ts", "export const x = 1\n")
	release, err := base.TrackerOf(ad).Hold(ctx, uri)
	if err != nil {
		t.Fatal(err)
	}

	timers.Fire()

	if got := closedURIs(t, conn); len(got) != 0 {
		t.Fatalf("didClose = %v with a request in flight on the document", got)
	}
	if got := timers.Armed(); got != 1 {
		t.Fatalf("%d timers running, want the watch to look again", got)
	}
	release()
	timers.Fire()
	if got := closedURIs(t, conn); len(got) != 1 {
		t.Fatalf("didClose sent %d times once the request was over, want the re-sync", len(got))
	}
}

// TestPublishWatch_AWaitedRequestDoesNotUseUpAResync: a document looked at while a
// request was in flight is re-synced Max times afterwards, not Max-1.
func TestPublishWatch_AWaitedRequestDoesNotUseUpAResync(t *testing.T) {
	ad, conn, timers := newWatchedAdapter(t, 1)
	ctx := context.Background()
	uri := writeTrackedDoc(t, "clean.ts", "export const x = 1\n")
	release, err := base.TrackerOf(ad).Hold(ctx, uri)
	if err != nil {
		t.Fatal(err)
	}
	timers.Fire() // busy
	timers.Fire() // busy again
	release()

	timers.Fire()

	if got := len(closedURIs(t, conn)); got != 1 {
		t.Fatalf("didClose sent %d times, want the one re-sync Max allows", got)
	}
}

// TestPublishWatch_AnOpenAfterAWaitedRequestStartsTheCountAgain: the count a re-sync
// would have carried is not left for the next open of the document to find.
func TestPublishWatch_AnOpenAfterAWaitedRequestStartsTheCountAgain(t *testing.T) {
	ad, conn, timers := newWatchedAdapter(t, 1)
	ctx := context.Background()
	uri := writeTrackedDoc(t, "clean.ts", "export const x = 1\n")
	if err := ad.DidOpen(ctx, openParams(uri, "x")); err != nil {
		t.Fatal(err)
	}
	release, err := base.TrackerOf(ad).Hold(ctx, uri)
	if err != nil {
		t.Fatal(err)
	}
	timers.Fire() // a request is in flight: nothing is re-synced
	release()
	if err := ad.DidClose(ctx, closeParams(uri)); err != nil {
		t.Fatal(err)
	}
	if err := ad.DidOpen(ctx, openParams(uri, "x")); err != nil {
		t.Fatal(err)
	}
	before := len(closedURIs(t, conn))

	timers.Fire()

	if got := len(closedURIs(t, conn)); got != before+1 {
		t.Fatalf("didClose sent %d times, want %d: a document opened afresh is watched afresh", got, before+1)
	}
}

// TestPublishWatch_ATimerThatRunsAsItIsReplacedDoesNothing: stopping a timer does not
// recall one that has begun, so the one that was replaced must find it is no longer
// the document's.
func TestPublishWatch_ATimerThatRunsAsItIsReplacedDoesNothing(t *testing.T) {
	ad, conn, timers := newWatchedAdapter(t, 2)
	ctx := context.Background()
	uri := writeTrackedDoc(t, "clean.ts", "export const x = 1\n")
	if err := ad.DidOpen(ctx, openParams(uri, "x")); err != nil {
		t.Fatal(err)
	}
	if err := ad.DidClose(ctx, closeParams(uri)); err != nil {
		t.Fatal(err)
	}
	if err := ad.DidOpen(ctx, openParams(uri, "x")); err != nil {
		t.Fatal(err)
	}

	if got := timers.FireStopped(); got != 1 {
		t.Fatalf("%d timers had been stopped, want the one the close ended", got)
	}
	if got := closedURIs(t, conn); len(got) != 1 {
		t.Fatalf("didClose = %v, want only the caller's: a timer that is not the document's current one re-synced it", got)
	}
	timers.Fire()
	if got := closedURIs(t, conn); len(got) != 2 {
		t.Fatalf("didClose sent %d times, want the caller's and the one re-sync of the current timer", len(got))
	}
}

func TestPublishWatch_AFileThatCannotBeReadIsLeftAlone(t *testing.T) {
	ad, conn, timers := newWatchedAdapter(t, 2)
	uri := writeTrackedDoc(t, "clean.ts", "export const x = 1\n")
	if err := ad.DidOpen(context.Background(), openParams(uri, "x")); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(paths.URIToPath(uri)); err != nil {
		t.Fatal(err)
	}

	timers.Fire()

	if got := closedURIs(t, conn); len(got) != 0 {
		t.Fatalf("didClose = %v for a file that is gone: the re-sync must not close what it cannot open again", got)
	}
	if got := timers.Armed(); got != 0 {
		t.Fatalf("%d timers running for a file that cannot be read, want none", got)
	}
}

// TestPublishWatch_ADocumentTheAdapterOpenedItselfStaysItsOwn: a re-synced copy is
// still one the tracker opened for a query, so a change on disk the watcher did not
// report is still noticed, and the document still counts toward the bound.
func TestPublishWatch_ADocumentTheAdapterOpenedItselfStaysItsOwn(t *testing.T) {
	ad, conn, timers := newWatchedAdapter(t, 2)
	ctx := context.Background()
	uri := writeTrackedDoc(t, "clean.ts", "export const x = 1\n")
	release, err := base.TrackerOf(ad).Hold(ctx, uri)
	if err != nil {
		t.Fatal(err)
	}
	release()
	timers.Fire()
	if got := len(openedDocs(t, conn)); got != 2 {
		t.Fatalf("didOpen sent %d times, want the open and the re-sync's", got)
	}

	if err := os.WriteFile(paths.URIToPath(uri), []byte("export const x = 12345\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	holdAndRelease(t, base.TrackerOf(ad), uri)

	if got := openedDocs(t, conn); len(got) != 3 || got[2].Text != "export const x = 12345\n" {
		t.Fatalf("didOpen = %#v, want the changed file opened again", got)
	}
}

// TestPublishWatch_ADocumentACallerHoldsIsNotOneTheAdapterOwns is the other side: a
// holder's document is not entered in the bound by a re-sync.
func TestPublishWatch_ADocumentACallerHoldsIsNotOneTheAdapterOwns(t *testing.T) {
	ad, conn, timers := newWatchedAdapter(t, 2)
	ctx := context.Background()
	uri := writeTrackedDoc(t, "clean.ts", "export const x = 1\n")
	if err := ad.DidOpen(ctx, openParams(uri, "x")); err != nil {
		t.Fatal(err)
	}
	timers.Fire()
	if err := os.WriteFile(paths.URIToPath(uri), []byte("export const x = 12345\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	holdAndRelease(t, base.TrackerOf(ad), uri)

	if got := len(openedDocs(t, conn)); got != 2 {
		t.Fatalf("didOpen sent %d times, want the holder's and the re-sync's: a change under a holder is the holder's", got)
	}
}

func TestPublishWatch_ACopyThatIsNotOpenIsNotResynced(t *testing.T) {
	ad, conn, timers := newWatchedAdapter(t, 2)
	ctx := context.Background()
	uri := writeTrackedDoc(t, "clean.ts", "export const x = 1\n")
	if err := ad.DidOpen(ctx, openParams(uri, "x")); err != nil {
		t.Fatal(err)
	}
	// A change on disk closes the copy without telling the watch anything but the close.
	base.TrackerOf(ad).Refresh(ctx, []protocol.FileEvent{{URI: uri, Type: protocol.FileChanged}})

	timers.Fire()

	if got := len(openedDocs(t, conn)); got != 1 {
		t.Fatalf("didOpen sent %d times, want the one: nothing is open to re-sync", got)
	}
}

// TestPublishWatch_ADocumentThatClosedBeforeTheTimerRanIsNotOpenedAgain: a caller's close
// can land between the timer finding the document watched and the re-sync taking the
// tracker's lock, and the re-sync must not bring back a document that was just closed.
func TestPublishWatch_ADocumentThatClosedBeforeTheTimerRanIsNotOpenedAgain(t *testing.T) {
	ad, conn, _ := newWatchedAdapter(t, 2)
	ctx := context.Background()
	uri := writeTrackedDoc(t, "clean.ts", "export const x = 1\n")
	if err := ad.DidOpen(ctx, openParams(uri, "x")); err != nil {
		t.Fatal(err)
	}
	if err := ad.DidClose(ctx, closeParams(uri)); err != nil {
		t.Fatal(err)
	}
	opened, closed := len(openedDocs(t, conn)), len(closedURIs(t, conn))

	if base.Resync(ctx, base.TrackerOf(ad), uri) {
		t.Fatal("a document that is not open was re-synced")
	}

	if got := len(openedDocs(t, conn)); got != opened {
		t.Fatalf("didOpen sent %d times, want %d: the document was brought back", got, opened)
	}
	if got := len(closedURIs(t, conn)); got != closed {
		t.Fatalf("didClose sent %d times, want %d", got, closed)
	}
}

func TestPublishWatch_ADisabledWatchStartsNothing(t *testing.T) {
	for _, cfg := range []base.PublishWatch{{}, {After: watchAfter}, {Max: 2}} {
		conn := &stubCaller{}
		timers := &base.ManualTimers{}
		ad := base.NewLazyAdapter(conn, "stubls", nil, base.WithManualPublishWatch(cfg, timers))
		uri := writeTrackedDoc(t, "clean.ts", "export const x = 1\n")
		if err := ad.DidOpen(context.Background(), openParams(uri, "x")); err != nil {
			t.Fatal(err)
		}
		if got := timers.Armed(); got != 0 {
			t.Fatalf("%+v: %d timers running, want a watch that does nothing", cfg, got)
		}
	}
}
