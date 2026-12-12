//go:build integration

package tools_test

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/plumbkit/plumb/internal/cache"
	"github.com/plumbkit/plumb/internal/lsp/adapters/pyright"
	"github.com/plumbkit/plumb/internal/lsp/jsonrpc"
	"github.com/plumbkit/plumb/internal/lsp/protocol"
	"github.com/plumbkit/plumb/internal/tools"
)

// startPyrightAdapter spawns a real pyright-langserver, initialised against
// rootDir, with its publishDiagnostics notifications feeding inv the way the
// daemon's pool wires them. Skips when pyright is not installed.
func startPyrightAdapter(t *testing.T, rootDir string, inv *cache.Invalidator) *pyright.Adapter {
	t.Helper()
	path, err := exec.LookPath("pyright-langserver")
	if err != nil {
		t.Skip("pyright-langserver not found on PATH — install with: npm install -g pyright")
	}
	cmd := exec.Command(path, "--stdio")
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal("stdin pipe:", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal("stdout pipe:", err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal("start pyright-langserver:", err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})
	conn := jsonrpc.NewConn(stdout, stdin)
	t.Cleanup(func() { _ = conn.Close() })

	ad := pyright.New(conn)
	ad.Subscribe(inv.Handle)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if _, err := ad.Initialize(ctx, pyright.DefaultInitParams(protocol.FileURI(rootDir))); err != nil {
		t.Fatal("initialize:", err)
	}
	if err := ad.Initialized(ctx); err != nil {
		t.Fatal("initialized:", err)
	}
	return ad
}

// TestIntegration_Diagnostics_AfterFindReferences_PyrightKeepsReportingTheError
// is the false clean end to end. pyright analyses open documents only and answers
// a didClose by publishing an empty list for the document. find_references
// closes the document it opens, so the diagnostics call that follows used to find
// the file "tracked and clean" — for a file with a type error in it.
//
// The second diagnostics call matters as much as the first: its open-and-wait
// closes the document too, and the file must not look clean to the call after.
func TestIntegration_Diagnostics_AfterFindReferences_PyrightKeepsReportingTheError(t *testing.T) {
	ws := t.TempDir()
	path := filepath.Join(ws, "m.py")
	if err := os.WriteFile(path, []byte("def f() -> int:\n    return \"oops\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	inv := newTestInvalidator(t)
	ad := startPyrightAdapter(t, ws, inv)
	refs := tools.NewFindReferences(ad, nil, time.Minute, 30*time.Second).WithDocumentObserver(inv)
	diag := tools.NewDiagnosticsWithOpener(inv, ad)

	out, err := runNavUntil(t, func(ctx context.Context) (string, error) {
		return refs.Execute(ctx, navArgs(t, map[string]any{"uri": path, "line": 0, "character": 4}))
	}, time.Now().Add(45*time.Second))
	if err != nil {
		t.Fatalf("find_references on f: out=%q err=%v", out, err)
	}

	for i := 1; i <= 3; i++ {
		// A later tool call finds the server's answer to the close already in: wait it out
		// rather than race it, so the first call is as deterministic as the rest.
		time.Sleep(500 * time.Millisecond)
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		got, err := diag.Execute(ctx, navArgs(t, map[string]any{"uri": path}))
		cancel()
		if err != nil {
			t.Fatalf("diagnostics call %d: %v", i, err)
		}
		if !strings.Contains(got, "not assignable") || strings.Contains(got, "No issues") {
			t.Fatalf("diagnostics call %d after find_references = %q, want the type error "+
				"(pyright clears a closed document; that empty publish is not an analysis)", i, got)
		}
	}
}
