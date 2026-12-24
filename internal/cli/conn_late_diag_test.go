package cli

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/plumbkit/plumb/internal/cache"
	"github.com/plumbkit/plumb/internal/config"
	"github.com/plumbkit/plumb/internal/lsp/protocol"
	"github.com/plumbkit/plumb/internal/lsppool"
	"github.com/plumbkit/plumb/internal/paths"
	"github.com/plumbkit/plumb/internal/testkit"
	"github.com/plumbkit/plumb/internal/tools"
)

// lateDiagSession is a connection with one unconfirmed write to a.go whose
// error the server publishes after the write returned. It drives the real
// write tool and the real invalidator, so the hook's wiring is what is tested.
func lateDiagSession(t *testing.T) (s *connSession, root, uri string) {
	t.Helper()
	root = testkit.TempDir(t)
	testkit.WriteFile(t, filepath.Join(root, "go.mod"), "module x\n")
	path := filepath.Join(root, "a.go")
	uri = paths.PathToURI(path)

	c := cache.New(time.Hour, 0)
	t.Cleanup(c.Close)
	inv := cache.NewInvalidator(c)
	pushDiag(t, inv, uri, []protocol.Diagnostic{}) // the server knew the file, clean
	ri := lsppool.NewRoutingInvProxy(detectTestPool())
	ri.SetPrimary(root, "go", inv)

	s = &connSession{store: config.NewStore(config.Defaults()), hintCache: &memoryHintCache{}, sessionInv: ri, owedDiag: tools.NewDiagLedger()}
	s.state.Store(&sessionView{acquiredRoot: root})
	deps := tools.WriteDeps{Diag: ri, Owed: s.owedDiag, PostWriteDiagWindow: -1, WorkspaceFn: func(context.Context) string { return root }}
	args := json.RawMessage(`{"file_path":` + quoteJSON(t, path) + `,"content":"package x\nfunc f() int {}\n"}`)
	if out, err := tools.NewWriteFile(deps).Execute(context.Background(), args); err != nil {
		t.Fatalf("write: %v (%s)", err, out)
	}
	time.Sleep(2 * time.Millisecond) // the publish must post-date the write
	pushDiag(t, inv, uri, []protocol.Diagnostic{{Severity: protocol.SevError, Message: "missing return"}})
	return s, root, uri
}

func quoteJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// The next call of an unrelated tool carries the error, once.
func TestEnrichToolOutput_LateDiagnosticsRideTheNextCall(t *testing.T) {
	s, _, _ := lateDiagSession(t)
	out := s.enrichToolOutput(context.Background(), "find_files", json.RawMessage(`{}`), "body")
	if !strings.Contains(out, "missing return") {
		t.Fatalf("the late error did not ride the next call: %q", out)
	}
	if again := s.enrichToolOutput(context.Background(), "find_files", json.RawMessage(`{}`), "body"); strings.Contains(again, "missing return") {
		t.Errorf("named twice: %q", again)
	}
}

// A diagnostics call that showed the file settles it quietly; one that showed
// only another file still names it.
func TestEnrichToolOutput_LateDiagnosticsAndADiagnosticsCall(t *testing.T) {
	s, _, _ := lateDiagSession(t)
	other := s.enrichToolOutput(context.Background(), "diagnostics", json.RawMessage(`{"uris":["b.go"]}`), "body")
	if !strings.Contains(other, "missing return") {
		t.Errorf("a diagnostics call about b.go swallowed a.go's error: %q", other)
	}

	s, _, _ = lateDiagSession(t)
	if same := s.enrichToolOutput(context.Background(), "diagnostics", json.RawMessage(`{"uris":["a.go"]}`), "body"); strings.Contains(same, "missing return") {
		t.Errorf("a diagnostics call that showed a.go named it again: %q", same)
	}
	if later := s.enrichToolOutput(context.Background(), "find_files", json.RawMessage(`{}`), "body"); strings.Contains(later, "missing return") {
		t.Errorf("shown by diagnostics, then named anyway: %q", later)
	}
}

// A bounded result (context_for_task) has no room for it: the entry waits and
// the next unbounded call names it.
func TestEnrichToolOutput_LateDiagnosticsWaitPastABoundedResult(t *testing.T) {
	s, _, _ := lateDiagSession(t)
	if out := s.enrichToolOutput(context.Background(), "context_for_task", json.RawMessage(`{}`), "body"); strings.Contains(out, "missing return") {
		t.Errorf("rode a bounded result: %q", out)
	}
	if out := s.enrichToolOutput(context.Background(), "find_files", json.RawMessage(`{}`), "body"); !strings.Contains(out, "missing return") {
		t.Errorf("lost after a bounded result: %q", out)
	}
}
