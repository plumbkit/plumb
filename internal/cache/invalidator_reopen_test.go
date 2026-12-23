package cache_test

import (
	"encoding/json"
	"testing"
	"testing/synctest"
	"time"

	"github.com/plumbkit/plumb/internal/cache"
	"github.com/plumbkit/plumb/internal/lsp/protocol"
)

// The tests below are about a document plumb reopens before the server has answered
// the close that preceded it. Two tool calls on one file, one straight after the
// other, do exactly that, and the server's answer to the first call's close then
// arrives alongside the analysis the second call's open provoked. Taking the answer
// for the analysis reports a file with an error in it as clean.

// pushVersioned delivers a publish carrying a document version, as a server sets on
// the analysis of a document it holds open.
func pushVersioned(t *testing.T, inv *cache.Invalidator, uri string, diags []protocol.Diagnostic) {
	t.Helper()
	version := int32(1)
	params, err := json.Marshal(protocol.PublishDiagnosticsParams{URI: uri, Diagnostics: diags, Version: &version})
	if err != nil {
		t.Fatal(err)
	}
	inv.Handle(protocol.MethodPublishDiagnostics, params)
}

// reopenedBeforeTheAnswer is the zero-gap sequence: closed, then opened again, with
// the close not yet answered.
func reopenedBeforeTheAnswer(t *testing.T) *cache.Invalidator {
	t.Helper()
	inv := newInv(t)
	inv.DocumentClosed(docURI)
	inv.DocumentOpened(docURI)
	return inv
}

func TestInvalidator_Reopened_AVersionlessEmptyPublishIsStillTheClosesAnswer(t *testing.T) {
	// pyright: the open's analysis carries the document version and the answer to a
	// close does not, and the answer is the first to arrive. Once a server has shown
	// it versions (here, on another file), the missing version is what says so.
	inv := reopenedBeforeTheAnswer(t)
	pushVersioned(t, inv, "file:///p/other.py", nil)

	pushDiagnostics(inv, docURI, nil) // the close's answer
	if inv.Tracked(docURI) {
		t.Fatal("the close's answer was recorded as the reopened document's analysis: " +
			"a file with an error in it would read as clean")
	}

	pushVersioned(t, inv, docURI, docError) // the reopened document's analysis
	if got := inv.Diagnostics(docURI); len(got) != 1 {
		t.Fatalf("Diagnostics = %v, want the reopened document's error", got)
	}
}

func TestInvalidator_Reopened_AVersionedEmptyPublishIsAnAnalysis(t *testing.T) {
	// A clean file: the analysis is an empty publish too, and only its version says
	// it is not the answer to the close.
	inv := reopenedBeforeTheAnswer(t)

	pushVersioned(t, inv, docURI, nil)

	if !inv.Tracked(docURI) {
		t.Fatal("a versioned empty publish was taken for the close's answer: " +
			"a clean file would never be believed clean")
	}
}

func TestInvalidator_Reopened_TheAnswerBehindTheAnalysisKeepsTheAnalysis(t *testing.T) {
	// The analysis can beat the answer. The answer is still consumed, and it must
	// not take down the snapshot of the document that is open again.
	inv := reopenedBeforeTheAnswer(t)
	pushVersioned(t, inv, docURI, docError)

	pushDiagnostics(inv, docURI, nil) // the close's answer, late

	if got := inv.Diagnostics(docURI); len(got) != 1 {
		t.Fatalf("Diagnostics = %v, want the reopened document's error kept", got)
	}
}

func TestInvalidator_Reopened_AnAnswerBehindTheAnalysisKeepsTheAnalysisWithoutVersions(t *testing.T) {
	// zls: the analysis of the reopened document beats the answer to the close before
	// it. Nothing but the findings already in the cache says the empty publish behind
	// them is the answer, and recording it would erase an error the file has.
	inv := reopenedBeforeTheAnswer(t)
	pushDiagnostics(inv, docURI, docError)

	pushDiagnostics(inv, docURI, nil) // the close's answer, late

	if got := inv.Diagnostics(docURI); len(got) != 1 {
		t.Fatalf("Diagnostics = %v, want the analysis kept: the late answer erased it", got)
	}
}

func TestInvalidator_Reopened_AServerThatDoesNotVersionAnswersAheadOfTheAnalysis(t *testing.T) {
	// zls and typescript-language-server publish no versions, and answer a close at
	// once. The first empty publish is the answer and the second the analysis, but
	// nothing in either says which is which: both are recorded, and neither is
	// believed clean while the server may still be about to say more.
	synctest.Test(t, func(t *testing.T) {
		inv := reopenedBeforeTheAnswer(t).WithSettling(time.Millisecond, 150*time.Millisecond)

		pushDiagnostics(inv, docURI, nil) // the close's answer, or the analysis of a clean file
		if !inv.Tracked(docURI) {
			t.Fatal("an empty publish for a reopened document was dropped: a clean file on a server " +
				"that never answers a close (sourcekit-lsp) would be left waiting for ever")
		}
		if got := waitFor(t, inv, 40*time.Millisecond); got != waitTimedOut {
			t.Fatalf("WaitDiagnostics = %s straight after an empty publish that may be a close's answer, "+
				"want it held back", got)
		}

		pushDiagnostics(inv, docURI, docError) // the analysis, when the first was the answer
		if got := inv.Diagnostics(docURI); len(got) != 1 {
			t.Fatalf("Diagnostics = %v, want the analysis that followed the answer", got)
		}
	})
}

func TestInvalidator_Reopened_EachUnansweredCloseSwallowsOneAnswerOnAServerThatVersions(t *testing.T) {
	// Closed, opened, closed, opened: two answers are owed, then the analysis.
	inv := newInv(t)
	pushVersioned(t, inv, "file:///p/other.py", nil) // the server has shown it versions
	for range 2 {
		inv.DocumentClosed(docURI)
		inv.DocumentOpened(docURI)
	}

	pushDiagnostics(inv, docURI, nil)
	pushDiagnostics(inv, docURI, nil)
	if inv.Tracked(docURI) {
		t.Fatal("an answer to one of two closes was recorded as an analysis")
	}
	pushVersioned(t, inv, docURI, nil)

	if !inv.Tracked(docURI) {
		t.Fatal("the analysis after both answers was swallowed")
	}
}

func TestInvalidator_Closed_TheDebtIsExactlyTheClosesSent(t *testing.T) {
	// Every close is owed one answer, however far behind the server is: an answer past
	// a cap was recorded as an analysis, and a file with an error in it read as clean.
	// The debt ends there too, so a server that never answers a close does not have its
	// reports swallowed without end. Until then the document is not tracked, which
	// makes the diagnostics tool verify the file rather than call it clean.
	for _, closes := range []int{1, 4, 5, 50} {
		inv := newInv(t)
		for range closes {
			inv.DocumentOpened(docURI)
			inv.DocumentClosed(docURI)
		}
		for i := range closes {
			pushDiagnostics(inv, docURI, nil)
			if inv.Tracked(docURI) {
				t.Fatalf("%d closes: answer %d was recorded as an analysis", closes, i+1)
			}
		}
		pushDiagnostics(inv, docURI, nil)
		if !inv.Tracked(docURI) {
			t.Fatalf("%d closes: the analysis after the last answer was swallowed", closes)
		}
	}
}

func TestInvalidator_Closed_AnAnalysisThatCrossedTheCloseIsRecordedAndTheAnswerStillSwallowed(t *testing.T) {
	// pyright's analysis can land after the close was sent. It is real, and a
	// versioned publish is never the answer; the answer behind it still clears the
	// snapshot, because the document is closed.
	inv := newInv(t)
	inv.DocumentClosed(docURI)

	pushVersioned(t, inv, docURI, docError)
	if got := inv.Diagnostics(docURI); len(got) != 1 {
		t.Fatalf("Diagnostics = %v, want the analysis that crossed the close recorded", got)
	}
	pushDiagnostics(inv, docURI, nil)

	if inv.Tracked(docURI) {
		t.Fatal("the answer to the close left the closed document tracked")
	}
}

// The next tests step over closeReplyWindow with a clock.

func steppingClock() (now func() time.Time, advance func(time.Duration)) {
	at := time.Unix(1_000_000, 0)
	return func() time.Time { return at }, func(d time.Duration) { at = at.Add(d) }
}

func TestInvalidator_Reopened_ACloseNobodyAnsweredIsForgottenOnAServerWithoutVersions(t *testing.T) {
	// sourcekit-lsp publishes no versions and never answers a close. A reopen a good
	// while after the close must not have its clean analysis taken for an answer, which
	// would hold it back for the ambiguity window as well.
	inv := newInv(t).WithSettling(time.Millisecond, 5*time.Second)
	now, advance := steppingClock()
	inv.SetClock(now)
	inv.DocumentClosed(docURI)
	advance(cache.CloseReplyWindow + time.Second)
	inv.DocumentOpened(docURI)

	pushDiagnostics(inv, docURI, nil)

	advance(10 * time.Millisecond) // past the quiet period; the ambiguity window is far longer
	if got := waitFor(t, inv, 500*time.Millisecond); got != "0 diagnostics" {
		t.Fatalf("WaitDiagnostics = %s for the clean analysis of a document reopened long after a close "+
			"nobody answered, want the clean verdict without the ambiguity window", got)
	}
}

func TestInvalidator_Reopened_AForgottenCloseIsNotOwedAnAnswerWhenTheDocumentIsClosedAgain(t *testing.T) {
	// The close nobody answered is forgotten at the reopen, not carried along: were it
	// still owed, the next close would owe two answers, and the second would swallow
	// the clean analysis of the document once it is opened a third time.
	inv := newInv(t).WithSettling(time.Millisecond, 5*time.Second)
	now, advance := steppingClock()
	inv.SetClock(now)
	inv.DocumentClosed(docURI) // never answered
	advance(cache.CloseReplyWindow + time.Second)
	inv.DocumentOpened(docURI)
	inv.DocumentClosed(docURI)
	pushDiagnostics(inv, docURI, nil) // the one answer owed
	inv.DocumentOpened(docURI)

	pushDiagnostics(inv, docURI, nil) // the analysis of the document, clean

	advance(10 * time.Millisecond) // past the quiet period; the ambiguity window is far longer
	if got := waitFor(t, inv, 500*time.Millisecond); got != "0 diagnostics" {
		t.Fatalf("WaitDiagnostics = %s: the clean analysis of the reopened document was taken for a "+
			"second answer, to a close that was forgotten long ago", got)
	}
}

func TestInvalidator_Reopened_AGuardThatOutlivedTheWindowDoesNotSwallowALaterPublish(t *testing.T) {
	// Reopened inside the window, but the server then says nothing until after it.
	// What it says then is not the answer to a close that old.
	inv := newInv(t).WithSettling(time.Millisecond, 5*time.Second)
	now, advance := steppingClock()
	inv.SetClock(now)
	inv.DocumentClosed(docURI)
	inv.DocumentOpened(docURI)
	advance(cache.CloseReplyWindow + time.Second)

	pushDiagnostics(inv, docURI, nil)

	advance(10 * time.Millisecond) // past the quiet period; the ambiguity window is far longer
	if got := waitFor(t, inv, 500*time.Millisecond); got != "0 diagnostics" {
		t.Fatalf("WaitDiagnostics = %s for a publish long after the window, want it believed: "+
			"it is not the answer to a close that old", got)
	}
}

func TestInvalidator_Reopened_AServerThatVersionsStillAnswersAfterTheWindow(t *testing.T) {
	// A busy pyright can answer a close seconds late. Its analyses carry versions, so
	// the answer is still told apart however long it took, and swallowed.
	inv := newInv(t)
	now, advance := steppingClock()
	inv.SetClock(now)
	pushVersioned(t, inv, "file:///p/other.py", nil) // the server has shown it versions
	inv.DocumentClosed(docURI)
	advance(cache.CloseReplyWindow + time.Second)
	inv.DocumentOpened(docURI)

	pushDiagnostics(inv, docURI, nil) // the close's answer, very late

	if inv.Tracked(docURI) {
		t.Fatal("a late answer to the close was recorded as the reopened document's analysis")
	}
}

func TestInvalidator_Closed_AnAnswerIsSwallowedHoweverLateItIs(t *testing.T) {
	// With the document still closed there is nothing to confuse the answer with, so
	// the window does not apply: a late answer recorded as an analysis would report a
	// file with an error in it as clean.
	inv := newInv(t)
	now, advance := steppingClock()
	inv.SetClock(now)
	pushDiagnostics(inv, docURI, docError)
	inv.DocumentClosed(docURI)
	advance(time.Hour)

	pushDiagnostics(inv, docURI, nil)

	if inv.Tracked(docURI) {
		t.Fatal("a late answer to the close was recorded as an analysis of the closed document")
	}
}
