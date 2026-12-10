package tools

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/plumbkit/plumb/internal/lsp/protocol"
	"github.com/plumbkit/plumb/internal/paths"
)

// Two calls finishing at once (parallel tool calls) sweep the same ledger: the
// entry is named by exactly one of them, never both (review of #784: 293 of
// 300 pairs named it twice when naming preceded settling).
func TestLateDiagnostics_ParallelCallsNameItOnce(t *testing.T) {
	for range 200 {
		h := lateHarness(t, []protocol.Diagnostic{errBroken})
		var wg sync.WaitGroup
		notes := make([]string, 2)
		for i := range notes {
			wg.Go(func() { notes[i] = LateDiagnosticsNote(context.Background(), h.ledger, h.diag, nil) })
		}
		wg.Wait()
		named := 0
		for _, n := range notes {
			if strings.Contains(n, "missing return") {
				named++
			}
		}
		if named != 1 {
			t.Fatalf("named by %d calls, want exactly 1: %q", named, notes)
		}
	}
}

// A diagnostics call that showed file A settles A quietly; B, which it did not
// show, is still named on that call (review of #784: any diagnostics call
// settled every entry, so B's error was never seen).
func TestLateDiagnostics_ADiagnosticsCallSettlesOnlyWhatItShowed(t *testing.T) {
	dir := t.TempDir()
	l := NewDiagLedger()
	src := &fakeCrossDiag{all: map[string][]protocol.Diagnostic{}, times: map[string]time.Time{}}
	uris := map[string]string{}
	for _, name := range []string{"a.go", "b.go"} {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte("package p\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		uri := paths.PathToURI(p)
		uris[name] = uri
		l.recordUnconfirmed(uri, nil, stampOf(uri), true)
		src.all[uri] = []protocol.Diagnostic{errAt("broken "+name, 0)}
		src.times[uri] = time.Now().Add(time.Second)
	}
	ws := func(context.Context) string { return dir }
	shown := DiagnosticsCallShows(context.Background(), json.RawMessage(`{"uris":["a.go"]}`), ws, nil)
	note := LateDiagnosticsNote(context.Background(), l, src, shown)
	if strings.Contains(note, "broken a.go") || !strings.Contains(note, "broken b.go") {
		t.Errorf("want b.go named and a.go settled quietly, got %q", note)
	}
	if !l.empty() {
		t.Error("an entry was left behind")
	}
}

func TestDiagnosticsCallShows(t *testing.T) {
	dir := t.TempDir()
	ws := func(context.Context) string { return dir }
	a := paths.PathToURI(filepath.Join(dir, "a.go"))
	b := paths.PathToURI(filepath.Join(dir, "b.go"))
	for _, tc := range []struct {
		args         string
		showA, showB bool
	}{
		{`{}`, true, true},
		{`{"uris":[]}`, true, true},
		{`{"uris":["a.go"]}`, true, false},
		{`{"uri":"` + b + `"}`, false, true},
	} {
		shown := DiagnosticsCallShows(context.Background(), json.RawMessage(tc.args), ws, nil)
		if shown(a) != tc.showA || shown(b) != tc.showB {
			t.Errorf("%s: shows a=%v b=%v, want %v %v", tc.args, shown(a), shown(b), tc.showA, tc.showB)
		}
	}
	if DiagnosticsCallShows(context.Background(), json.RawMessage(`[`), ws, nil) != nil {
		t.Error("unreadable arguments must show nothing")
	}
}

// With nothing published for the file before the write, its first publish
// lists errors that may have been there all along: the trailer says so. With a
// publish on record, it does not (the control).
func TestLateDiagnostics_ColdServerSaysTheErrorMayPredateTheWrite(t *testing.T) {
	cold := lateHarness(t, []protocol.Diagnostic{errBroken})
	if note := LateDiagnosticsNote(context.Background(), cold.ledger, cold.diag, nil); !strings.Contains(note, "may predate") {
		t.Errorf("cold server: %q", note)
	}

	warm := newLedgerHarness(t)
	warm.diag.times[warm.uri] = time.Now().Add(-time.Minute) // a clean publish before the write
	warm.put("package p\n")
	warm.write(false, "package p\n", "package p\nfunc f() int {}\n", []protocol.Diagnostic{errBroken})
	warm.diag.times[warm.uri] = time.Now().Add(time.Second)
	note := LateDiagnosticsNote(context.Background(), warm.ledger, warm.diag, nil)
	if !strings.Contains(note, "missing return") || strings.Contains(note, "may predate") {
		t.Errorf("warm server: %q", note)
	}
}

// A long or multi-line message is cut to its first line and a bounded length:
// the tools this trailer rides on keep no room for it.
func TestLateDiagnostics_MessagesAreBounded(t *testing.T) {
	long := errAt(strings.Repeat("x", 1500)+"\nsecond line", 1)
	h := lateHarness(t, []protocol.Diagnostic{long})
	note := LateDiagnosticsNote(context.Background(), h.ledger, h.diag, nil)
	if strings.Contains(note, "second line") {
		t.Errorf("the message's second line was kept")
	}
	for line := range strings.SplitSeq(note, "\n") {
		if strings.HasPrefix(line, "  L") && len(line) > maxLateMessageBytes+16 {
			t.Errorf("message line is %d bytes", len(line))
		}
	}
	if !strings.Contains(note, "xxxx") {
		t.Errorf("the message was dropped: %q", note)
	}

	// A short first line is cut at the line, not at the byte bound.
	short := lateHarness(t, []protocol.Diagnostic{errAt("missing return\nsee the spec", 1)})
	if note := LateDiagnosticsNote(context.Background(), short.ledger, short.diag, nil); !strings.Contains(note, "missing return") || strings.Contains(note, "see the spec") {
		t.Errorf("short multi-line message: %q", note)
	}
}

// Files are named oldest write first, not in path order.
func TestLateDiagnostics_OldestWriteFirst(t *testing.T) {
	dir := t.TempDir()
	l := NewDiagLedger()
	src := &fakeCrossDiag{all: map[string][]protocol.Diagnostic{}, times: map[string]time.Time{}}
	for _, name := range []string{"z.go", "a.go"} { // z written first
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte("package p\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		uri := paths.PathToURI(p)
		l.recordUnconfirmed(uri, nil, stampOf(uri), true)
		src.all[uri] = []protocol.Diagnostic{errAt("broken "+name, 0)}
		src.times[uri] = time.Now().Add(time.Second)
		time.Sleep(2 * time.Millisecond)
	}
	note := LateDiagnosticsNote(context.Background(), l, src, nil)
	if z, a := strings.Index(note, "broken z.go"), strings.Index(note, "broken a.go"); z < 0 || a < 0 || z > a {
		t.Errorf("want z.go (written first) before a.go:\n%s", note)
	}
}

// Whether the server had published for the file is read before the write: a
// publish landing after the wait gave up but before the ledger records the
// write dates from after it, and must not drop the "may predate" hedge.
func TestLateDiagnostics_ColdIsJudgedBeforeTheWrite(t *testing.T) {
	h := newLedgerHarness(t)
	h.put("package p\n")
	d := h.deps(false)
	b := d.capturePreWriteBaseline(context.Background(), h.uri)
	h.put("package p\nfunc f() int {}\n")
	h.diag.times[h.uri] = time.Now() // a publish lands between the wait and the ledger
	d.postWriteDiagnostics(context.Background(), h.uri, "package p\n", "package p\nfunc f() int {}\n", postWriteDiagOpts{}, b)
	h.diag.all[h.uri] = []protocol.Diagnostic{errBroken}
	h.diag.times[h.uri] = time.Now().Add(time.Second)
	if note := LateDiagnosticsNote(context.Background(), h.ledger, h.diag, nil); !strings.Contains(note, "may predate") {
		t.Errorf("a publish after the write made the server read as warm: %q", note)
	}
}
