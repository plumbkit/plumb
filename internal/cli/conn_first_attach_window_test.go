package cli

import (
	"context"
	"encoding/json"
	"path/filepath"
	"slices"
	"testing"

	"github.com/plumbkit/plumb/internal/paths"
)

// firstAttachProject is a project config that differs from the global one in a
// key each per-call resolver reads. Every key is one a project may set without
// a trust grant, so the config applies as written.
const firstAttachProject = `[edits]
strict = true
relay_write_diff = true
[history]
sensitive_globs = ["*.vault"]
[collab]
hint_budget_bytes = 123
[[command]]
name = "gen"
exec = ["go", "generate"]
`

// A first attach publishes the pin and only then applies the project's config
// (attachWorkspacePin, then applyProjectConfig). A call landing in between ran
// under the global blocks as though they were the project's: the project's
// strict mode was skipped, and its history globs, collab budget and
// [[command]] allow-list ignored. The per-call resolvers key on the root the
// config was LOADED for, so such a call reads the project from disk until the
// apply lands.
//
// beforeConfigCommit is the seam that holds the apply exactly there: after the
// pin is published and the project config loaded, before it is swapped in. The
// racing call runs on its own goroutine and is awaited through a channel, so
// the ordering is fixed with no sleep.
func TestFirstAttachWindow_ACallRacingTheAttachIsHeldToTheProjectsConfig(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	s := newUnattachedSession(t)

	root := paths.Canonical(t.TempDir())
	mkTestFile(t, filepath.Join(root, "go.mod"), "module x\n")
	src := filepath.Join(root, "main.go")
	mkTestFile(t, src, "package main\n")
	writeProjectConfig(t, root, firstAttachProject)

	probes := map[string]func(ctx context.Context) bool{
		"write settings: strict":     func(ctx context.Context) bool { return s.writeSettingsFor(ctx).Strict },
		"write settings: relay diff": func(ctx context.Context) bool { return s.writeSettingsFor(ctx).RelayDiff },
		"landing guards: strict":     func(ctx context.Context) bool { st, _ := s.landingGuardsFor(ctx, src); return st },
		"history config: globs": func(context.Context) bool {
			return slices.Contains(s.historyConfigFor(root).SensitiveGlobs, "*.vault")
		},
		"collab policy: hint budget": func(ctx context.Context) bool { return s.collabPolicyFor(ctx).HintBudgetBytes == 123 },
		"project view: [[command]]":  func(ctx context.Context) bool { v, _ := s.projectViewFor(ctx); return v.projectCommands },
	}
	inWindow := map[string]bool{}
	windowOpen := false
	s.beforeConfigCommit = func() {
		s.beforeConfigCommit = nil
		// The window really is open: the pin is published, no config is applied.
		windowOpen = s.workspace() == root && s.view().configRoot == ""
		done := make(chan struct{})
		go func() { // the racing call
			defer close(done)
			for name, probe := range probes {
				inWindow[name] = probe(context.Background())
			}
		}()
		<-done
	}

	raw, err := json.Marshal(map[string]string{"file_path": src})
	if err != nil {
		t.Fatal(err)
	}
	s.onBeforeTool(context.Background(), "edit_file", raw)

	if !windowOpen {
		t.Fatal("setup: the seam did not run with the pin published and no config applied, so nothing was tested")
	}
	if got := s.view().configRoot; got != root {
		t.Fatalf("control: the project config was never applied (configRoot %q, want %q)", got, root)
	}
	for name, probe := range probes {
		if !inWindow[name] {
			t.Errorf("%s: a call racing the first attach was not held to the project's config", name)
		}
		// Control: once the apply lands the same call answers the same.
		if !probe(context.Background()) {
			t.Errorf("control, %s: after the apply the call is not held to the project's config", name)
		}
	}
}
