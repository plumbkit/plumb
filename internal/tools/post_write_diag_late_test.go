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

// lateHarness: one unconfirmed write whose publish lands after it returned.
func lateHarness(t *testing.T, publish []protocol.Diagnostic) *ledgerHarness {
	t.Helper()
	h := newLedgerHarness(t)
	h.put("package p\n")
	h.write(false, "package p\n", "package p\nfunc f() int {}\n", publish)
	h.diag.times[h.uri] = time.Now().Add(time.Second) // published after the wait gave up
	return h
}

func TestLateDiagnostics_DeliveredOnTheNextCallOfAnyTool_Once(t *testing.T) {
	h := lateHarness(t, []protocol.Diagnostic{errBroken})
	note := LateDiagnosticsNote(context.Background(), h.ledger, h.diag, nil)
	if !strings.Contains(note, "missing return") || !strings.Contains(note, h.path) || !strings.Contains(note, "L2:") {
		t.Fatalf("late error not delivered: %q", note)
	}
	if again := LateDiagnosticsNote(context.Background(), h.ledger, h.diag, nil); again != "" {
		t.Errorf("delivered twice: %q", again)
	}
	// Settled: the next write to the file starts from the live state.
	if _, _, ok := h.ledger.pending(h.uri, stampOf(h.uri)); ok {
		t.Error("the entry survived its delivery")
	}
}

func TestLateDiagnostics_WaitsForAPublishNewerThanTheWrite(t *testing.T) {
	h := lateHarness(t, []protocol.Diagnostic{errBroken})
	h.diag.times[h.uri] = time.Now().Add(-time.Hour) // only an old publish so far
	if note := LateDiagnosticsNote(context.Background(), h.ledger, h.diag, nil); note != "" {
		t.Fatalf("named an error from a publish older than the write: %q", note)
	}
	h.diag.times[h.uri] = time.Now().Add(time.Second)
	if note := LateDiagnosticsNote(context.Background(), h.ledger, h.diag, nil); !strings.Contains(note, "missing return") {
		t.Errorf("not delivered once the publish arrived: %q", note)
	}
}

func TestLateDiagnostics_CleanPublishAndSilentSettleQuietly(t *testing.T) {
	for _, tc := range []struct {
		name    string
		publish []protocol.Diagnostic
		shown   func(string) bool
	}{
		{"clean publish", []protocol.Diagnostic{}, nil},
		{"diagnostics tool just showed it", []protocol.Diagnostic{errBroken}, func(string) bool { return true }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := lateHarness(t, tc.publish)
			if note := LateDiagnosticsNote(context.Background(), h.ledger, h.diag, tc.shown); note != "" {
				t.Errorf("note = %q, want silence", note)
			}
			if !h.ledger.empty() {
				t.Error("the entry was not settled")
			}
		})
	}
}

func TestLateDiagnostics_PreExistingErrorIsNotNews(t *testing.T) {
	h := newLedgerHarness(t)
	old := errAt("undefined: x", 5)
	h.diag.all[h.uri] = []protocol.Diagnostic{old}
	h.put("package p\n")
	h.write(false, "package p\n", "package p\n// edit\n", []protocol.Diagnostic{old})
	h.diag.times[h.uri] = time.Now().Add(time.Second)
	if note := LateDiagnosticsNote(context.Background(), h.ledger, h.diag, nil); note != "" {
		t.Errorf("an error from before the write was reported as late: %q", note)
	}
}

func TestLateDiagnostics_FileChangedSinceIsNotAttributed(t *testing.T) {
	h := lateHarness(t, []protocol.Diagnostic{errBroken})
	h.put("package p\n// someone else\n")
	if note := LateDiagnosticsNote(context.Background(), h.ledger, h.diag, nil); note != "" {
		t.Errorf("blamed the agent's write for a file someone else changed: %q", note)
	}
	if !h.ledger.empty() {
		t.Error("the stale entry was kept")
	}
}

func TestLateDiagnostics_NotDeliveredToAnotherAgent(t *testing.T) {
	h := lateHarness(t, []protocol.Diagnostic{errBroken})
	if note := LateDiagnosticsNote(context.Background(), NewDiagLedger(), h.diag, nil); note != "" {
		t.Errorf("another agent's ledger delivered it: %q", note)
	}
}

// Five files owe errors at once: three are named, the other two wait for the
// next call rather than being dropped.
func TestLateDiagnostics_BoundedAndTheRestFollow(t *testing.T) {
	dir := t.TempDir()
	l := NewDiagLedger()
	src := &fakeCrossDiag{all: map[string][]protocol.Diagnostic{}, times: map[string]time.Time{}}
	for i := range 5 {
		p := filepath.Join(dir, fmt.Sprintf("f%d.go", i))
		if err := os.WriteFile(p, []byte("package p\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		uri := paths.PathToURI(p)
		l.recordUnconfirmed(uri, nil, stampOf(uri), true)
		src.all[uri] = []protocol.Diagnostic{errAt(fmt.Sprintf("broken %d", i), 0)}
		src.times[uri] = time.Now().Add(time.Second)
	}
	first := LateDiagnosticsNote(context.Background(), l, src, nil)
	if n := strings.Count(first, "after your write"); n != maxLateFiles {
		t.Fatalf("first trailer names %d files, want %d:\n%s", n, maxLateFiles, first)
	}
	second := LateDiagnosticsNote(context.Background(), l, src, nil)
	if n := strings.Count(second, "after your write"); n != 5-maxLateFiles {
		t.Errorf("second trailer names %d files, want the remaining %d:\n%s", n, 5-maxLateFiles, second)
	}
}
