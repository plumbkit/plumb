//go:build integration

package tools_test

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/plumbkit/plumb/internal/lsp/adapters/zig"
	"github.com/plumbkit/plumb/internal/lsp/jsonrpc"
	"github.com/plumbkit/plumb/internal/lsp/protocol"
	"github.com/plumbkit/plumb/internal/tools"
)

// startZLSAdapter spawns zls over ws and returns a ready adapter, skipping the test
// when zls is not installed.
func startZLSAdapter(t *testing.T, ws string) *zig.Adapter {
	t.Helper()
	bin, err := exec.LookPath("zls")
	if err != nil {
		t.Skip("zls not found on PATH")
	}
	cmd := exec.Command(bin)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal("stdin pipe:", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal("stdout pipe:", err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal("start zls:", err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})
	conn := jsonrpc.NewConn(stdout, stdin)
	t.Cleanup(func() { _ = conn.Close() })

	ad := zig.New(conn)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	if _, err := ad.Initialize(ctx, zig.DefaultInitParams(protocol.FileURI(ws))); err != nil {
		t.Fatal("initialize:", err)
	}
	if err := ad.Initialized(ctx); err != nil {
		t.Fatal("initialized:", err)
	}
	return ad
}

// TestIntegration_FindReferences_OverlappingCallsOnZLSNeverLoseTheirDocument runs
// the overlap that used to break find_references against a real zls: several calls
// at once on one file, half by symbol name and half by position. zls answers a
// document it does not hold with nothing, so a call whose document another call had
// just closed read as a symbol that does not exist, or a position with no
// references. Every call must find the symbol it asked about, every time.
func TestIntegration_FindReferences_OverlappingCallsOnZLSNeverLoseTheirDocument(t *testing.T) {
	ws := t.TempDir()
	path := filepath.Join(ws, "main.zig")
	const src = "pub fn foo() void {}\npub fn bar() void {\n    foo();\n}\n"
	if err := os.WriteFile(path, []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	refs := tools.NewFindReferences(startZLSAdapter(t, ws), nil, time.Minute, 30*time.Second)
	byName := navArgs(t, map[string]any{"uri": path, "symbol_name": "foo"})
	byPosition := navArgs(t, map[string]any{"uri": path, "line": 0, "character": 8})

	// zls answers nothing until it has loaded the file; wait for the first real answer.
	if out, err := runNavUntil(t, func(ctx context.Context) (string, error) {
		return refs.Execute(ctx, byName)
	}, time.Now().Add(60*time.Second)); err != nil || !strings.Contains(out, "reference") {
		t.Fatalf("warm-up find_references: out=%q err=%v, want foo's references", out, err)
	}

	const workers, rounds = 8, 100
	var (
		mu    sync.Mutex
		wrong []string
		wg    sync.WaitGroup
	)
	for w := range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			args, kind := byPosition, "by position"
			if w%2 == 0 {
				args, kind = byName, "by name"
			}
			for r := range rounds {
				ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
				out, err := refs.Execute(ctx, args)
				cancel()
				if err == nil && strings.Contains(out, "reference(s) to symbol") {
					continue
				}
				mu.Lock()
				wrong = append(wrong, fmt.Sprintf("worker %d round %d (%s): out=%q err=%v", w, r, kind, out, err))
				mu.Unlock()
			}
		}()
	}
	wg.Wait()

	if len(wrong) > 0 {
		shown := wrong[:min(len(wrong), 5)]
		t.Fatalf("%d of %d overlapping calls did not find foo's references (a document closed under them); first:\n%s",
			len(wrong), workers*rounds, strings.Join(shown, "\n"))
	}
}
