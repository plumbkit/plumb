package tools

// post_write_diag_hybrid_test.go — post-write diagnostics on a hybrid connection
// (gopls): the edited file's answer is the pull report with what the server has pushed
// about the same state, the other files' come from what it pushes once it is done, and
// a pull that is merely slow is never reported as a failure.

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/plumbkit/plumb/internal/cache"
	"github.com/plumbkit/plumb/internal/lsp"
	"github.com/plumbkit/plumb/internal/lsp/protocol"
)

const hybridOther = "file:///ws/other.go"

func pushTo(t *testing.T, inv *cache.Invalidator, uri string, ds ...protocol.Diagnostic) {
	t.Helper()
	raw, err := json.Marshal(protocol.PublishDiagnosticsParams{URI: uri, Diagnostics: ds})
	if err != nil {
		t.Error(err)
		return
	}
	inv.Handle(protocol.MethodPublishDiagnostics, raw)
}

// goplsAnswer is a pull as gopls answers it: before has run, then the server has taken
// the write in, then after has run, then the report comes back.
func goplsAnswer(inv *cache.Invalidator, before, after func(), ds ...protocol.Diagnostic) func(protocol.DocumentDiagnosticParams) (*protocol.DocumentDiagnosticReport, error) {
	return func(p protocol.DocumentDiagnosticParams) (*protocol.DocumentDiagnosticReport, error) {
		if before != nil {
			before()
		}
		inv.Handle(protocol.MethodPlumbDocumentTouched, []byte(`{"uri":"`+p.TextDocument.URI+`"}`))
		if after != nil {
			after()
		}
		return &protocol.DocumentDiagnosticReport{Kind: protocol.DiagnosticReportFull, Items: ds, Complete: true}, nil
	}
}

func hybridWrite(t *testing.T, d WriteDeps, opt postWriteDiagOpts) postWriteDiagResult {
	t.Helper()
	baseline := d.capturePreWriteBaseline(context.Background(), pwURI)
	announceWrite(d, pwURI)
	return d.postWriteDiagnostics(context.Background(), pwURI, "a\nb", "a\nB", opt, baseline)
}

// announceWrite is what the adapter says once it has told the server of a write.
func announceWrite(d WriteDeps, uri string) {
	d.Diag.(interface{ Handle(string, json.RawMessage) }).Handle(protocol.MethodPlumbFilesChanged, []byte(`{"uris":["`+uri+`"]}`))
}

// crossFileDeps is d with the cross-file sweep on.
func crossFileDeps(client *pullModeLSP, inv *cache.Invalidator, window, settle time.Duration) WriteDeps {
	return WriteDeps{
		Client: client, Diag: inv, PostWriteDiagWindow: window,
		CrossFileDiag: true, CrossFileSettle: settle,
		WorkspaceFn: func(context.Context) string { return "/ws" },
	}
}

// What was pushed for the file is about an earlier write; so is a push that lands
// before the server has taken this one in. Neither may show in this write's answer,
// also when another agent's change overtakes the report.
func TestHybridPostWrite_AnswerIsAboutThisWrite(t *testing.T) {
	for _, overtaken := range []bool{false, true} {
		t.Run(fmt.Sprintf("overtaken=%v", overtaken), func(t *testing.T) {
			inv := newPullInv(t)
			client := &pullModeLSP{mode: "hybrid"}
			peer := func() {
				if overtaken {
					inv.Handle(protocol.MethodPlumbFilesChanged, []byte(`{"uris":["file:///ws/peer.go"]}`))
				}
			}
			client.respond = goplsAnswer(inv, func() { pushTo(t, inv, pwURI, errAt("from the write before", 1)) }, peer)
			d := WriteDeps{Client: client, Diag: inv, PostWriteDiagWindow: time.Second}
			r := hybridWrite(t, d, postWriteDiagOpts{awaitFresh: true, structured: true})
			if !strings.HasPrefix(r.text, authoritativeLabelLine) || !strings.Contains(r.text, "✓") || !r.delta.Fresh || r.delta.hasNewErrors() {
				t.Errorf("want an authoritative clean pass, got:\n%s", r.text)
			}

			// And the other way: the error is this write's, the clean push is not.
			client.respond = goplsAnswer(inv, func() { pushTo(t, inv, pwURI) }, peer, errAt("this write's", 1))
			if r = hybridWrite(t, d, postWriteDiagOpts{}); !strings.Contains(r.text, "this write's") || !r.delta.hasNewErrors() {
				t.Errorf("want this write's error, got:\n%s", r.text)
			}
		})
	}
}

// gopls pulls a file's package without its tests and pushes with them, so a name a
// _test.go file declares again is an error only the push has.
func TestHybridPostWrite_AnErrorOnlyThePushHasIsReported(t *testing.T) {
	inv := newPullInv(t)
	client := &pullModeLSP{mode: "hybrid"}
	both := errAt("undefined: x", 1)
	client.respond = goplsAnswer(inv, nil, func() {
		time.AfterFunc(20*time.Millisecond, func() { pushTo(t, inv, pwURI, both, errAt("F redeclared in this block", 1)) })
	}, both)
	r := hybridWrite(t, crossFileDeps(client, inv, 5*time.Second, 200*time.Millisecond), postWriteDiagOpts{structured: true})
	if strings.Contains(r.text, "stale?") {
		t.Errorf("an answer about this very write was put down to lag:\n%s", r.text)
	}
	if !strings.Contains(r.text, "F redeclared") || len(r.delta.NewErrors) != 2 {
		t.Errorf("want the pulled error once and the pushed one, got:\n%s", r.text)
	}
}

// touchedOnceRead is a cache in which another agent asks about a file as soon as the
// publish for it has been read: the server looks at the file again, and the publish no
// longer counts.
type touchedOnceRead struct{ *cache.Invalidator }

func (c touchedOnceRead) PushedSince(uri string, stamp uint64) ([]protocol.Diagnostic, bool) {
	ds, ok := c.Invalidator.PushedSince(uri, stamp)
	if ok {
		c.Handle(protocol.MethodPlumbDocumentTouched, []byte(`{"uri":"`+uri+`"}`))
	}
	return ds, ok
}

// What the wait has seen is in the answer whatever other agents ask meanwhile.
func TestHybrid_APublishWaitedForIsKept(t *testing.T) {
	inv := touchedOnceRead{newPullInv(t)}
	client := &pullModeLSP{mode: "hybrid"}
	client.respond = goplsAnswer(inv.Invalidator, nil, func() { pushTo(t, inv.Invalidator, pwURI, errAt("F redeclared in this block", 1)) })
	d := crossFileDeps(client, nil, 5*time.Second, 100*time.Millisecond)
	d.Diag = inv
	if r := hybridWrite(t, d, postWriteDiagOpts{structured: true}); !strings.Contains(r.text, "F redeclared") || !r.delta.hasNewErrors() {
		t.Errorf("the write's answer lost the published error:\n%s", r.text)
	}
	out, err := NewDiagnosticsWithOpener(inv, client).Execute(context.Background(), json.RawMessage(`{"uris":["`+pwURI+`"]}`))
	if err != nil || !strings.Contains(out, "F redeclared") {
		t.Errorf("err = %v, the diagnostics answer lost the published error:\n%s", err, out)
	}
}

// Another agent has asked about both files since a change, or closed them, and the server
// has yet to publish: the errors only a publish has are missing from the view, and are
// still not this write's.
func TestHybridPostWrite_AnOldPublishedErrorIsNotThisWrites(t *testing.T) {
	inv := newPullInv(t)
	old := errAt("F redeclared in this block", 0)
	push := func() {
		pushTo(t, inv, pwURI, old)
		pushTo(t, inv, hybridOther, old)
	}
	push()
	client := &pullModeLSP{mode: "hybrid"}
	d := crossFileDeps(client, inv, 5*time.Second, 100*time.Millisecond)
	announceWrite(d, "file:///ws/peer.go")
	client.respond = goplsAnswer(inv, nil, push)
	for name, hide := range map[string]func(uri string){
		"pulled": func(uri string) {
			inv.RecordPullResult(uri, protocol.DocumentDiagnosticReport{Kind: protocol.DiagnosticReportFull, Complete: true})
		},
		"closed": inv.DocumentClosed,
	} {
		hide(pwURI)
		hide(hybridOther)
		r := hybridWrite(t, d, postWriteDiagOpts{structured: true})
		if r.delta.hasNewErrors() || strings.Contains(r.text, "other.go") {
			t.Errorf("%s: an old error was put down to this write:\n%s", name, r.text)
		}
		announceWrite(d, "file:///ws/peer.go")
	}
}

// An old error that the publish and the pull have on different lines counts once: counted
// twice, it would hide the next error in that file.
func TestHybridPostWrite_AnOldErrorCountsOnce(t *testing.T) {
	inv := newPullInv(t)
	pushTo(t, inv, hybridOther, errAt("old", 3))
	client := &pullModeLSP{mode: "hybrid"}
	d := crossFileDeps(client, inv, 5*time.Second, 100*time.Millisecond)
	announceWrite(d, "file:///ws/peer.go")
	inv.RecordPullResult(hybridOther, protocol.DocumentDiagnosticReport{Kind: protocol.DiagnosticReportFull, Complete: true, Items: []protocol.Diagnostic{errAt("old", 4)}})
	client.respond = goplsAnswer(inv, nil, func() {
		pushTo(t, inv, pwURI)
		pushTo(t, inv, hybridOther, errAt("old", 4), errAt("broken by this write", 8))
	})
	if r := hybridWrite(t, d, postWriteDiagOpts{structured: true}); !strings.Contains(r.text, "broken by this write") {
		t.Errorf("the other file's new error is missing:\n%s", r.text)
	}
}

// gopls runs its analysers for a pull only, so the baseline a push left has none of the
// file's old warnings.
func TestHybridPostWrite_AnOldWarningIsNotThisWrites(t *testing.T) {
	inv := newPullInv(t)
	warn := func(msg string, line uint32) protocol.Diagnostic {
		d := errAt(msg, line)
		d.Severity = protocol.SevWarning
		return d
	}
	client := &pullModeLSP{mode: "hybrid"}
	client.respond = goplsAnswer(inv, nil, nil, warn("old, on a line left alone", 0), warn("on the line written", 1))
	d := WriteDeps{Client: client, Diag: inv, PostWriteDiagWindow: time.Second}
	r := hybridWrite(t, d, postWriteDiagOpts{})
	if strings.Contains(r.text, "left alone") || !strings.Contains(r.text, "on the line written") {
		t.Errorf("want only the warning on the line written, got:\n%s", r.text)
	}
	r = d.postWriteDiagnostics(context.Background(), pwURI, "", "a\nB", postWriteDiagOpts{}, d.capturePreWriteBaseline(context.Background(), "file:///ws/none.go"))
	if !strings.Contains(r.text, "left alone") {
		t.Errorf("a new file's warnings are all the write's, got:\n%s", r.text)
	}
	// An error is this write's wherever it is: it can come from any line.
	client.respond = goplsAnswer(inv, nil, nil, errAt("no longer declared", 0))
	if r = hybridWrite(t, d, postWriteDiagOpts{}); !strings.Contains(r.text, "no longer declared") {
		t.Errorf("want the error on the other line, got:\n%s", r.text)
	}
}

func TestHybridPostWrite_ASlowPullIsPendingNotFailed(t *testing.T) {
	timeout := func(protocol.DocumentDiagnosticParams) (*protocol.DocumentDiagnosticReport, error) {
		return nil, fmt.Errorf("gopls diagnostic: %w", context.DeadlineExceeded)
	}
	inv := newPullInv(t)
	client := &pullModeLSP{mode: "hybrid", respond: timeout}
	d := WriteDeps{Client: client, Diag: inv, PostWriteDiagWindow: 20 * time.Millisecond}
	r := hybridWrite(t, d, postWriteDiagOpts{awaitFresh: true, structured: true})
	if !strings.HasPrefix(r.text, snapshotLabelLine) || strings.Contains(r.text, "failed") || r.delta.Fresh {
		t.Errorf("want pending, unconfirmed, got:\n%s", r.text)
	}

	// Control: a server that never pushes will not follow up, so there it failed.
	client.mode = "pull"
	if r = hybridWrite(t, d, postWriteDiagOpts{awaitFresh: true}); !strings.HasPrefix(r.text, unverifiedLabelLine) {
		t.Errorf("want unverified on a pull-only connection, got:\n%s", r.text)
	}
}

// The server's clean verdict on a write whose pull was too slow settles the write. What
// a peer breaks later is not blamed on it.
func TestHybridPostWrite_ALateCleanVerdictSettlesTheWrite(t *testing.T) {
	path := filepath.Join(t.TempDir(), "a.go")
	if err := os.WriteFile(path, []byte("a\nB"), 0o644); err != nil {
		t.Fatal(err)
	}
	uri := protocol.FileURI(path)
	inv, ledger, ctx := newPullInv(t), NewDiagLedger(), context.Background()
	pushTo(t, inv, uri)
	client := &pullModeLSP{mode: "hybrid", respond: func(p protocol.DocumentDiagnosticParams) (*protocol.DocumentDiagnosticReport, error) {
		_, _ = goplsAnswer(inv, nil, nil)(p)
		return nil, fmt.Errorf("gopls diagnostic: %w", context.DeadlineExceeded)
	}}
	d := WriteDeps{Client: client, Diag: inv, Owed: ledger, PostWriteDiagWindow: 20 * time.Millisecond}
	baseline := d.capturePreWriteBaseline(ctx, uri)
	announceWrite(d, uri)
	d.postWriteDiagnostics(ctx, uri, "a\nb", "a\nB", postWriteDiagOpts{}, baseline)
	if ledger.empty() {
		t.Fatal("control: the write is not pending")
	}
	time.Sleep(5 * time.Millisecond) // the ledger compares times
	pushTo(t, inv, uri)
	if note := LateDiagnosticsNote(ctx, ledger, inv, nil); note != "" || !ledger.empty() {
		t.Errorf("note = %q, still pending = %v; want the write settled", note, !ledger.empty())
	}
	pushTo(t, inv, uri, errAt("undefined: renamed by a peer", 1))
	if note := LateDiagnosticsNote(ctx, ledger, inv, nil); note != "" {
		t.Errorf("a peer's error was blamed on the settled write: %q", note)
	}
}

// The server has said that it does not analyse the file. The empty list it can still
// publish is no clean pass, and there is nothing to wait for.
func TestHybridPostWrite_AFileOutsideTheBuildIsNotAnalysed(t *testing.T) {
	inv := newPullInv(t)
	client := &pullModeLSP{mode: "hybrid"}
	client.respond = func(protocol.DocumentDiagnosticParams) (*protocol.DocumentDiagnosticReport, error) {
		time.AfterFunc(20*time.Millisecond, func() { pushTo(t, inv, pwURI) })
		return nil, fmt.Errorf("%w: no package metadata", lsp.ErrNoPullAnswer)
	}
	d := WriteDeps{Client: client, Diag: inv, PostWriteDiagWindow: 5 * time.Second}
	start := time.Now()
	r := hybridWrite(t, d, postWriteDiagOpts{awaitFresh: true})
	if !strings.Contains(r.text, "not analysed") || strings.Contains(r.text, "✓") || r.delta.Fresh {
		t.Errorf("want not analysed, got:\n%s", r.text)
	}
	if took := time.Since(start); took > 2*time.Second {
		t.Errorf("waited %v for a file the server does not analyse", took)
	}
	if r = hybridWrite(t, d, postWriteDiagOpts{}); r.text != "" {
		t.Errorf("a write that asked for nothing got:\n%s", r.text)
	}
}

// The server's verdict on the other files comes with its publish for the edited one,
// however long after the pull that is, and wherever in the batch.
func TestHybridPostWrite_CrossFileBreaksComeFromPush(t *testing.T) {
	brk := errAt("broken elsewhere", 3)
	for name, tc := range map[string]struct {
		window, settle time.Duration
		pushes         func(push func(uri string, ds ...protocol.Diagnostic))
	}{
		"behind the file's own": {5 * time.Second, 10 * time.Second, func(push func(string, ...protocol.Diagnostic)) {
			time.AfterFunc(20*time.Millisecond, func() {
				push(pwURI)
				time.Sleep(2 * time.Millisecond)
				push(hybridOther, brk)
			})
		}},
		"long after the settle window": {5 * time.Second, 50 * time.Millisecond, func(push func(string, ...protocol.Diagnostic)) {
			time.AfterFunc(400*time.Millisecond, func() {
				push(hybridOther, brk)
				push(pwURI)
			})
		}},
		"before the pull returns": {5 * time.Second, 10 * time.Second, func(push func(string, ...protocol.Diagnostic)) {
			push(hybridOther, brk)
			push(pwURI)
		}},
		"after a pull that took most of its window": {200 * time.Millisecond, 10 * time.Second, func(push func(string, ...protocol.Diagnostic)) {
			time.Sleep(150 * time.Millisecond)
			time.AfterFunc(400*time.Millisecond, func() {
				push(pwURI)
				time.Sleep(3 * time.Millisecond)
				push(hybridOther, brk)
			})
		}},
	} {
		t.Run(name, func(t *testing.T) {
			inv := newPullInv(t)
			client := &pullModeLSP{mode: "hybrid", interFile: true}
			client.respond = goplsAnswer(inv,
				func() { pushTo(t, inv, pwURI) }, // about the write before: must not end the wait
				func() { tc.pushes(func(uri string, ds ...protocol.Diagnostic) { pushTo(t, inv, uri, ds...) }) })
			start := time.Now()
			r := hybridWrite(t, crossFileDeps(client, inv, tc.window, tc.settle), postWriteDiagOpts{})
			if !strings.Contains(r.text, "new errors in 1 other file") || !strings.Contains(r.text, "other.go") {
				t.Errorf("want the break in other.go, got:\n%s", r.text)
			}
			if strings.Contains(r.text, "not exhaustive in pull mode") {
				t.Errorf("a server that pushes was swept as if it did not:\n%s", r.text)
			}
			if took := time.Since(start); took > 4*time.Second {
				t.Errorf("waited %v: the wait must end once the server is quiet", took)
			}
		})
	}
}

// SAFETY: with no verdict on the other files there is no clean pass over them.
func TestHybridPostWrite_NoCleanPassBeforeTheServerIsDone(t *testing.T) {
	for _, broken := range []bool{false, true} {
		inv := newPullInv(t)
		client := &pullModeLSP{mode: "hybrid"}
		var ds []protocol.Diagnostic
		if broken {
			ds = append(ds, errAt("this write's", 1))
		}
		client.respond = goplsAnswer(inv, func() { pushTo(t, inv, pwURI) }, nil, ds...)
		d := crossFileDeps(client, inv, 30*time.Millisecond, 30*time.Millisecond)
		ctx := context.Background()
		announceWrite(d, pwURI)
		result, err := d.pullEdited(ctx, client, pwURI)
		if err != nil {
			t.Fatal(err)
		}
		baseline := d.capturePreWriteBaseline(ctx, pwURI)
		baseline.editedPre = nil
		wctx, cancel := context.WithTimeout(ctx, 30*time.Millisecond)
		defer cancel()
		r := d.pullDifferentialResult(wctx, pwURI, "a\nb", "a\nB", postWriteDiagOpts{awaitFresh: true, structured: true}, baseline, result)
		if strings.Contains(r.text, "✓") || !strings.Contains(r.text, "other files not confirmed") {
			t.Errorf("broken=%v: want the other files left open, got:\n%s", broken, r.text)
		}
		if strings.Contains(r.text, "this write's") != broken || !r.delta.Fresh || r.delta.Scopes.CrossFile != diagScopeUnconfirmed {
			t.Errorf("broken=%v: want the edited file's own answer kept, got:\n%s", broken, r.text)
		}
	}
}

// A server that merely answers pulls and pushes is not known to push all it finds: its
// answer keeps the caveat, and nothing is waited for.
func TestHybridPostWrite_AServerNotKnownToPushEverything(t *testing.T) {
	inv := newPullInv(t)
	client := &pullModeLSP{mode: "hybrid", interFile: true}
	client.respond = func(protocol.DocumentDiagnosticParams) (*protocol.DocumentDiagnosticReport, error) {
		return &protocol.DocumentDiagnosticReport{Kind: protocol.DiagnosticReportFull, RelatedDocuments: map[string]protocol.DocumentDiagnosticReport{
			hybridOther: {Kind: protocol.DiagnosticReportFull, Items: []protocol.Diagnostic{errAt("related", 1)}},
		}}, nil
	}
	start := time.Now()
	r := hybridWrite(t, crossFileDeps(client, inv, 5*time.Second, 5*time.Second), postWriteDiagOpts{})
	if !strings.Contains(r.text, "related") || !strings.Contains(r.text, "not exhaustive in pull mode") {
		t.Errorf("want the related break with the caveat, got:\n%s", r.text)
	}
	if took := time.Since(start); took > 2*time.Second {
		t.Errorf("waited %v for pushes nobody promised", took)
	}
}
