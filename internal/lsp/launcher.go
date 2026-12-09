package lsp

import (
	"os"
	"os/exec"
	"path/filepath"

	"github.com/plumbkit/plumb/internal/paths"
)

// launcher.go — the command plumb actually spawns for a language server.
//
// A server sometimes reaches PATH only through a wrapper its vendor has since
// deprecated. JetBrains' kotlin-lsp is the case today: Homebrew links
// `kotlin-lsp` to `kotlin-lsp.sh`, which prints a deprecation warning on every
// start and execs `bin/intellij-server` beside it, and which JetBrains say will
// be removed. The default config keeps naming the wrapper (the only name on
// PATH), and ResolveCommand launches what it wraps, so the warning goes and
// the wrapper's removal does not take the language with it.

// launcherShim describes a deprecated wrapper: the launcher it execs, relative
// to the wrapper's own (symlink-resolved) directory, and the name to look for
// on PATH once the wrapper is gone.
type launcherShim struct {
	beside   string
	fallback string
}

// launcherShims is keyed by the wrapper's command name as configured. Only the
// bare default name is rewritten: a command the user spelt as a path, or any
// other name, is launched exactly as given.
var launcherShims = map[string]launcherShim{
	"kotlin-lsp": {beside: filepath.Join("bin", "intellij-server"), fallback: "intellij-server"},
}

// ResolveCommand returns the command to spawn for a configured one: the
// launcher a known deprecated wrapper execs when it sits beside the wrapper,
// the wrapper's successor on PATH when the wrapper is gone, and otherwise the
// command unchanged (so a missing server still reads as not installed). The
// Supervisor resolves on every spawn, so a restart after `brew upgrade` (which
// removes the old Caskroom directory) finds the new launcher.
func ResolveCommand(command string) string {
	shim, ok := launcherShims[command]
	if !ok {
		return command
	}
	if path, err := exec.LookPath(command); err == nil {
		// LookPath found it, so the wrapper exists and Canonical resolves the
		// whole link chain to the script inside the cask.
		if launcher := filepath.Join(filepath.Dir(paths.Canonical(path)), shim.beside); isExecutableFile(launcher) {
			return launcher
		}
		return command
	}
	if path, err := exec.LookPath(shim.fallback); err == nil {
		return path
	}
	return command
}

// isExecutableFile reports whether path is a regular file with an execute bit.
func isExecutableFile(path string) bool {
	fi, err := os.Stat(path)
	return err == nil && fi.Mode().IsRegular() && fi.Mode().Perm()&0o111 != 0
}
