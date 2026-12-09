package cli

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
func TestResolveLSPCommand_WrapperResolvesToItsLauncher(t *testing.T) {
	_, _, launcher := fakeKotlinCask(t, true)
	if got := resolveLSPCommand("kotlin-lsp"); !sameFile(t, got, launcher) {
		t.Errorf("resolveLSPCommand(kotlin-lsp) = %q, want the launcher %q", got, launcher)
	}
}

// No launcher beside the wrapper (another layout): the wrapper runs as before.
func TestResolveLSPCommand_WrapperWithoutALauncherIsKept(t *testing.T) {
	fakeKotlinCask(t, false)
	if got := resolveLSPCommand("kotlin-lsp"); got != "kotlin-lsp" {
		t.Errorf("got %q, want the wrapper kept", got)
	}
}

// A launcher without an execute bit is not one.
func TestResolveLSPCommand_NonExecutableLauncherIsSkipped(t *testing.T) {
	_, _, launcher := fakeKotlinCask(t, true)
	if err := os.Chmod(launcher, 0o644); err != nil {
		t.Fatal(err)
	}
	if got := resolveLSPCommand("kotlin-lsp"); got != "kotlin-lsp" {
		t.Errorf("got %q, want the wrapper kept", got)
	}
}

// JetBrains remove the wrapper: the link dangles (or is gone), and the
// successor on PATH is used. Without one, the language reads as not installed.
func TestResolveLSPCommand_WrapperGoneFallsBackToTheSuccessor(t *testing.T) {
	pathDir, cask, _ := fakeKotlinCask(t, true)
	if err := os.Remove(filepath.Join(cask, "kotlin-lsp.sh")); err != nil {
		t.Fatal(err)
	}
	if got := resolveLSPCommand("kotlin-lsp"); got != "kotlin-lsp" || lspInstalled("kotlin-lsp") {
		t.Fatalf("no wrapper and no successor: got %q, installed %v", got, lspInstalled("kotlin-lsp"))
	}
	successor := filepath.Join(pathDir, "intellij-server")
	writeExec(t, successor)
	if got := resolveLSPCommand("kotlin-lsp"); !sameFile(t, got, successor) {
		t.Errorf("got %q, want the successor on PATH", got)
	}
	if !lspInstalled("kotlin-lsp") {
		t.Error("the language reads as uninstalled although its successor is on PATH")
	}
}

// Anything but the bare default name is launched as configured.
func TestResolveLSPCommand_OtherCommandsUnchanged(t *testing.T) {
	pathDir, _, _ := fakeKotlinCask(t, true)
	for _, cmd := range []string{"gopls", filepath.Join(pathDir, "kotlin-lsp"), ""} {
		if got := resolveLSPCommand(cmd); got != cmd {
			t.Errorf("resolveLSPCommand(%q) = %q, want it unchanged", cmd, got)
		}
	}
}
