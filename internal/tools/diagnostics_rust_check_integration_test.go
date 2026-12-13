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
	"github.com/plumbkit/plumb/internal/lsp"
	"github.com/plumbkit/plumb/internal/lsp/adapters/rust"
	"github.com/plumbkit/plumb/internal/lsp/protocol"
	"github.com/plumbkit/plumb/internal/tools"
)

// requireRustAnalyzer skips unless a usable rust-analyzer is on PATH. A rustup
// shim named rust-analyzer exits at once and would otherwise surface as a
// connection failure, so `--version` is probed first.
func requireRustAnalyzer(t *testing.T) string {
	t.Helper()
	p, err := exec.LookPath("rust-analyzer")
	if err != nil {
		t.Skip("rust-analyzer not found on PATH — install with: rustup component add rust-analyzer")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if out, err := exec.CommandContext(ctx, p, "--version").CombinedOutput(); err != nil {
		t.Skipf("rust-analyzer on PATH is not usable (likely a rustup shim): %v: %s", err, out)
	}
	return p
}

// writeBorrowCrate writes a tiny crate whose only error is a use-after-move
// (E0382), which rust-analyzer reports from its flycheck run rather than from
// the syntax pass, and returns its lib.rs path.
func writeBorrowCrate(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "src"), 0o755); err != nil {
		t.Fatal(err)
	}
	cargo := "[package]\nname = \"borrow-fixture\"\nversion = \"0.1.0\"\nedition = \"2021\"\n\n[lib]\npath = \"src/lib.rs\"\n"
	lib := "pub fn take(s: String) -> usize {\n    let moved = s;\n    let n = moved.len() + s.len(); // E0382: use of moved value `s`\n    n\n}\n"
	if err := os.WriteFile(filepath.Join(dir, "Cargo.toml"), []byte(cargo), 0o644); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "src", "lib.rs")
	if err := os.WriteFile(path, []byte(lib), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

// TestIntegration_RustAnalyzerBorrowErrorIsNotCleanWhileCargoCheckRuns is the
// real-server regression test for the flycheck false clean: rust-analyzer
// publishes an empty report when the document opens, then runs `cargo check` and
// publishes the borrow error about a second later. A diagnostics call made in
// that window must not answer "clean"; it waits for the check and reports the
// error, which is what the old settle rule failed to do.
func TestIntegration_RustAnalyzerBorrowErrorIsNotCleanWhileCargoCheckRuns(t *testing.T) {
	bin := requireRustAnalyzer(t)
	path := writeBorrowCrate(t)
	ws := filepath.Dir(filepath.Dir(path))

	ad := rust.New(spawnServer(t, exec.Command(bin)))
	store := cache.New(5*time.Minute, 0)
	t.Cleanup(store.Close)
	inv := cache.NewInvalidator(store).WithSettling(200*time.Millisecond, 2*time.Second)
	var tracker lsp.ProgressTracker
	ad.Subscribe(inv.Handle)
	ad.Subscribe(tracker.Handle)

	ctx, cancel := context.WithTimeout(context.Background(), 180*time.Second)
	defer cancel()
	if _, err := ad.Initialize(ctx, rust.DefaultInitParams(protocol.FileURI(ws))); err != nil {
		t.Fatal("initialize:", err)
	}
	if err := ad.Initialized(ctx); err != nil {
		t.Fatal("initialized:", err)
	}

	src, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	uri := protocol.FileURI(path)
	if err := ad.DidOpen(ctx, protocol.DidOpenTextDocumentParams{TextDocument: protocol.TextDocumentItem{
		URI: uri, LanguageID: "rust", Version: 1, Text: string(src),
	}}); err != nil {
		t.Fatal("didOpen:", err)
	}

	diag := tools.NewDiagnosticsWithOpener(inv, ad).WithLSPCheck(func(string) bool { return tracker.CheckActive() })
	deadline := time.Now().Add(150 * time.Second)
	for {
		if time.Now().After(deadline) {
			t.Fatalf("rust-analyzer never published an empty report with a cargo check in flight (tracked=%v, checks=%v)",
				inv.Tracked(uri), tracker.CheckActive())
		}
		if inv.Tracked(uri) && len(inv.Diagnostics(uri)) == 0 && tracker.CheckActive() {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	out := execDiagnostics(t, diag, map[string]any{"uri": path})
	if strings.Contains(out, "No issues") || strings.Contains(out, "tracked and clean") {
		t.Fatalf("diagnostics called while cargo check was in flight read the file as clean:\n%s", out)
	}
	if !strings.Contains(out, "moved value") {
		t.Fatalf("diagnostics did not report the borrow error the check found:\n%s", out)
	}
}
