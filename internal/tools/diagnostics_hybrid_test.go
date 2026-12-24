package tools_test

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/plumbkit/plumb/internal/cache"
	"github.com/plumbkit/plumb/internal/lsp"
	"github.com/plumbkit/plumb/internal/lsp/protocol"
	"github.com/plumbkit/plumb/internal/tools"
)

func hybridDiagnostics(t *testing.T, opener *modeOpener) (*cache.Invalidator, func(uris ...string) string) {
	t.Helper()
	c := cache.New(time.Hour, 0)
	t.Cleanup(c.Close)
	inv := cache.NewInvalidator(c).WithSettling(0, 0)
	tool := tools.NewDiagnosticsWithOpener(inv, opener)
	return inv, func(uris ...string) string {
		t.Helper()
		args, err := json.Marshal(map[string]any{"uris": uris})
		if err != nil {
			t.Fatal(err)
		}
		out, err := tool.Execute(context.Background(), args)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
}

func publish(t *testing.T, inv *cache.Invalidator, uri string, ds ...protocol.Diagnostic) {
	t.Helper()
	raw, err := json.Marshal(protocol.PublishDiagnosticsParams{URI: uri, Diagnostics: ds})
	if err != nil {
		t.Fatal(err)
	}
	inv.Handle(protocol.MethodPublishDiagnostics, raw)
}

func brokenDiag(msg string) protocol.Diagnostic {
	return protocol.Diagnostic{Severity: protocol.SevError, Message: msg}
}

// SAFETY: a file changed while the pull was in flight, so the cache does not keep
// the report. The error in it must still be reported, for one file and for several.
func TestDiagnosticsHybrid_AnOvertakenReportNeverReadsClean(t *testing.T) {
	opener := &modeOpener{defaultMode: "hybrid"}
	inv, ask := hybridDiagnostics(t, opener)
	opener.respond = func(protocol.DocumentDiagnosticParams) (*protocol.DocumentDiagnosticReport, error) {
		inv.Handle(protocol.MethodPlumbFilesChanged, []byte(`{"uris":["file:///ws/peer.go"]}`))
		return &protocol.DocumentDiagnosticReport{Kind: protocol.DiagnosticReportFull, Complete: true, Items: []protocol.Diagnostic{brokenDiag("does not compile")}}, nil
	}
	for _, uris := range [][]string{{"file:///ws/a.go"}, {"file:///ws/a.go", "file:///ws/b.go"}} {
		if out := ask(uris...); !strings.Contains(out, "does not compile") {
			t.Errorf("%d file(s): the pulled error is missing:\n%s", len(uris), out)
		}
	}
}

func TestDiagnosticsHybrid_AFileThePullDoesNotCoverUsesPush(t *testing.T) {
	opener := &modeOpener{defaultMode: "hybrid"}
	inv, ask := hybridDiagnostics(t, opener)
	opener.respond = func(protocol.DocumentDiagnosticParams) (*protocol.DocumentDiagnosticReport, error) {
		return nil, fmt.Errorf("%w: no package metadata", lsp.ErrNoPullAnswer)
	}
	publish(t, inv, "file:///ws/a.go", brokenDiag("pushed"))
	if out := ask("file:///ws/a.go"); !strings.Contains(out, "pushed") || strings.Contains(out, "failed") {
		t.Errorf("want the pushed answer, got:\n%s", out)
	}
}

// A server that pushes for the whole workspace answers for it no less completely than in
// push mode, and must not say it does.
func TestDiagnosticsHybrid_WholeWorkspaceIsWhatWasPushed(t *testing.T) {
	const caveat = "does not support workspace-wide queries"
	opener := &modeOpener{defaultMode: "hybrid", pushesAll: true}
	inv, ask := hybridDiagnostics(t, opener)
	publish(t, inv, "file:///ws/a.go", brokenDiag("pushed"))
	if out := ask(); !strings.Contains(out, "pushed") || strings.Contains(out, caveat) {
		t.Errorf("want the pushed workspace view without a caveat, got:\n%s", out)
	}
	opener.pushesAll = false // control: a server not known to push all it finds
	if out := ask(); !strings.Contains(out, caveat) {
		t.Errorf("the workspace view lost its caveat:\n%s", out)
	}
}

// An error the server has pushed about the same state and the pull does not have.
func TestDiagnosticsHybrid_AnErrorOnlyThePushHasIsReported(t *testing.T) {
	opener := &modeOpener{defaultMode: "hybrid"}
	inv, ask := hybridDiagnostics(t, opener)
	opener.respond = func(protocol.DocumentDiagnosticParams) (*protocol.DocumentDiagnosticReport, error) {
		return &protocol.DocumentDiagnosticReport{Kind: protocol.DiagnosticReportFull, Complete: true}, nil
	}
	publish(t, inv, "file:///ws/a.go", brokenDiag("declared again in a test"))
	for _, uris := range [][]string{{"file:///ws/a.go"}, {"file:///ws/a.go", "file:///ws/b.go"}} {
		if out := ask(uris...); !strings.Contains(out, "declared again in a test") {
			t.Errorf("%d file(s): the pushed error is missing:\n%s", len(uris), out)
		}
	}
}

// The report comes first and the publish a moment later: the answer waits for it, and
// takes nothing published before the last change for it. When
// it does not come, a file whose report has no findings is not called clean.
func TestDiagnosticsHybrid_WaitsForThePublish(t *testing.T) {
	const uri = "file:///ws/a.go"
	for _, comes := range []bool{true, false} {
		opener := &modeOpener{defaultMode: "hybrid", pushesAll: true}
		inv, _ := hybridDiagnostics(t, opener)
		opener.respond = func(protocol.DocumentDiagnosticParams) (*protocol.DocumentDiagnosticReport, error) {
			if comes {
				time.AfterFunc(60*time.Millisecond, func() {
					inv.Handle(protocol.MethodPlumbDocumentTouched, json.RawMessage(`{"uri":"`+uri+`"}`))
					publish(t, inv, uri, brokenDiag("declared again in a test"))
				})
			}
			return &protocol.DocumentDiagnosticReport{Kind: protocol.DiagnosticReportFull, Complete: true}, nil
		}
		ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
		if comes {
			ctx = context.Background()
		}
		publish(t, inv, uri)
		inv.Handle(protocol.MethodPlumbFilesChanged, json.RawMessage(`{"uris":["file:///ws/b.go"]}`))
		start := time.Now()
		out, err := tools.NewDiagnosticsWithOpener(inv, opener).Execute(ctx, json.RawMessage(`{"uris":["`+uri+`"]}`))
		cancel()
		if took := time.Since(start); took > 3*time.Second {
			t.Errorf("answered after %v, long past the caller's deadline", took)
		}
		if err != nil {
			t.Fatal(err)
		}
		if comes && !strings.Contains(out, "declared again in a test") {
			t.Errorf("the publish was not waited for:\n%s", out)
		}
		if !comes && (!strings.Contains(out, "UNVERIFIED") || strings.Contains(out, "No issues found")) {
			t.Errorf("want the file unverified without the publish, got:\n%s", out)
		}
	}
}
