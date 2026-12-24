package cache_test

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/plumbkit/plumb/internal/cache"
	"github.com/plumbkit/plumb/internal/lsp/protocol"
)

const completeURI = "file:///ws/a.go"

func completeReport(ds ...protocol.Diagnostic) protocol.DocumentDiagnosticReport {
	return protocol.DocumentDiagnosticReport{Kind: protocol.DiagnosticReportFull, ResultID: "r1", Items: ds, Complete: true}
}

func compileErr(msg string) protocol.Diagnostic {
	return diag(1, protocol.SevError, "E1", "compiler", msg)
}

func fileChanged(t *testing.T, inv *cache.Invalidator, uris ...string) {
	t.Helper()
	raw, err := json.Marshal(protocol.FilesChangedParams{URIs: uris})
	if err != nil {
		t.Fatal(err)
	}
	inv.Handle(protocol.MethodPlumbFilesChanged, raw)
}

func touched(inv *cache.Invalidator, uri string) {
	inv.Handle(protocol.MethodPlumbDocumentTouched, json.RawMessage(`{"uri":"`+uri+`"}`))
}

func wantMessages(t *testing.T, inv *cache.Invalidator, when string, want ...string) {
	t.Helper()
	for _, got := range [][]protocol.Diagnostic{inv.Diagnostics(completeURI), inv.AllDiagnostics()[completeURI]} {
		if len(got) != len(want) {
			t.Fatalf("%s: diagnostics = %v, want %v", when, got, want)
		}
		for i := range want {
			if got[i].Message != want[i] {
				t.Fatalf("%s: diagnostics = %v, want %v", when, got, want)
			}
		}
	}
}

func TestCompletePull_StandsInForOlderPushesAndMergesWithLaterOnes(t *testing.T) {
	inv := newInv(t)
	pushDiagnostics(inv, completeURI, []protocol.Diagnostic{compileErr("fixed since")})
	fileChanged(t, inv, completeURI)
	inv.RecordPullResult(completeURI, completeReport(compileErr("pulled")))
	wantMessages(t, inv, "a pull after a change", "pulled")

	// Another round: this time the late push for the write before crosses the change.
	fileChanged(t, inv, completeURI)
	pushDiagnostics(inv, completeURI, []protocol.Diagnostic{compileErr("fixed since")})
	touched(inv, completeURI)
	inv.RecordPullResult(completeURI, completeReport(compileErr("pulled")))
	wantMessages(t, inv, "a push from before the server took the change in", "pulled")
	stamp := inv.PullGeneration(completeURI)
	if _, ok := inv.PushedSince(completeURI, stamp); ok {
		t.Error("a push from before the server took the change in counts as one about it")
	}

	// The server's own verdict on the same state can hold what the pull does not.
	pushDiagnostics(inv, completeURI, []protocol.Diagnostic{compileErr("declared again in a test")})
	wantMessages(t, inv, "a push after it", "declared again in a test", "pulled")
	if got, ok := inv.PushedSince(completeURI, stamp); !ok || len(got) != 1 {
		t.Errorf("PushedSince = %v, %v; want the push", got, ok)
	}

	// Control: a report not marked complete is merged with any push.
	fileChanged(t, inv, completeURI)
	plain := completeReport(compileErr("plain"))
	plain.Complete = false
	inv.RecordPullResult(completeURI, plain)
	wantMessages(t, inv, "a report that is not complete", "declared again in a test", "plain")
}

// What a pull found is the latest known about a file until the server publishes for it.
// Forgetting it at the next change of the file made an old error read as a new one.
func TestCompletePull_IsKeptAcrossAChangeUntilThePublishThatIsDue(t *testing.T) {
	inv := newInv(t)
	fileChanged(t, inv, completeURI)
	inv.RecordPullResult(completeURI, completeReport(compileErr("broken")))
	fileChanged(t, inv, completeURI) // the watcher's echo of the same write
	wantMessages(t, inv, "before the publish that is due", "broken")
	if !inv.Tracked(completeURI) {
		t.Error("the file is no longer tracked")
	}
	pushDiagnostics(inv, completeURI, nil)
	wantMessages(t, inv, "after it")

	// A touched file is published for too, whichever file changed.
	touched(inv, completeURI)
	inv.RecordPullResult(completeURI, completeReport(compileErr("broken")))
	fileChanged(t, inv, "file:///ws/peer.go")
	wantMessages(t, inv, "a peer's change after a touch", "broken")

	// But for once only: when that publish has come, nothing more is due.
	pushDiagnostics(inv, completeURI, nil)
	inv.RecordPullResult(completeURI, completeReport(compileErr("broken")))
	fileChanged(t, inv, "file:///ws/peer.go")
	wantMessages(t, inv, "a peer's change after the publish")
}

// A file that did not change is published for only if the server's findings differ from
// its last ones. An error it never published and that is mended elsewhere would stay.
func TestCompletePull_IsDroppedWhenNoPublishIsDue(t *testing.T) {
	inv := newInv(t)
	inv.RecordPullResult(completeURI, completeReport(compileErr("broken")))
	inv.RecordPullFull("file:///ws/b.kt", "k1", []protocol.Diagnostic{compileErr("kotlin")})
	fileChanged(t, inv, "file:///ws/peer.go")
	wantMessages(t, inv, "after a change elsewhere")
	if inv.Tracked(completeURI) {
		t.Error("a dropped pull still counts as an analysis of the file")
	}
	if _, ok := inv.PullResultID(completeURI); ok {
		t.Error("the result ID outlived its snapshot: an unchanged answer to it would serve nothing")
	}
	if len(inv.Diagnostics("file:///ws/b.kt")) != 1 {
		t.Error("a file change dropped a report that was never complete")
	}
}

// Two agents write at once: one's pull is overtaken by the other's change. The answer
// stands for the agent that asked, whether or not it is kept as the file's state.
func TestCompletePull_OvertakenByAChange(t *testing.T) {
	inv := newInv(t)
	const related = "file:///ws/b.go"
	stamp := inv.PullGeneration(completeURI)
	fileChanged(t, inv, "file:///ws/peer.go")
	rep := completeReport(compileErr("old"))
	rep.RelatedDocuments = map[string]protocol.DocumentDiagnosticReport{related: completeReport(compileErr("related"))}
	applied, unresolved := inv.RecordPullResultAt(completeURI, rep, stamp)
	if len(applied) != 1 || applied[0] != completeURI {
		t.Errorf("applied = %v, want the file that was asked about", applied)
	}
	// Its caller reads a related file from here, where it is not: it must not look clean.
	if len(unresolved) != 1 || unresolved[0] != related {
		t.Errorf("unresolved = %v, want the related file", unresolved)
	}
	wantMessages(t, inv, "no publish due: not kept")

	stamp = inv.PullGeneration(completeURI)
	touched(inv, completeURI)
	fileChanged(t, inv, "file:///ws/peer.go")
	inv.RecordPullResultAt(completeURI, completeReport(compileErr("latest known")), stamp)
	wantMessages(t, inv, "a publish due: kept until then", "latest known")

	// An older answer that comes in later does not replace a newer one.
	newer := inv.PullGeneration(completeURI)
	fileChanged(t, inv, "file:///ws/peer.go")
	inv.RecordPullResultAt(completeURI, completeReport(compileErr("newer")), newer)
	inv.RecordPullResultAt(completeURI, completeReport(compileErr("latest known")), stamp)
	wantMessages(t, inv, "an older answer after a newer one", "newer")
}

func TestCompletePull_NothingOutlivesARestart(t *testing.T) {
	inv := newInv(t)
	stamp := inv.PullGeneration(completeURI)
	pushDiagnostics(inv, completeURI, nil)
	inv.RecordPullResult(completeURI, completeReport())
	inv.ClearPullState()
	if _, unresolved := inv.RecordPullResultAt(completeURI, completeReport(), stamp); len(unresolved) != 1 {
		t.Errorf("unresolved = %v; want a report from before the restart refused", unresolved)
	}
	if _, ok := inv.PushedSince(completeURI, inv.PullGeneration(completeURI)); ok {
		t.Error("a push from the old server counts for the new one")
	}

	// A change the old server had not taken in: the new one starts from the files as they
	// are, so what it says counts without a touch.
	fileChanged(t, inv, completeURI)
	inv.ClearPullState()
	pushDiagnostics(inv, completeURI, []protocol.Diagnostic{compileErr("from the new server")})
	if _, ok := inv.PushedSince(completeURI, inv.PullGeneration(completeURI)); !ok {
		t.Error("a push from the new server does not count")
	}

	// And a publish the old one still owed is not waited for.
	fileChanged(t, inv, completeURI)
	inv.ClearPullState()
	inv.RecordPullResult(completeURI, completeReport(compileErr("pulled from the new server")))
	fileChanged(t, inv, "file:///ws/peer.go")
	wantMessages(t, inv, "a change elsewhere after the restart", "from the new server")
}

// A server that asks for its documents to be pulled again is the same process: what it
// has published, and what it has yet to take in, stand.
func TestDiscardPulls_ThePublishesStand(t *testing.T) {
	inv := newInv(t)
	fileChanged(t, inv, completeURI)
	touched(inv, completeURI)
	taken := inv.PullGeneration(completeURI)
	pushDiagnostics(inv, completeURI, []protocol.Diagnostic{compileErr("pushed")})
	inv.RecordPullResult(completeURI, completeReport(compileErr("pulled")))
	inv.DiscardPulls()
	wantMessages(t, inv, "after the pulls were discarded", "pushed")
	if _, unresolved := inv.RecordPullResultAt(completeURI, completeReport(), taken); len(unresolved) != 1 {
		t.Errorf("unresolved = %v; want a report from before refused", unresolved)
	}
	stamp := inv.PullGeneration(completeURI)
	if _, ok := inv.PushedSince(completeURI, stamp); !ok {
		t.Error("the publish no longer counts")
	}
	fileChanged(t, inv, completeURI)
	inv.DiscardPulls()
	pushDiagnostics(inv, completeURI, nil)
	if _, ok := inv.PushedSince(completeURI, inv.PullGeneration(completeURI)); ok {
		t.Error("a publish counts for a change the server is not known to have taken in")
	}
}

// A changed file the server never publishes for, because it does not analyse it, must
// not be remembered for the life of the process.
func TestFilesChanged_PublishesThatNeverComeAreForgotten(t *testing.T) {
	inv := newInv(t)
	now := time.Now()
	inv.SetClock(func() time.Time { return now })
	fileChanged(t, inv, "file:///ws/a.txt", "file:///ws/b.txt")
	now = now.Add(cache.CloseGuardTTL + time.Second)
	fileChanged(t, inv, "file:///ws/c.txt")
	if n := inv.PublishesDue(); n != 1 {
		t.Errorf("%d publishes awaited, want only the latest", n)
	}
}

// Forgetting what was pulled brings back what was pushed.
func TestCompletePull_ClearedPullStateUncoversThePushes(t *testing.T) {
	inv := newInv(t)
	pushDiagnostics(inv, completeURI, []protocol.Diagnostic{compileErr("pushed")})
	fileChanged(t, inv, completeURI)
	touched(inv, completeURI)
	inv.RecordPullResult(completeURI, completeReport())
	wantMessages(t, inv, "control: the report stands in for the push")
	inv.ClearPullState()
	wantMessages(t, inv, "the report forgotten", "pushed")
}

// A push is measured against the change a pull was asked about, not against the latest:
// a peer's write, or the watcher's echo of this one, takes nothing from it.
func TestPushedSince_ALaterChangeTakesNothingAway(t *testing.T) {
	inv := newInv(t)
	fileChanged(t, inv, completeURI)
	stamp := inv.PullGeneration(completeURI)
	touched(inv, completeURI)
	pushDiagnostics(inv, completeURI, []protocol.Diagnostic{compileErr("of the write")})
	fileChanged(t, inv, "file:///ws/peer.go")
	if got, ok := inv.PushedSince(completeURI, stamp); !ok || len(got) != 1 {
		t.Errorf("after a peer's change PushedSince = %v, %v; want the push", got, ok)
	}
	// The peer's own touch takes nothing away either, and its pull is not yet answered.
	peer := inv.PullGeneration(completeURI)
	touched(inv, "file:///ws/peer.go")
	if _, ok := inv.PushedSince(completeURI, stamp); !ok {
		t.Error("the touch of another file took the push away")
	}
	if _, ok := inv.PushedSince(completeURI, peer); ok {
		t.Error("a push from before the peer's change counts as one about it")
	}
	// The echo arriving first must not matter either.
	fileChanged(t, inv, completeURI)
	stamp = inv.PullGeneration(completeURI)
	touched(inv, completeURI)
	fileChanged(t, inv, completeURI)
	pushDiagnostics(inv, completeURI, nil)
	if _, ok := inv.PushedSince(completeURI, stamp); !ok {
		t.Error("a push behind the echo of the change does not count")
	}
}

// The findings a pull stands in for, or a close has made plumb forget, are still the last
// the server published.
func TestPublished_OutlivesAPullAndAClose(t *testing.T) {
	inv := newInv(t)
	pushDiagnostics(inv, completeURI, []protocol.Diagnostic{compileErr("only published")})
	pushDiagnostics(inv, "file:///ws/clean.go", nil)
	fileChanged(t, inv, "file:///ws/b.go")
	inv.RecordPullResult(completeURI, completeReport())
	wantMessages(t, inv, "a pull after a change")
	check := func(when string) {
		t.Helper()
		got := inv.Published()
		if len(got) != 1 || len(got[completeURI]) != 1 || got[completeURI][0].Message != "only published" {
			t.Errorf("%s: Published = %v, want the one file with findings", when, got)
		}
	}
	check("after a pull")
	inv.DocumentClosed(completeURI)
	check("after a close")
	for _, how := range []string{"the answer to the close, which may be the verdict", "a later verdict"} {
		pushDiagnostics(inv, completeURI, nil)
		if got := inv.Published(); len(got) != 0 {
			t.Errorf("Published = %v after an empty publish: %s", got, how)
		}
		touched(inv, completeURI)
		pushDiagnostics(inv, completeURI, []protocol.Diagnostic{compileErr("only published")})
		check("after another publish")
	}
}

// A caller can have had the document open with an old text. Once the server is made to
// look at it afresh, only what it publishes from then on is about the file.
func TestDocumentTouched_EarlierPublishesNoLongerCount(t *testing.T) {
	inv := newInv(t)
	stamp := inv.PullGeneration(completeURI)
	pushDiagnostics(inv, completeURI, []protocol.Diagnostic{compileErr("of the old text")})
	touched(inv, completeURI)
	if got, ok := inv.PushedSince(completeURI, stamp); ok {
		t.Errorf("PushedSince = %v, want the earlier publish not to count", got)
	}
	pushDiagnostics(inv, completeURI, nil)
	if got, ok := inv.PushedSince(completeURI, stamp); !ok || len(got) != 0 {
		t.Errorf("PushedSince = %v, %v; want the publish after the touch", got, ok)
	}
}

// A change sent while the document was being touched is not covered by the touch.
func TestDocumentTouched_AChangeSentMeanwhileIsNotTakenIn(t *testing.T) {
	inv := newInv(t)
	fileChanged(t, inv, completeURI)
	first := inv.PullGeneration(completeURI)
	fileChanged(t, inv, "file:///ws/peer.go")
	second := inv.PullGeneration(completeURI)
	inv.Handle(protocol.MethodPlumbDocumentTouched, json.RawMessage(`{"uri":"`+completeURI+`","notTakenIn":1}`))
	pushDiagnostics(inv, completeURI, nil)
	if _, ok := inv.PushedSince(completeURI, first); !ok {
		t.Error("the push does not count for the change the touch covers")
	}
	if _, ok := inv.PushedSince(completeURI, second); ok {
		t.Error("the push counts for the change sent meanwhile")
	}
}

// A didClose makes the server publish again, so what it said before is not waited on as
// its verdict. Its answer to the close ends the wait, but its findings are not kept.
func TestPushedSince_AcrossAClose(t *testing.T) {
	inv := newInv(t)
	stamp := inv.PullGeneration(completeURI)
	pushDiagnostics(inv, completeURI, []protocol.Diagnostic{compileErr("before the close")})
	inv.Handle(protocol.MethodPlumbDocumentClosed, json.RawMessage(`{"uri":"`+completeURI+`"}`))
	if _, ok := inv.PushedSince(completeURI, stamp); ok {
		t.Error("a push the close took down still counts")
	}
	pushDiagnostics(inv, completeURI, nil)
	if got, ok := inv.PushedSince(completeURI, stamp); !ok || len(got) != 0 {
		t.Errorf("PushedSince = %v, %v; want the answer to the close to end the wait", got, ok)
	}
	if inv.Tracked(completeURI) {
		t.Error("the answer to the close was taken for an analysis")
	}
}

// The server has handled every close from before a touch. One it never answered with an
// empty publish must not have the next clean verdict taken for the answer.
func TestDocumentTouched_EndsTheWaitForTheAnswerToAClose(t *testing.T) {
	inv := newInv(t)
	inv.Handle(protocol.MethodPlumbDocumentClosed, json.RawMessage(`{"uri":"`+completeURI+`"}`))
	pushDiagnostics(inv, completeURI, []protocol.Diagnostic{compileErr("still broken")})
	touched(inv, completeURI)
	pushDiagnostics(inv, completeURI, nil)
	if !inv.Tracked(completeURI) {
		t.Error("the clean verdict after a touch was taken for the answer to a close")
	}
}

// A touch is not a close: the first empty publish after it is the server's verdict.
func TestDocumentTouched_TheNextEmptyPublishIsBelieved(t *testing.T) {
	inv := newInv(t)
	pushDiagnostics(inv, completeURI, []protocol.Diagnostic{compileErr("old")})
	touched(inv, completeURI)
	wantMessages(t, inv, "a touch", "old")
	pushDiagnostics(inv, completeURI, nil)
	if !inv.Tracked(completeURI) || len(inv.Diagnostics(completeURI)) != 0 {
		t.Error("the publish after a touch was not recorded")
	}
}
