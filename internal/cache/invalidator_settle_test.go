package cache_test

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/plumbkit/plumb/internal/cache"
	"github.com/plumbkit/plumb/internal/lsp/protocol"
)

// The tests below are about when an empty report is believed. gopls publishes a
// document's diagnostics in stages, and the first is an empty list carrying the
// document's version, so a caller that took the first empty report as the answer
// reported a file with errors in it as clean. And a server that never answers a close
// (sourcekit-lsp), or answers it with nothing that tells it from an analysis (zls),
// leaves a reopened document's empty publish ambiguous: it is held back, not dropped.
//
// The tests whose outcome turns on elapsed time run in a synctest bubble. Its clock
// moves only when every goroutine in it is blocked, so a sleep lasts exactly as long as
// it says however loaded the machine is, and the waits can be compared exactly. On the
// real clock a sleep that overran the quiet period let the report settle too early, and
// the test failed for it.

const waitTimedOut = "timed out"

// waitFor runs WaitDiagnostics on docURI with a deadline and describes what came
// back, so a test reads the outcome in one comparison.
func waitFor(t *testing.T, inv *cache.Invalidator, within time.Duration) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), within)
	defer cancel()
	got, err := inv.WaitDiagnostics(ctx, docURI)
	if err != nil {
		return waitTimedOut
	}
	return fmt.Sprintf("%d diagnostics", len(got))
}

func TestInvalidator_Wait_AReportWithDiagnosticsIsGivenAtOnce(t *testing.T) {
	inv := newInv(t).WithSettling(time.Second, time.Second)
	pushDiagnostics(inv, docURI, docError)

	if got := waitFor(t, inv, 100*time.Millisecond); got != "1 diagnostics" {
		t.Fatalf("WaitDiagnostics = %s, want the error at once: a server that has found a problem has found one", got)
	}
}

func TestInvalidator_Wait_AnEmptyReportIsBelievedOnceTheServerIsQuiet(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const quiet = 80 * time.Millisecond
		inv := newInv(t).WithSettling(quiet, time.Second)
		pushDiagnostics(inv, docURI, nil)
		pushed := time.Now()

		if got := waitFor(t, inv, 20*time.Millisecond); got != waitTimedOut {
			t.Fatalf("WaitDiagnostics = %s straight after an empty report, want it held back until the server is quiet", got)
		}
		if got := waitFor(t, inv, 2*time.Second); got != "0 diagnostics" {
			t.Fatalf("WaitDiagnostics = %s once the server stayed quiet, want the clean verdict", got)
		}
		if took := time.Since(pushed); took != quiet {
			t.Fatalf("an empty report was believed %v after it was published, want the quiet period %v", took, quiet)
		}
	})
}

func TestInvalidator_Wait_AStagedPublishReportsTheFinalErrors(t *testing.T) {
	// gopls: a versioned empty list (the syntax pass), then the type errors, both for
	// the version just opened. A caller arriving between the two must get the errors,
	// however many call at once.
	synctest.Test(t, func(t *testing.T) {
		for round := range 10 {
			inv := newInv(t).WithSettling(150*time.Millisecond, time.Second)
			pushVersioned(t, inv, docURI, nil) // the partial

			var wg sync.WaitGroup
			results := make([]string, 4)
			for i := range results {
				wg.Add(1)
				go func() {
					defer wg.Done()
					results[i] = waitFor(t, inv, 3*time.Second)
				}()
			}
			time.Sleep(5 * time.Millisecond)        // every caller is now waiting
			pushVersioned(t, inv, docURI, docError) // the final
			wg.Wait()

			for i, got := range results {
				if got != "1 diagnostics" {
					t.Fatalf("round %d, caller %d: WaitDiagnostics = %s, want the error that followed the partial publish", round, i, got)
				}
			}
		}
	})
}

func TestInvalidator_Wait_ASecondCallerSharingTheOpenIsNotLeftWaiting(t *testing.T) {
	// Two calls share one open, so one analysis answers both. The first's answer must
	// leave the snapshot standing for the second.
	inv := newInv(t).WithSettling(20*time.Millisecond, time.Second)
	pushVersioned(t, inv, docURI, docError)

	for caller := 1; caller <= 2; caller++ {
		if got := waitFor(t, inv, time.Second); got != "1 diagnostics" {
			t.Fatalf("caller %d: WaitDiagnostics = %s, want the error", caller, got)
		}
	}
}

func TestInvalidator_Wait_ARepublishRestartsTheQuietPeriod(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const (
			quiet = 100 * time.Millisecond
			gap   = 60 * time.Millisecond // shorter than quiet: the first report is still held back
		)
		inv := newInv(t).WithSettling(quiet, time.Second)
		pushDiagnostics(inv, docURI, nil)

		done := make(chan string, 1)
		go func() { done <- waitFor(t, inv, 3*time.Second) }()
		time.Sleep(gap)
		select {
		case got := <-done:
			t.Fatalf("WaitDiagnostics = %s within %v of the first publish: no quiet period was left to restart", got, gap)
		default:
		}
		pushDiagnostics(inv, docURI, nil) // still talking: the quiet period starts again
		republished := time.Now()

		if got := <-done; got != "0 diagnostics" {
			t.Fatalf("WaitDiagnostics = %s, want the clean verdict once the server fell quiet", got)
		}
		if took := time.Since(republished); took != quiet {
			t.Fatalf("believed %v after the last publish, want the full quiet period %v", took, quiet)
		}
	})
}

func TestInvalidator_Wait_SettlingCanBeSwitchedOff(t *testing.T) {
	inv := newInv(t).WithSettling(0, 0)
	pushDiagnostics(inv, docURI, nil)

	if got := waitFor(t, inv, 50*time.Millisecond); got != "0 diagnostics" {
		t.Fatalf("WaitDiagnostics = %s with settling off, want the empty report at once", got)
	}
}

func TestInvalidator_Wait_APullReportIsNotHeldBack(t *testing.T) {
	// A pull report answers a request plumb made, in one piece: there is no later
	// stage to wait for.
	inv := newInv(t).WithSettling(time.Second, time.Second)
	inv.RecordPullFull(docURI, "r1", nil)

	if got := waitFor(t, inv, 100*time.Millisecond); got != "0 diagnostics" {
		t.Fatalf("WaitDiagnostics = %s for an empty pull report, want it at once", got)
	}
}

func TestInvalidator_Wait_AnUnansweredCloseDoesNotCostATimeout(t *testing.T) {
	// sourcekit-lsp never versions and never answers a close, so a reopened clean
	// document's only publish may be the close's answer. It is held back for the
	// ambiguity window and then believed: a short wait, never the caller's timeout.
	synctest.Test(t, func(t *testing.T) {
		const ambiguity = 120 * time.Millisecond
		inv := reopenedBeforeTheAnswer(t).WithSettling(time.Millisecond, ambiguity)
		pushDiagnostics(inv, docURI, nil)
		pushed := time.Now()

		if got := waitFor(t, inv, 2*time.Second); got != "0 diagnostics" {
			t.Fatalf("WaitDiagnostics = %s, want the clean verdict after the ambiguity window", got)
		}
		if took := time.Since(pushed); took != ambiguity {
			t.Fatalf("an empty publish that may be a close's answer was believed %v after it arrived, want %v", took, ambiguity)
		}
	})
}

func TestInvalidator_Wait_AnAnalysisAfterTheAnswerIsBelievedWithoutTheAmbiguityWindow(t *testing.T) {
	// zls: the answer, then the analysis of a clean file, a few milliseconds apart.
	// The second publish says the server is still working on the document, and says
	// nothing is owed any more: the quiet period applies, not the ambiguity window.
	synctest.Test(t, func(t *testing.T) {
		const quiet = 30 * time.Millisecond
		inv := reopenedBeforeTheAnswer(t).WithSettling(quiet, 5*time.Second)
		pushDiagnostics(inv, docURI, nil) // the close's answer
		pushDiagnostics(inv, docURI, nil) // the analysis

		start := time.Now()
		if got := waitFor(t, inv, 10*time.Second); got != "0 diagnostics" {
			t.Fatalf("WaitDiagnostics = %s, want the clean verdict", got)
		}
		if took := time.Since(start); took != quiet {
			t.Fatalf("the clean verdict took %v, want the quiet period %v and not the ambiguity window", took, quiet)
		}
	})
}

func TestInvalidator_ResetDocuments_ForgetsTheClosesTheOldServerOwed(t *testing.T) {
	inv := newInv(t)
	inv.DocumentClosed(docURI)
	inv.DocumentClosed("file:///p/other.py")
	inv.DocumentOpened(docURI)
	pushDiagnostics(inv, docURI, nil) // ambiguous: recorded, held back

	inv.ResetDocuments()

	if closes, ambiguous := inv.GuardsHeld(); closes != 0 || ambiguous != 0 {
		t.Fatalf("after ResetDocuments the Invalidator holds %d close guards and %d ambiguous reports, want none", closes, ambiguous)
	}
	inv.DocumentClosed(docURI)
	inv.ResetDocuments()
	pushDiagnostics(inv, docURI, nil) // the restarted server's own first publish
	if !inv.Tracked(docURI) {
		t.Fatal("a restarted server's first publish was swallowed as the answer to a close it was never sent")
	}
}

func TestInvalidator_Handle_AppliesTheAdaptersDocumentEvents(t *testing.T) {
	event := func(method, uri string) (string, json.RawMessage) {
		raw, err := json.Marshal(protocol.DocumentEventParams{URI: uri})
		if err != nil {
			t.Fatal(err)
		}
		return method, raw
	}
	inv := newInv(t)
	pushDiagnostics(inv, docURI, docError)

	inv.Handle(event(protocol.MethodPlumbDocumentClosed, docURI))
	if inv.Tracked(docURI) {
		t.Fatal("a documentClosed event left the document tracked")
	}
	pushDiagnostics(inv, docURI, nil) // the close's answer
	if inv.Tracked(docURI) {
		t.Fatal("the answer to a close announced as an event was recorded as an analysis")
	}

	// Garbage is ignored, not applied and not mistaken for a publish.
	inv.Handle(protocol.MethodPlumbDocumentClosed, json.RawMessage(`{`))
	inv.Handle(event(protocol.MethodPlumbDocumentClosed, ""))
	pushDiagnostics(inv, docURI, docError)
	inv.Handle(protocol.MethodPlumbDocumentClosed, json.RawMessage(`{`))
	inv.Handle(event(protocol.MethodPlumbDocumentOpened, ""))
	if !inv.Tracked(docURI) {
		t.Fatal("a malformed document event changed what the cache knows")
	}
}

func TestInvalidator_Closes_AreBoundedByAge(t *testing.T) {
	// A server that never answers a close leaves its guard armed; the entries must
	// not pile up for every document ever closed.
	inv := newInv(t)
	now, advance := steppingClock()
	inv.SetClock(now)
	for i := range 5 {
		inv.DocumentClosed(fmt.Sprintf("file:///p/f%d.py", i))
	}
	advance(cache.CloseGuardTTL / 2)
	inv.DocumentClosed("file:///p/half.py")
	if closes, _ := inv.GuardsHeld(); closes != 6 {
		t.Fatalf("holds %d close guards inside the TTL, want all 6", closes)
	}

	advance(cache.CloseGuardTTL/2 + time.Minute)
	inv.DocumentOpened("file:///p/later.py") // an open sweeps too

	if closes, _ := inv.GuardsHeld(); closes != 1 {
		t.Fatalf("holds %d close guards past the TTL, want only the one younger than it", closes)
	}
	pushDiagnostics(inv, "file:///p/f0.py", nil)
	if !inv.Tracked("file:///p/f0.py") {
		t.Error("an empty publish was swallowed for a close older than the TTL")
	}
}

func TestInvalidator_AmbiguousReports_AreBoundedByAge(t *testing.T) {
	inv := newInv(t)
	now, advance := steppingClock()
	inv.SetClock(now)
	for i := range 3 {
		uri := fmt.Sprintf("file:///p/g%d.py", i)
		inv.DocumentClosed(uri)
		inv.DocumentOpened(uri)
		pushDiagnostics(inv, uri, nil) // recorded, held back
	}
	if _, ambiguous := inv.GuardsHeld(); ambiguous != 3 {
		t.Fatalf("holds %d ambiguous reports, want 3", ambiguous)
	}

	advance(cache.CloseGuardTTL + time.Minute)
	inv.DocumentClosed("file:///p/new.py")

	if _, ambiguous := inv.GuardsHeld(); ambiguous != 0 {
		t.Fatalf("holds %d ambiguous reports past the TTL, want none", ambiguous)
	}
}

func TestInvalidator_Settled_AnUntrackedDocumentIsNotWaitedFor(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		inv := newInv(t)
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		start := time.Now()
		diags, ok := inv.SettledDiagnostics(ctx, docURI)

		if ok || diags != nil {
			t.Fatalf("SettledDiagnostics = (%v, %v) for a document nothing has reported on, want (nil, false)", diags, ok)
		}
		if took := time.Since(start); took != 0 {
			t.Fatalf("took %v: an untracked document was waited for, as WaitDiagnostics does", took)
		}
	})
}

func TestInvalidator_Settled_AClosedDocumentEndsTheWait(t *testing.T) {
	// A call that holds an empty snapshot waits for it to settle; another call's close
	// lands meanwhile and drops the snapshot. What the first call holds is no longer
	// an answer, and it must hear so rather than wait for an analysis nobody asked for.
	synctest.Test(t, func(t *testing.T) {
		const quiet = 150 * time.Millisecond
		inv := newInv(t).WithSettling(quiet, time.Second)
		pushVersioned(t, inv, docURI, nil)

		go func() {
			time.Sleep(20 * time.Millisecond)
			inv.DocumentClosed(docURI)
		}()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		start := time.Now()
		_, ok := inv.SettledDiagnostics(ctx, docURI)

		if ok {
			t.Fatal("SettledDiagnostics reported a snapshot that a close had dropped")
		}
		if took := time.Since(start); took > quiet {
			t.Fatalf("took %v to notice the close, want no more than the quiet period %v", took, quiet)
		}
	})
}

func TestInvalidator_Settled_ReportsWhatTheServerFinallySaid(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		inv := newInv(t).WithSettling(100*time.Millisecond, time.Second)
		pushVersioned(t, inv, docURI, nil)
		go func() {
			time.Sleep(5 * time.Millisecond)
			pushVersioned(t, inv, docURI, docError)
		}()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		diags, ok := inv.SettledDiagnostics(ctx, docURI)

		if !ok || len(diags) != 1 {
			t.Fatalf("SettledDiagnostics = (%v, %v), want the error that followed the empty publish", diags, ok)
		}
	})
}

func TestInvalidator_Settled_GivesUpWhenTheContextEnds(t *testing.T) {
	inv := newInv(t).WithSettling(time.Hour, time.Hour)
	pushDiagnostics(inv, docURI, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()

	if _, ok := inv.SettledDiagnostics(ctx, docURI); ok {
		t.Fatal("SettledDiagnostics reported an unsettled empty report as an answer once its context ended")
	}
}

// The production defaults, which every other test here overrides with WithSettling.
// Setting either to zero passed every suite: nothing built an Invalidator the way
// production does and asked what it would wait.

func TestInvalidator_Defaults_AnEmptyReportIsHeldBackForTheProductionQuietPeriod(t *testing.T) {
	if cache.SettleQuiet != 200*time.Millisecond {
		t.Fatalf("the quiet period is %v, want the 200 ms the changelog and the docs quote: gopls stages its publishes within milliseconds of each other", cache.SettleQuiet)
	}
	inv := newInv(t) // no WithSettling: the defaults NewInvalidator applies
	now, advance := steppingClock()
	inv.SetClock(now)
	pushDiagnostics(inv, docURI, nil)

	if got := inv.QuietWait(docURI); got != cache.SettleQuiet {
		t.Fatalf("a default Invalidator holds an empty report back for %v, want %v", got, cache.SettleQuiet)
	}
	advance(cache.SettleQuiet / 2)
	if got := inv.QuietWait(docURI); got != cache.SettleQuiet/2 {
		t.Fatalf("half the quiet period on, it still holds the report back for %v, want %v", got, cache.SettleQuiet/2)
	}
	advance(cache.SettleQuiet / 2)
	if got := inv.QuietWait(docURI); got != 0 {
		t.Fatalf("after the quiet period it still holds the report back for %v, want the verdict given", got)
	}
}

func TestInvalidator_Defaults_AnAmbiguousReportIsHeldBackForTheCloseReplyWindow(t *testing.T) {
	inv := newInv(t)
	now, advance := steppingClock()
	inv.SetClock(now)
	inv.DocumentClosed(docURI)
	inv.DocumentOpened(docURI)
	pushDiagnostics(inv, docURI, nil) // the close's answer, or the reopened document's analysis

	if got := inv.QuietWait(docURI); got != cache.CloseReplyWindow {
		t.Fatalf("a default Invalidator holds an ambiguous report back for %v, want %v", got, cache.CloseReplyWindow)
	}
	advance(cache.CloseReplyWindow)
	if got := inv.QuietWait(docURI); got != 0 {
		t.Fatalf("after the window it still holds the report back for %v", got)
	}
}

func TestInvalidator_PublishTimes_AreBoundedByAge(t *testing.T) {
	// gopls publishes for every file it analyses, opened or not: a time for each,
	// kept for the life of the process, is a leak that grows with the workspace.
	inv := newInv(t)
	now, advance := steppingClock()
	inv.SetClock(now)
	for i := range 5 {
		pushDiagnostics(inv, fmt.Sprintf("file:///p/p%d.py", i), nil)
	}
	advance(cache.CloseGuardTTL / 2)
	pushDiagnostics(inv, "file:///p/half.py", nil)
	if got := inv.PushesHeld(); got != 6 {
		t.Fatalf("holds %d publish times inside the TTL, want all 6", got)
	}

	advance(cache.CloseGuardTTL/2 + time.Minute)
	inv.DocumentOpened("file:///p/new.py") // an open sweeps; so does a close

	if got := inv.PushesHeld(); got != 1 {
		t.Fatalf("holds %d publish times past the TTL, want only the one younger than it", got)
	}
	if got := inv.QuietWait("file:///p/p0.py"); got != 0 {
		t.Fatalf("a document quiet for longer than the TTL is held back for %v, want its report believed at once", got)
	}
}

func TestInvalidator_ResetDocuments_ForgetsThePublishTimes(t *testing.T) {
	inv := newInv(t)
	pushDiagnostics(inv, docURI, nil)

	inv.ResetDocuments()

	if got := inv.PushesHeld(); got != 0 {
		t.Fatalf("holds %d publish times after the server restarted, want none: the new process has published nothing", got)
	}
}
