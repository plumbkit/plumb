package tools_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/plumbkit/plumb/internal/lsp"
	"github.com/plumbkit/plumb/internal/lsp/protocol"
	"github.com/plumbkit/plumb/internal/tools"
)

// progressTo sends a work-done progress notification to tr the way the
// connection's notification loop delivers one.
func progressTo(t *testing.T, tr *lsp.ProgressTracker, token, value string) {
	t.Helper()
	params, err := json.Marshal(map[string]json.RawMessage{
		"token": json.RawMessage(`"` + token + `"`),
		"value": json.RawMessage(value),
	})
	if err != nil {
		t.Fatal(err)
	}
	tr.Handle(protocol.MethodProgress, params)
}

// TestDiagnostics_AnEmptyReportWhileABackgroundCheckRunsIsNotClean is
// rust-analyzer's flycheck sequence: after a save it publishes an empty report
// (the syntax pass), begins a `cargo check`, and publishes what the check found
// a moment later. A diagnostics call that arrives in between holds an empty
// snapshot whose quiet settle window (30 ms here, 200 ms in the daemon) has
// passed, so the old rule believed it and called a file with a borrow error
// clean. The check is in flight for longer than that window, so the empty
// report is not the server's last word: the call must report the error.
func TestDiagnostics_AnEmptyReportWhileABackgroundCheckRunsIsNotClean(t *testing.T) {
	path := pythonFile(t, "m.py")
	inv := newTestInvalidator(t).WithSettling(30*time.Millisecond, time.Second)
	publishVersioned(t, inv, path, nil) // rust-analyzer's syntax pass: nothing yet

	var tracker lsp.ProgressTracker
	progressTo(t, &tracker, "rust-analyzer/flycheck/0", `{"kind":"begin","title":"cargo check"}`)

	go func() {
		time.Sleep(300 * time.Millisecond) // the check outlasts the settle window
		publishVersioned(t, inv, path, pythonFindings())
		progressTo(t, &tracker, "rust-analyzer/flycheck/0", `{"kind":"end"}`)
	}()

	diag := tools.NewDiagnostics(inv).WithLSPCheck(func(string) bool { return tracker.CheckActive() })
	out := execDiagnostics(t, diag, map[string]any{"uri": path})

	requireReportsError(t, out)
}

// TestDiagnostics_AnEmptyReportIsCleanOnceTheBackgroundCheckEnds is the
// control: the same empty report and the same check, with nothing behind the
// check. Once it ends the file is clean, and the answer is the tracked-clean
// verdict rather than an unconfirmed one.
func TestDiagnostics_AnEmptyReportIsCleanOnceTheBackgroundCheckEnds(t *testing.T) {
	path := pythonFile(t, "clean.py")
	inv := newTestInvalidator(t).WithSettling(30*time.Millisecond, time.Second)
	publishVersioned(t, inv, path, nil)

	var tracker lsp.ProgressTracker
	progressTo(t, &tracker, "rust-analyzer/flycheck/0", `{"kind":"begin","title":"cargo check"}`)
	go func() {
		time.Sleep(100 * time.Millisecond)
		progressTo(t, &tracker, "rust-analyzer/flycheck/0", `{"kind":"end"}`)
	}()

	diag := tools.NewDiagnostics(inv).WithLSPCheck(func(string) bool { return tracker.CheckActive() })
	out := execDiagnostics(t, diag, map[string]any{"uri": path})

	if !strings.Contains(out, "file is tracked and clean") {
		t.Fatalf("diagnostics = %q, want the clean verdict once the check ended", out)
	}
}

// TestDiagnostics_ACheckThatBeginsWhileTheEmptyReportSettles covers the race the
// first gate cannot see: the call samples "no check" and starts settling the
// empty report, and the server begins `cargo check` in that window, publishing
// the findings after the settle would have finished. The settle is not an answer
// then: the call must notice the check and wait for it.
func TestDiagnostics_ACheckThatBeginsWhileTheEmptyReportSettles(t *testing.T) {
	path := pythonFile(t, "m.py")
	inv := newTestInvalidator(t).WithSettling(30*time.Millisecond, time.Second)
	publishVersioned(t, inv, path, nil)

	var tracker lsp.ProgressTracker
	go func() {
		time.Sleep(10 * time.Millisecond) // after the call sampled for a check, inside its settle
		progressTo(t, &tracker, "rust-analyzer/flycheck/0", `{"kind":"begin","title":"cargo check"}`)
		time.Sleep(90 * time.Millisecond)
		publishVersioned(t, inv, path, pythonFindings())
		progressTo(t, &tracker, "rust-analyzer/flycheck/0", `{"kind":"end"}`)
	}()

	diag := tools.NewDiagnostics(inv).WithLSPCheck(func(string) bool { return tracker.CheckActive() })
	out := execDiagnostics(t, diag, map[string]any{"uri": path})

	requireReportsError(t, out)
}

// TestDiagnostics_AnEmptyReportWithAnUnfinishedCheckIsUnconfirmed covers the
// bound: a check that outlives the call's deadline must not turn the empty report
// into a clean verdict. The answer says UNCONFIRMED instead, so an agent retries
// rather than believing a file with an error in it was verified.
func TestDiagnostics_AnEmptyReportWithAnUnfinishedCheckIsUnconfirmed(t *testing.T) {
	path := pythonFile(t, "m.py")
	inv := newTestInvalidator(t).WithSettling(10*time.Millisecond, time.Second)
	publishVersioned(t, inv, path, nil)

	var tracker lsp.ProgressTracker
	progressTo(t, &tracker, "rust-analyzer/flycheck/0", `{"kind":"begin","title":"cargo check"}`)

	diag := tools.NewDiagnostics(inv).WithLSPCheck(func(string) bool { return tracker.CheckActive() })
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	raw, err := json.Marshal(map[string]any{"uri": path})
	if err != nil {
		t.Fatal(err)
	}
	out, err := diag.Execute(ctx, raw)
	if err != nil {
		t.Fatalf("diagnostics: %v", err)
	}
	if !strings.Contains(out, "UNCONFIRMED") || strings.Contains(out, "No issues") {
		t.Fatalf("diagnostics = %q, want UNCONFIRMED for an empty report whose check never finished", out)
	}
}
