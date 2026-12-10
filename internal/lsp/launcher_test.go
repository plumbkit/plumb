package lsp

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

// fakeKotlinCask lays out what `brew install --cask kotlin-lsp` does: a cask
// directory holding the kotlin-lsp.sh wrapper and (when withLauncher)
// bin/intellij-server, and a bin directory on PATH linking kotlin-lsp to the
// wrapper. It returns the PATH directory, the cask directory and the launcher.
func fakeKotlinCask(t *testing.T, withLauncher bool) (pathDir, cask, launcher string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the Homebrew cask layout relies on symlinks and execute bits")
	}
	root := t.TempDir()
	pathDir = filepath.Join(root, "bin")
	cask = filepath.Join(root, "Caskroom", "kotlin-lsp", "271", "kotlin-server-271")
	launcher = filepath.Join(cask, "bin", "intellij-server")
	for _, d := range []string{pathDir, filepath.Dir(launcher)} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	writeExec(t, filepath.Join(cask, "kotlin-lsp.sh"))
	if withLauncher {
		writeExec(t, launcher)
	}
	if err := os.Symlink(filepath.Join(cask, "kotlin-lsp.sh"), filepath.Join(pathDir, "kotlin-lsp")); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", pathDir)
	return pathDir, cask, launcher
}

func writeExec(t *testing.T, path string) {
	t.Helper()
	if err := os.WriteFile(path, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
}

func sameFile(t *testing.T, got, want string) bool {
	t.Helper()
	a, err1 := os.Stat(got)
	b, err2 := os.Stat(want)
	return err1 == nil && err2 == nil && os.SameFile(a, b)
}

// The wrapper on PATH resolves to the launcher beside it: no deprecation
// warning, same server.
func TestResolveCommand_WrapperResolvesToItsLauncher(t *testing.T) {
	_, _, launcher := fakeKotlinCask(t, true)
	if got := ResolveCommand("kotlin-lsp"); !sameFile(t, got, launcher) {
		t.Errorf("ResolveCommand(kotlin-lsp) = %q, want the launcher %q", got, launcher)
	}
}

// No launcher beside the wrapper (another layout): the wrapper runs as before.
func TestResolveCommand_WrapperWithoutALauncherIsKept(t *testing.T) {
	fakeKotlinCask(t, false)
	if got := ResolveCommand("kotlin-lsp"); got != "kotlin-lsp" {
		t.Errorf("got %q, want the wrapper kept", got)
	}
}

// A launcher without an execute bit is not one.
func TestResolveCommand_NonExecutableLauncherIsSkipped(t *testing.T) {
	_, _, launcher := fakeKotlinCask(t, true)
	if err := os.Chmod(launcher, 0o644); err != nil {
		t.Fatal(err)
	}
	if got := ResolveCommand("kotlin-lsp"); got != "kotlin-lsp" {
		t.Errorf("got %q, want the wrapper kept", got)
	}
}

// JetBrains remove the wrapper: the link dangles (or is gone), and the
// successor on PATH is used. Without one, the language reads as not installed.
func TestResolveCommand_WrapperGoneFallsBackToTheSuccessor(t *testing.T) {
	pathDir, cask, _ := fakeKotlinCask(t, true)
	if err := os.Remove(filepath.Join(cask, "kotlin-lsp.sh")); err != nil {
		t.Fatal(err)
	}
	if got := ResolveCommand("kotlin-lsp"); got != "kotlin-lsp" {
		t.Fatalf("no wrapper and no successor: got %q", got)
	}
	successor := filepath.Join(pathDir, "intellij-server")
	writeExec(t, successor)
	if got := ResolveCommand("kotlin-lsp"); !sameFile(t, got, successor) {
		t.Errorf("got %q, want the successor on PATH", got)
	}
}

// Anything but the bare default name is launched as configured.
func TestResolveCommand_OtherCommandsUnchanged(t *testing.T) {
	pathDir, _, _ := fakeKotlinCask(t, true)
	for _, cmd := range []string{"gopls", filepath.Join(pathDir, "kotlin-lsp"), ""} {
		if got := ResolveCommand(cmd); got != cmd {
			t.Errorf("ResolveCommand(%q) = %q, want it unchanged", cmd, got)
		}
	}
}

// The Supervisor spawns what ResolveCommand names, resolved at spawn time: the
// cask gains its launcher only AFTER the Supervisor is built (a cask upgraded
// while the daemon runs), and the next spawn still uses it. A Supervisor that
// resolved once at construction would keep spawning the deprecated wrapper.
func TestSupervisor_SpawnsTheResolvedLauncher(t *testing.T) {
	pathDir, cask, _ := fakeKotlinCask(t, false)
	s := NewSupervisor("kotlin-lsp", []string{"--stdio"}, nil, SupervisorOptions{})
	// No launcher yet: the first spawn runs the wrapper (the control, and what a
	// Supervisor that resolved once and cached the answer would keep running).
	if first := s.newCommand(t.Context()); !sameFile(t, first.Path, filepath.Join(pathDir, "kotlin-lsp")) {
		t.Fatalf("before the launcher exists: spawns %q, want the wrapper", first.Path)
	}
	launcher := filepath.Join(cask, "bin", "intellij-server")
	writeExec(t, launcher)
	cmd := s.newCommand(t.Context())
	if !sameFile(t, cmd.Path, launcher) {
		t.Errorf("spawns %q, want the launcher %q", cmd.Path, launcher)
	}
	if len(cmd.Args) != 2 || cmd.Args[1] != "--stdio" {
		t.Errorf("args = %q, want the configured ones", cmd.Args)
	}
}
