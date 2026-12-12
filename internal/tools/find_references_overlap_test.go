package tools_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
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
	path := filepath.Join(t.TempDir(), "main.zig")
	if err := os.WriteFile(path, []byte("pub fn main() void {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	uri := protocol.FileURI(path)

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

func countWire(conn *jsonrpc.MockCaller, method string) int {
	n := 0
	for _, c := range conn.Calls() {
		if c.Method == method {
			n++
		}
	}
	return n
}
