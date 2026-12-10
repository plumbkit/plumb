package tui

import (
	"os"
	"path/filepath"
	"testing"
)

// A Kotlin install whose deprecated `kotlin-lsp` wrapper is gone but whose
// launcher is on PATH is not dormant: the pool spawns the launcher.
func TestLSPOnPath_FindsTheLauncherWhenTheWrapperIsGone(t *testing.T) {
	dir := t.TempDir()
	launcher := filepath.Join(dir, "intellij-server")
	if err := os.WriteFile(launcher, []byte("#!/bin/sh\n"), 0o755); err != nil { //nolint:gosec // G306: the fake launcher must be executable
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	if !lspOnPath("kotlin-lsp") {
		t.Error("kotlin-lsp reads as missing although its launcher is on PATH")
	}
	if lspOnPath("no-such-server") {
		t.Error("an absent server reads as installed")
	}
}
