package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/plumbkit/plumb/internal/config"
	"github.com/plumbkit/plumb/internal/lsppool"
)

// Doctor and `plumb lsp enable` see the launcher the pool spawns: with the
// deprecated `kotlin-lsp` wrapper gone and `intellij-server` on PATH, Kotlin is
// installed and active.
func TestCheckLSPBinary_ReportsTheResolvedLauncher(t *testing.T) {
	dir := t.TempDir()
	launcher := filepath.Join(dir, "intellij-server")
	if err := os.WriteFile(launcher, []byte("#!/bin/sh\necho 271.0\n"), 0o755); err != nil { //nolint:gosec // G306: the fake launcher must be executable
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	got := checkLSPBinary("kotlin", config.LSPConfig{Enabled: true, Command: "kotlin-lsp"})
	if !strings.Contains(got.detail, "intellij-server") || !strings.Contains(got.detail, "(active)") {
		t.Errorf("detail = %q, want the launcher reported active", got.detail)
	}
	if !lsppool.Installed("kotlin-lsp") {
		t.Error("`plumb lsp enable` would call Kotlin uninstalled although its launcher is on PATH")
	}
	if got := checkLSPBinary("nope", config.LSPConfig{Enabled: true, Command: "no-such-server"}); !strings.Contains(got.detail, "not installed") {
		t.Errorf("absent server detail = %q, want not installed", got.detail)
	}
}
