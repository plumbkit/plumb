package tools

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/plumbkit/plumb/internal/lsp/protocol"
	"github.com/plumbkit/plumb/internal/paths"
)

// ledgerHarness drives the same file through writes whose post-write pass is
// either unconfirmed (the wait is disabled, as when it expires) or confirmed,
// sharing one diagnostics source and one owed ledger. The file is real, and
// each write puts its content on disk, because the ledger trusts an entry only
// while the file is as the agent's last unconfirmed write left it.
type ledgerHarness struct {
	t      *testing.T
	ws     string
	path   string
	uri    string
	diag   *fakeCrossDiag
	ledger *DiagLedger
}

func newLedgerHarness(t *testing.T) *ledgerHarness {
	t.Helper()
	ws := t.TempDir()
	path := filepath.Join(ws, "edited.go")
	return &ledgerHarness{
		t:      t,
		ws:     ws,
		path:   path,
		uri:    paths.PathToURI(path),
		diag:   &fakeCrossDiag{all: map[string][]protocol.Diagnostic{}, times: map[string]time.Time{}},
		ledger: NewDiagLedger(),
	}
}

// put writes content to the harness file, as a write (or someone else) would.
func (h *ledgerHarness) put(content string) {
	h.t.Helper()
	if err := os.WriteFile(h.path, []byte(content), 0o600); err != nil {
		h.t.Fatal(err)
	}
}

func (h *ledgerHarness) deps(confirmed bool) WriteDeps {
	ws := h.ws
	d := WriteDeps{Diag: h.diag, Owed: h.ledger, WorkspaceFn: func(context.Context) string { return ws }}
	if !confirmed {
		d.PostWriteDiagWindow = -1 // no confirmation: the "pending" path
	}
	return d
}

// write runs one write from before to after. publish, when non-nil, is what
// the server reports for the new content; confirmed says whether the write's
// own pass sees it.
func (h *ledgerHarness) write(confirmed bool, before, after string, publish []protocol.Diagnostic) postWriteDiagResult {
	h.t.Helper()
	d := h.deps(confirmed)
	b := d.capturePreWriteBaseline(context.Background(), h.uri)
	h.put(after)
	if confirmed && publish != nil {
		h.diag.all[h.uri] = publish
	}
	r := d.postWriteDiagnostics(context.Background(), h.uri, before, after, postWriteDiagOpts{}, b)
	if !confirmed && publish != nil {
		h.diag.all[h.uri] = publish // lands after the write already returned
	}
	if r.delta.Fresh != confirmed {
		h.t.Fatalf("write fresh=%v, want %v (harness setup)", r.delta.Fresh, confirmed)
	}
	return r
}

var errBroken = errAt("missing return", 1)

// TestOwedDiagnostics_LateErrorIsNamedOnTheNextConfirmedWrite is the
// reproduction: on main, write 2 reported write 1's late error only as
// "(1 pre-existing issue in this file not shown)".
func TestOwedDiagnostics_LateErrorIsNamedOnTheNextConfirmedWrite(t *testing.T) {
	h := newLedgerHarness(t)
	h.write(false, "a\nb\nc\nd", "a\nBROKEN\nc\nd", []protocol.Diagnostic{errBroken})

	r := h.write(true, "a\nBROKEN\nc\nd", "a\nBROKEN\nc\nD", []protocol.Diagnostic{errBroken})
	if !strings.Contains(r.text, "L2: missing return") || !strings.Contains(r.text, "from your previous write") {
		t.Fatalf("write 1's late error must be named on write 2, got:\n%s", r.text)
	}
	if strings.Contains(r.text, "pre-existing issue") {
		t.Errorf("the owed error is named, so it must not also be counted as pre-existing:\n%s", r.text)
	}
	// It is write 1's error, not write 2's: it must never roll write 2 back.
	if len(r.delta.NewErrors) != 0 || r.delta.hasNewErrors() {
		t.Errorf("owed errors must not be this write's new errors: %+v", r.delta.NewErrors)
	}
	if len(r.delta.OwedErrors) != 1 || r.delta.OwedErrors[0].Line != 2 {
		t.Errorf("structured delta must carry the owed error at line 2: %+v", r.delta.OwedErrors)
	}

	// Shown once: the next confirmed write treats it as an ordinary standing error.
	r = h.write(true, "a\nBROKEN\nc\nD", "a\nBROKEN\nc\nDD", []protocol.Diagnostic{errBroken})
	if strings.Contains(r.text, "missing return") || !strings.Contains(r.text, "1 pre-existing issue") {
		t.Errorf("after being shown, the error is pre-existing and counted, got:\n%s", r.text)
	}
}

// TestOwedDiagnostics_OnTimeErrorUnchanged is the control: an error whose
// publish lands inside its own write's wait is reported as that write's new
// error, exactly as before.
func TestOwedDiagnostics_OnTimeErrorUnchanged(t *testing.T) {
	h := newLedgerHarness(t)
	r := h.write(true, "a\nb\nc\nd", "a\nBROKEN\nc\nd", []protocol.Diagnostic{errBroken})
	if len(r.delta.NewErrors) != 1 || len(r.delta.OwedErrors) != 0 || strings.Contains(r.text, "previous write") {
		t.Fatalf("an on-time error is this write's new error and nothing is owed: new=%+v owed=%+v\n%s",
			r.delta.NewErrors, r.delta.OwedErrors, r.text)
	}
}

// TestOwedDiagnostics_ErrorFromBeforeTheUnconfirmedWritesStaysCounted: an error
// that already stood before the first unconfirmed write is not the agent's
// debt, so it stays a counted pre-existing issue, while the owed one is named.
func TestOwedDiagnostics_ErrorFromBeforeTheUnconfirmedWritesStaysCounted(t *testing.T) {
	h := newLedgerHarness(t)
	old := errAt("unused variable x", 0)
	h.diag.all[h.uri] = []protocol.Diagnostic{old}
	h.write(false, "a\nb\nc\nd", "a\nBROKEN\nc\nd", []protocol.Diagnostic{old, errBroken})

	r := h.write(true, "a\nBROKEN\nc\nd", "a\nBROKEN\nc\nD", []protocol.Diagnostic{old, errBroken})
	if !strings.Contains(r.text, "missing return") || strings.Contains(r.text, "unused variable x") {
		t.Errorf("only the owed error is named, got:\n%s", r.text)
	}
	if !strings.Contains(r.text, "1 pre-existing issue") {
		t.Errorf("the older error is still counted, got:\n%s", r.text)
	}
}

// TestOwedDiagnostics_SeveralUnconfirmedWrites keeps the baseline from before
// the FIRST unconfirmed write, whatever later writes snapshot.
func TestOwedDiagnostics_SeveralUnconfirmedWrites(t *testing.T) {
	h := newLedgerHarness(t)
	h.write(false, "a\nb\nc\nd", "a\nBROKEN\nc\nd", []protocol.Diagnostic{errBroken})
	h.write(false, "a\nBROKEN\nc\nd", "a\nBROKEN\nC\nd", nil)
	r := h.write(true, "a\nBROKEN\nC\nd", "a\nBROKEN\nC\nD", []protocol.Diagnostic{errBroken})
	if !strings.Contains(r.text, "from your 2 previous writes") || !strings.Contains(r.text, "missing return") {
		t.Fatalf("both unconfirmed writes are accounted for, got:\n%s", r.text)
	}
}

// TestOwedDiagnostics_ResolvedBeforeConfirmationIsNotShown: an error that came
// and went while unconfirmed is not reported.
func TestOwedDiagnostics_ResolvedBeforeConfirmationIsNotShown(t *testing.T) {
	h := newLedgerHarness(t)
	h.write(false, "a\nb\nc\nd", "a\nBROKEN\nc\nd", []protocol.Diagnostic{errBroken})
	r := h.write(true, "a\nBROKEN\nc\nd", "a\nb\nc\nd", []protocol.Diagnostic{})
	if strings.Contains(r.text, "missing return") || len(r.delta.OwedErrors) != 0 {
		t.Fatalf("a resolved error is not owed, got:\n%s", r.text)
	}
}

// TestOwedDiagnostics_NeverNamedTwice: when this write's own diff already
// reports the error as new (it moved inside the lines this write touched), the
// owed block does not repeat it.
func TestOwedDiagnostics_NeverNamedTwice(t *testing.T) {
	h := newLedgerHarness(t)
	h.write(false, "a\nb\nc\nd", "a\nBROKEN\nc\nd", []protocol.Diagnostic{errBroken})
	moved := errAt("missing return", 2)
	r := h.write(true, "a\nBROKEN\nc\nd", "a\nX\nBROKEN\nc\nd", []protocol.Diagnostic{moved})
	if n := strings.Count(r.text, "missing return"); n != 1 {
		t.Fatalf("the error must be named exactly once, got %d:\n%s", n, r.text)
	}
	if len(r.delta.OwedErrors) != 0 || len(r.delta.NewErrors) != 1 {
		t.Errorf("this write's diff owns it: new=%+v owed=%+v", r.delta.NewErrors, r.delta.OwedErrors)
	}
}

type ledgerAgentKey struct{}

// TestOwedDiagnostics_PerAgent: on a shared connection, one agent's unconfirmed
// write is owed to that agent only.
func TestOwedDiagnostics_PerAgent(t *testing.T) {
	h := newLedgerHarness(t)
	ledgers := map[string]*DiagLedger{"A": NewDiagLedger(), "B": NewDiagLedger()}
	ownedBy := func(confirmed bool) WriteDeps {
		d := h.deps(confirmed)
		d.Owed = nil
		d.OwedFor = func(ctx context.Context) *DiagLedger { return ledgers[ctx.Value(ledgerAgentKey{}).(string)] }
		return d
	}
	as := func(agent string) context.Context {
		return context.WithValue(context.Background(), ledgerAgentKey{}, agent)
	}

	stale := ownedBy(false)
	b := stale.capturePreWriteBaseline(as("A"), h.uri)
	h.put("a\nBROKEN\nc\nd")
	stale.postWriteDiagnostics(as("A"), h.uri, "a\nb\nc\nd", "a\nBROKEN\nc\nd", postWriteDiagOpts{}, b)
	h.diag.all[h.uri] = []protocol.Diagnostic{errBroken}

	fresh := ownedBy(true)
	// B reads A's write, so B's write starts from the file as A left it: only
	// ledger ownership can keep A's debt away from B.
	b = fresh.capturePreWriteBaseline(as("B"), h.uri)
	r := fresh.postWriteDiagnostics(as("B"), h.uri, "a\nBROKEN\nc\nd", "a\nBROKEN\nc\nd", postWriteDiagOpts{}, b)
	if strings.Contains(r.text, "missing return") || len(r.delta.OwedErrors) != 0 {
		t.Fatalf("agent B must not be handed agent A's owed error:\n%s", r.text)
	}

	b = fresh.capturePreWriteBaseline(as("A"), h.uri)
	h.put("a\nBROKEN\nc\nDD")
	r = fresh.postWriteDiagnostics(as("A"), h.uri, "a\nBROKEN\nc\nD", "a\nBROKEN\nc\nDD", postWriteDiagOpts{}, b)
	if !strings.Contains(r.text, "missing return") {
		t.Fatalf("agent A's next confirmed write must name its owed error:\n%s", r.text)
	}
}

// TestOwedDiagnostics_FileChangedByOthersIsNotAttributed: when something other
// than the agent's writes changed the file since its unconfirmed write, an
// error present now cannot be pinned on that write, so it is not named.
func TestOwedDiagnostics_FileChangedByOthersIsNotAttributed(t *testing.T) {
	h := newLedgerHarness(t)
	h.write(false, "a\nb\nc\nd", "a\nb\nc\nd\n", nil)
	h.put("a\nPEER\nc\nd\n") // a peer's edit, with its own error
	peerErr := errAt("undefined: peerFunc", 1)
	h.diag.all[h.uri] = []protocol.Diagnostic{peerErr}

	r := h.write(true, "a\nPEER\nc\nd\n", "a\nPEER\nc\nD\n", []protocol.Diagnostic{peerErr})
	if strings.Contains(r.text, "previous write") || len(r.delta.OwedErrors) != 0 {
		t.Fatalf("an error from someone else's edit was pinned on the agent's write:\n%s", r.text)
	}
	if !strings.Contains(r.text, "1 pre-existing issue") {
		t.Errorf("the peer's error is still counted as pre-existing:\n%s", r.text)
	}
}

// TestOwedDiagnostics_PullModeNamesTheOwedError drives the pull renderer with
// a baseline that has an unconfirmed write pending, as the push tests above do
// through postWriteDiagnostics.
func TestOwedDiagnostics_PullModeNamesTheOwedError(t *testing.T) {
	h := newLedgerHarness(t)
	baseline := &diagBaseline{editedPre: []protocol.Diagnostic{errBroken}, owedWrites: 1}
	r := h.deps(true).pullDifferentialResult(context.Background(), h.uri,
		"a\nBROKEN\nc\nd", "a\nBROKEN\nc\nD", postWriteDiagOpts{}, baseline,
		pullRecordResult{hasComplete: true, complete: []protocol.Diagnostic{errBroken}})
	if !strings.Contains(r.text, "L2: missing return") || !strings.Contains(r.text, "from your previous write") {
		t.Fatalf("pull mode must name the owed error, got:\n%s", r.text)
	}
	if len(r.delta.OwedErrors) != 1 || len(r.delta.NewErrors) != 0 {
		t.Errorf("pull delta: want 1 owed and 0 new, got owed=%+v new=%+v", r.delta.OwedErrors, r.delta.NewErrors)
	}
}

func TestDiagLedger_Bounded(t *testing.T) {
	l := NewDiagLedger()
	st := fileStamp{modNano: 1, size: 1}
	for i := range maxLedgerFiles + 1 {
		l.recordUnconfirmed(fmt.Sprintf("file:///f%d.go", i), nil, st, true)
	}
	if _, _, ok := l.pending("file:///f0.go", st); ok {
		t.Error("the file waiting longest is evicted past the bound")
	}
	if _, _, ok := l.pending(fmt.Sprintf("file:///f%d.go", maxLedgerFiles), st); !ok {
		t.Error("the newest file is kept")
	}
	var nilLedger *DiagLedger
	nilLedger.recordUnconfirmed("x", nil, st, true)
	nilLedger.confirm("x")
	nilLedger.Reset()
	if _, _, ok := nilLedger.pending("x", st); ok {
		t.Error("a nil ledger records nothing")
	}
}

// TestDiagLedger_StampAndReset: an entry is trusted only at the stamp the last
// unconfirmed write left (an unstattable file is never trusted), a mismatch
// drops it for good, and Reset forgets everything.
func TestDiagLedger_StampAndReset(t *testing.T) {
	l := NewDiagLedger()
	left, other := fileStamp{modNano: 10, size: 4}, fileStamp{modNano: 11, size: 4}
	l.recordUnconfirmed("file:///a.go", nil, left, true)
	if _, _, ok := l.pending("file:///a.go", left); !ok {
		t.Fatal("an unchanged file keeps its entry")
	}
	if _, _, ok := l.pending("file:///a.go", other); ok {
		t.Fatal("a file changed since the write must not be attributed")
	}
	if _, _, ok := l.pending("file:///a.go", left); ok {
		t.Error("a mismatch drops the entry for good")
	}
	l.recordUnconfirmed("file:///gone.go", nil, fileStamp{}, true)
	if _, _, ok := l.pending("file:///gone.go", fileStamp{}); ok {
		t.Error("an entry with no stamp is never trusted")
	}
	l.recordUnconfirmed("file:///b.go", nil, left, true)
	ResetForWorkspaceMove(t.TempDir(), NewReadTracker(), NewWriteTracker(), NewUndoStore(), l)
	if _, _, ok := l.pending("file:///b.go", left); ok {
		t.Error("a workspace move forgets every owed entry")
	}
}
