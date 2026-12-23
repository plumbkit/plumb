package cache_test

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/plumbkit/plumb/internal/lsp/protocol"
)

// A server that analyses only open documents (pyright, by default) answers the
// close it is sent with an empty publish: nothing is open, so it reports nothing.
// That empty list is not an analysis of the file, and recording it as one is what
// made the diagnostics tool say "file is tracked and clean" for a file with an
// error in it. The tests below pin the Invalidator's handling of that sequence:
// plumb tells it about each open and close it sends, and the first empty publish
// after a close is the close's own answer.

const docURI = "file:///p/m.py"

var docError = []protocol.Diagnostic{diag(1, protocol.SevError, nil, "pyright", "not assignable")}

func TestInvalidator_DocumentClosed_ForgetsTheDocument(t *testing.T) {
	inv := newInv(t)
	pushDiagnostics(inv, docURI, docError)
	if !inv.Tracked(docURI) {
		t.Fatal("precondition: a published document is tracked")
	}

	inv.DocumentClosed(docURI)

	if inv.Tracked(docURI) {
		t.Error("Tracked after DocumentClosed = true, want false: a closed document's answer is not known")
	}
	if got := inv.Diagnostics(docURI); got != nil {
		t.Errorf("Diagnostics after DocumentClosed = %v, want nil", got)
	}
	if _, ok := inv.AllDiagnostics()[docURI]; ok {
		t.Error("AllDiagnostics still lists the closed document")
	}
}

func TestInvalidator_EmptyPublishAfterClose_IsNotAnAnalysis(t *testing.T) {
	inv := newInv(t)
	pushDiagnostics(inv, docURI, docError)
	inv.DocumentClosed(docURI)

	pushDiagnostics(inv, docURI, nil) // the server clearing the document it just lost

	if inv.Tracked(docURI) {
		t.Fatal("Tracked after the empty publish that answers a close = true: " +
			"the file would be reported as analysed and clean")
	}
}

func TestInvalidator_NonEmptyPublishAfterClose_IsRecorded(t *testing.T) {
	// gopls republishes real diagnostics for a file it no longer has open.
	inv := newInv(t)
	pushDiagnostics(inv, docURI, docError)
	inv.DocumentClosed(docURI)

	pushDiagnostics(inv, docURI, docError)

	if got := inv.Diagnostics(docURI); len(got) != 1 {
		t.Fatalf("Diagnostics after a real republish = %v, want the one error", got)
	}
	if !inv.Tracked(docURI) {
		t.Fatal("Tracked after a real republish = false, want true")
	}
}

func TestInvalidator_OnlyTheFirstEmptyPublishAnswersTheClose(t *testing.T) {
	// After the close's own answer, an empty publish is an analysis again: gopls
	// re-checks a file it has not got open when a watched file changes.
	inv := newInv(t)
	inv.DocumentClosed(docURI)

	pushDiagnostics(inv, docURI, nil)
	if inv.Tracked(docURI) {
		t.Fatal("the close's own answer was recorded")
	}
	pushDiagnostics(inv, docURI, nil)

	if !inv.Tracked(docURI) {
		t.Fatal("a second empty publish was swallowed too: a server's later clean analysis would never be believed")
	}
}

func TestInvalidator_RealPublishAheadOfTheCloseAnswer_DoesNotDisarmTheGuard(t *testing.T) {
	// A publish from the open's own analysis can cross the close on the wire and
	// land first. It is recorded, but it is not the answer to the close, so the
	// clearing that follows must still be recognised — and must take the stale
	// findings with it rather than leave them standing as the document's state.
	inv := newInv(t)
	inv.DocumentClosed(docURI)

	pushDiagnostics(inv, docURI, docError)
	if !inv.Tracked(docURI) {
		t.Fatal("a publish with findings after a close was not recorded")
	}
	pushDiagnostics(inv, docURI, nil) // the close's answer

	if inv.Tracked(docURI) {
		t.Fatal("Tracked after the close's answer = true, want false: neither the clearing nor the " +
			"findings it cleared are an analysis of the file")
	}
	if got := inv.Diagnostics(docURI); got != nil {
		t.Fatalf("Diagnostics after the close's answer = %v, want nil", got)
	}
}

func TestInvalidator_AnAnalysisAfterTheCloseWasAnswered_IsRecorded(t *testing.T) {
	// Once the server has answered the close, plumb opening the document again
	// must let the open's own empty publish count: it is the server's analysis of
	// the document, and the verification waits for it.
	inv := newInv(t)
	inv.DocumentClosed(docURI)
	pushDiagnostics(inv, docURI, nil) // the close's answer
	inv.DocumentOpened(docURI)

	pushDiagnostics(inv, docURI, nil)

	if !inv.Tracked(docURI) {
		t.Fatal("an empty publish after the close was answered and the document reopened was discarded")
	}
}

func TestInvalidator_DocumentOpened_KeepsWhatTheServerAlreadySaid(t *testing.T) {
	// find_references opens a document the server may already have reported on
	// (gopls analyses closed files); that report stays good.
	inv := newInv(t)
	pushDiagnostics(inv, docURI, docError)

	inv.DocumentOpened(docURI)

	if got := inv.Diagnostics(docURI); len(got) != 1 {
		t.Fatalf("Diagnostics after DocumentOpened = %v, want the existing error kept", got)
	}
}

func TestInvalidator_DocumentClosed_LeavesThePullSnapshotAlone(t *testing.T) {
	// A pull answers a request plumb made: the close of a document does not
	// withdraw it.
	inv := newInv(t)
	inv.RecordPullFull(docURI, "r1", docError)

	inv.DocumentClosed(docURI)

	if !inv.Tracked(docURI) {
		t.Fatal("Tracked = false after a close, want true: the pull snapshot is untouched")
	}
	if got := inv.Diagnostics(docURI); len(got) != 1 {
		t.Fatalf("Diagnostics = %v, want the pulled error", got)
	}
}

func TestInvalidator_SwallowedPublish_StillWakesWaitNext(t *testing.T) {
	// The post-write path waits for the next publish of any kind; a close's answer
	// arriving first must not leave it waiting out its window.
	synctest.Test(t, func(t *testing.T) {
		inv := newInv(t)
		inv.DocumentClosed(docURI)

		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		done := make(chan error, 1)
		go func() {
			_, err := inv.WaitNextDiagnostics(ctx, docURI)
			done <- err
		}()
		synctest.Wait() // the waiter has subscribed
		pushDiagnostics(inv, docURI, nil)

		if err := <-done; err != nil {
			t.Fatalf("WaitNextDiagnostics = %v, want it woken by the publish", err)
		}
	})
}

func TestInvalidator_SwallowedPublish_DoesNotReleaseWaitDiagnostics(t *testing.T) {
	// WaitDiagnostics returns a document's analysis. The close's answer is not
	// one, so it must keep waiting for the real thing.
	synctest.Test(t, func(t *testing.T) {
		inv := newInv(t)
		inv.DocumentClosed(docURI)

		type result struct {
			diags []protocol.Diagnostic
			err   error
		}
		done := make(chan result, 1)
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		go func() {
			diags, err := inv.WaitDiagnostics(ctx, docURI)
			done <- result{diags, err}
		}()
		synctest.Wait()                   // the waiter has subscribed
		pushDiagnostics(inv, docURI, nil) // the close's answer: swallowed
		time.Sleep(time.Second)           // far past the quiet period an answer recorded as an analysis would be held for
		select {
		case r := <-done:
			t.Fatalf("WaitDiagnostics returned (%v, %v) on the close's answer; it must keep waiting", r.diags, r.err)
		default:
		}

		pushDiagnostics(inv, docURI, docError) // the real analysis
		r := <-done
		if r.err != nil || len(r.diags) != 1 {
			t.Fatalf("WaitDiagnostics = (%v, %v), want the real analysis", r.diags, r.err)
		}
	})
}
