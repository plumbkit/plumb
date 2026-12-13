package tools_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/plumbkit/plumb/internal/lsp/adapters/zig"
	"github.com/plumbkit/plumb/internal/lsp/jsonrpc"
	"github.com/plumbkit/plumb/internal/lsp/protocol"
	"github.com/plumbkit/plumb/internal/tools"
)

// TestFindReferences_OverlappingCallsOnALazyOpenAdapterShareTheDocument runs the
// race the reviewer found against a real lazy-open adapter (zls answers a
// document it does not hold with nothing, which reads as "no references"). Call A
// is mid-request when call B, on the same file, opens, queries and finishes. B's
// close used to reach the server then, so A's answer was built on a document the
// server had just dropped. The document is now closed once, when A — the last
// holder — ends.
func TestFindReferences_OverlappingCallsOnALazyOpenAdapterShareTheDocument(t *testing.T) {
	uri := writeZigFile(t)

	conn := jsonrpc.NewMockCaller()
	conn.HandleOK(protocol.MethodDocumentSymbols, []any{})
	started, release := make(chan struct{}), make(chan struct{})
	var requests atomic.Int32
	conn.Handle(protocol.MethodReferences, func(json.RawMessage) (any, error) {
		if requests.Add(1) == 1 { // call A's request waits; call B's answers at once
			close(started)
			<-release
		}
		return []protocol.Location{}, nil
	})
	tool := tools.NewFindReferences(zig.New(conn), nil, time.Minute, 30*time.Second)
	args, err := json.Marshal(map[string]any{"uri": uri, "line": 0, "character": 7})
	if err != nil {
		t.Fatal(err)
	}

	aDone := make(chan error, 1)
	go func() {
		_, err := tool.Execute(context.Background(), args)
		aDone <- err
	}()
	select {
	case <-started:
	case <-time.After(10 * time.Second):
		t.Fatal("call A's references request never started")
	}

	if _, err := tool.Execute(context.Background(), args); err != nil { // call B, start to finish
		t.Fatalf("call B: %v", err)
	}
	if got := countWire(conn, protocol.MethodDidClose); got != 0 {
		t.Fatalf("didClose sent %d time(s) when call B ended, with call A mid-request on the same document", got)
	}

	close(release)
	select {
	case err := <-aDone:
		if err != nil {
			t.Fatalf("call A: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("call A never finished")
	}
	if got := countWire(conn, protocol.MethodDidOpen); got != 1 {
		t.Errorf("didOpen sent %d time(s) for two overlapping calls, want 1", got)
	}
	if got := countWire(conn, protocol.MethodDidClose); got != 1 {
		t.Errorf("didClose sent %d time(s) once both calls ended, want 1", got)
	}
}

// TestFindReferences_ByNameKeepsItsDocumentAgainstAnOverlappingCall is the window
// before the references request. A call by symbol name asks for the file's symbols
// first, and used to hold nothing while it did (the adapter only made sure the
// document was open), so another call on the file, finishing in that time, closed
// it: zls answers a document it does not hold with no symbols, and a symbol that
// exists was reported as "No symbol named". The server here answers from whether
// the document is open when it replies, which is what makes the race visible
// without the timing luck a real one needs.
func TestFindReferences_ByNameKeepsItsDocumentAgainstAnOverlappingCall(t *testing.T) {
	uri := writeZigFile(t)

	conn := jsonrpc.NewMockCaller()
	started, release := make(chan struct{}), make(chan struct{})
	var symbolRequests atomic.Int32
	conn.Handle(protocol.MethodDocumentSymbols, func(json.RawMessage) (any, error) {
		if symbolRequests.Add(1) == 1 { // call A's request waits for call B to end
			close(started)
			<-release
		}
		if countWire(conn, protocol.MethodDidOpen) <= countWire(conn, protocol.MethodDidClose) {
			return []protocol.DocumentSymbol{}, nil // not open: nothing to say about it
		}
		line0 := protocol.Range{End: protocol.Position{Character: 11}}
		return []protocol.DocumentSymbol{{Name: "main", Kind: protocol.SKFunction, Range: line0, SelectionRange: line0}}, nil
	})
	conn.HandleOK(protocol.MethodReferences, []protocol.Location{})
	tool := tools.NewFindReferences(zig.New(conn), nil, time.Minute, 30*time.Second)
	byName, err := json.Marshal(map[string]any{"uri": uri, "symbol_name": "main"})
	if err != nil {
		t.Fatal(err)
	}
	byPosition, err := json.Marshal(map[string]any{"uri": uri, "line": 0, "character": 7})
	if err != nil {
		t.Fatal(err)
	}

	type outcome struct {
		out string
		err error
	}
	aDone := make(chan outcome, 1)
	go func() {
		out, err := tool.Execute(context.Background(), byName)
		aDone <- outcome{out, err}
	}()
	select {
	case <-started:
	case <-time.After(10 * time.Second):
		t.Fatal("call A's documentSymbol request never started")
	}

	if _, err := tool.Execute(context.Background(), byPosition); err != nil { // call B, start to finish
		t.Fatalf("call B: %v", err)
	}
	if got := countWire(conn, protocol.MethodDidClose); got != 0 {
		t.Fatalf("didClose sent %d time(s) when call B ended, with call A's symbol request in flight", got)
	}

	close(release)
	select {
	case a := <-aDone:
		if a.err != nil {
			t.Fatalf("call A: %v", a.err)
		}
		if strings.Contains(a.out, "No symbol named") {
			t.Fatalf("call A lost its document to call B and reported a symbol that exists as missing:\n%s", a.out)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("call A never finished")
	}
	if opens, closes := countWire(conn, protocol.MethodDidOpen), countWire(conn, protocol.MethodDidClose); opens != closes {
		t.Errorf("%d didOpen against %d didClose once both calls ended: the document was left open", opens, closes)
	}
}

func writeZigFile(t *testing.T) (uri string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "main.zig")
	if err := os.WriteFile(path, []byte("pub fn main() void {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return protocol.FileURI(path)
}

func countWire(conn *jsonrpc.MockCaller, method string) int {
	n := 0
	for _, c := range conn.Calls() {
		if c.Method == method {
			n++
		}
	}
	return n
}
