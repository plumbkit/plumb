package tools

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/plumbkit/plumb/internal/lsp/protocol"
)

// ledgerHarness drives the same file through writes whose post-write pass is
// either unconfirmed (the wait is disabled, as when it expires) or confirmed,
// sharing one diagnostics source and one owed ledger.
type ledgerHarness struct {
	t      *testing.T
	uri    string
	diag   *fakeCrossDiag
	ledger *DiagLedger
}

func newLedgerHarness(t *testing.T) *ledgerHarness {
	t.Helper()
	return &ledgerHarness{
		t:      t,
		uri:    "file:///ws/edited.go",
		diag:   &fakeCrossDiag{all: map[string][]protocol.Diagnostic{}, times: map[string]time.Time{}},
		ledger: NewDiagLedger(),
	}
}

func (h *ledgerHarness) deps(confirmed bool) WriteDeps {
	d := WriteDeps{Diag: h.diag, Owed: h.ledger, WorkspaceFn: func(context.Context) string { return "/ws" }}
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

// TestOwedDiagnostics_LateErrorIsNamedOnTheNextConfirmedWrite is the PLAN-590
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
	if strings.Contains(r.text, "BROKEN") || len(r.delta.OwedErrors) != 0 {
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
	stale.postWriteDiagnostics(as("A"), h.uri, "a\nb\nc\nd", "a\nBROKEN\nc\nd", postWriteDiagOpts{}, b)
	h.diag.all[h.uri] = []protocol.Diagnostic{errBroken}

	fresh := ownedBy(true)
	b = fresh.capturePreWriteBaseline(as("B"), h.uri)
	r := fresh.postWriteDiagnostics(as("B"), h.uri, "a\nBROKEN\nc\nd", "a\nBROKEN\nc\nD", postWriteDiagOpts{}, b)
	if strings.Contains(r.text, "BROKEN") {
		t.Fatalf("agent B must not be handed agent A's owed error:\n%s", r.text)
	}

	b = fresh.capturePreWriteBaseline(as("A"), h.uri)
	r = fresh.postWriteDiagnostics(as("A"), h.uri, "a\nBROKEN\nc\nD", "a\nBROKEN\nc\nDD", postWriteDiagOpts{}, b)
	if !strings.Contains(r.text, "missing return") {
		t.Fatalf("agent A's next confirmed write must name its owed error:\n%s", r.text)
	}
}

func TestDiagLedger_Bounded(t *testing.T) {
	l := NewDiagLedger()
	for i := range maxLedgerFiles + 1 {
		l.recordUnconfirmed(fmt.Sprintf("file:///f%d.go", i), nil)
	}
	if _, _, ok := l.pending("file:///f0.go"); ok {
		t.Error("the file waiting longest is evicted past the bound")
	}
	if _, _, ok := l.pending(fmt.Sprintf("file:///f%d.go", maxLedgerFiles)); !ok {
		t.Error("the newest file is kept")
	}
	var nilLedger *DiagLedger
	nilLedger.recordUnconfirmed("x", nil)
	nilLedger.confirm("x")
	if _, _, ok := nilLedger.pending("x"); ok {
		t.Error("a nil ledger records nothing")
	}
}
