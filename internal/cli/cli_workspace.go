package cli

import (
	"context"
	"fmt"
	"os"
	"path/filepath"

	"github.com/plumbkit/plumb/internal/config"
	"github.com/plumbkit/plumb/internal/lsppool"
	"github.com/plumbkit/plumb/internal/paths"
)

// resolveCLIWorkspace resolves start to the same workspace root the daemon
// would use, without acquiring or starting a language server. If no project
// marker exists, it returns start unchanged so explicit non-project inspection
// paths keep their current behaviour.
func resolveCLIWorkspace(start string, cfg config.Config) (string, error) {
	root, _, err := resolveCLIWorkspaceDetailed(start, cfg)
	return root, err
}

// resolveCLIWorkspaceDetailed resolves start like resolveCLIWorkspace and
// additionally reports whether the daemon would actually ATTACH there.
// attachable is false for a path that resolved only because Detect found no
// marker and start was echoed back unchanged (no .plumb/, no language root
// marker, no .git/ above) — the daemon refuses such a path with "cannot
// determine workspace root" unless [workspace].auto_attach is enabled (then it
// synthesises a root). `config show` uses this to flag a path the daemon would
// reject instead of printing a misleading ✓; the optimistic root is still
// returned so the inspection use-case keeps working.
func resolveCLIWorkspaceDetailed(start string, cfg config.Config) (root string, attachable bool, err error) {
	if start == "" {
		cwd, gerr := os.Getwd()
		if gerr != nil {
			return "", false, fmt.Errorf("getwd: %w", gerr)
		}
		start = cwd
	}
	abs, err := filepath.Abs(start)
	if err != nil {
		return "", false, fmt.Errorf("resolving workspace path %s: %w", start, err)
	}
	info, err := os.Stat(abs)
	if err != nil {
		return "", false, fmt.Errorf("stat workspace path %s: %w", abs, err)
	}
	if !info.IsDir() {
		abs = filepath.Dir(abs)
	}
	resolved, _, derr := lsppool.New(context.Background(), cfg).Detect(abs)
	if derr != nil {
		// No marker found. The directory the user named IS the answer here — only
		// canonicalised, so the CLI (stats, config show, trust, run_task) keys on
		// the same spelling the daemon's rows do (issue #263).
		//
		// Deliberately NOT SynthesiseRoot. The original reason — it had no $HOME
		// guard where Detect did, so under a dotfiles repo `plumb config unset
		// --workspace ~/scratch` would have edited $HOME/.plumb/config.toml — no
		// longer applies: SynthesiseRoot now carries the same guard and its walk
		// stops at $HOME, so on this branch the two agree almost everywhere. The
		// reasons that remain: (1) the CLI's markerless contract is "the
		// directory the user NAMED", not "whatever the daemon's auto_attach
		// fallback would synthesise" — the daemon only synthesises when
		// auto_attach is on, and this branch is precisely where the default
		// config leaves it with no root at all; and (2) SynthesiseRoot's
		// non-explicit mode refuses a $HOME seed outright, which would turn
		// `plumb config show --workspace ~` into an empty answer for an
		// inspection command that must be able to name any directory
		// (TestResolveCLIWorkspaceDetailed_HomeItselfIsInspectable pins this).
		return paths.Canonical(abs), cfg.Workspace.AutoAttach, nil
	}
	return resolved, true, nil
}
