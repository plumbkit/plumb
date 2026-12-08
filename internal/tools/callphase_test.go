package tools

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/plumbkit/plumb/internal/callphase"
)

// edit_file times the phases it passes through, so a slow edit can say where
// its time went. The language-server phases are pinned in the next test.
func TestEditFile_TimesItsPhases(t *testing.T) {
	path := filepath.Join(t.TempDir(), "f.go")
	if err := os.WriteFile(path, []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	ctx, rec := callphase.With(context.Background())
	deps := WriteDeps{Reads: NewReadTracker(), QualityReport: func(context.Context, string) string { return "" }}
	if _, err := NewEditFile(deps).Execute(ctx, mustJSON(map[string]any{
		"file_path": path,
		"edits":     []map[string]string{{"old_string": "hello", "new_string": "world"}},
	})); err != nil {
		t.Fatal(err)
	}
	names := rec.Names()
	for _, want := range []string{
		callphase.LockWait, callphase.DirtyCheck, callphase.Undo,
		callphase.DiagWait, callphase.Render, callphase.Quality,
	} {
		if !slices.Contains(names, want) {
			t.Errorf("phase %q not timed; timed: %v", want, names)
		}
	}
}

// With a language server attached, edit_file also times the diagnostics
// snapshot before the write and the change notification after it.
func TestEditFile_TimesTheLanguageServerPhases(t *testing.T) {
	path := filepath.Join(t.TempDir(), "f.go")
	if err := os.WriteFile(path, []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	ctx, rec := callphase.With(context.Background())
	deps := WriteDeps{Diag: &scriptedDiag{}, Client: notifyFailLSP{}, Reads: NewReadTracker()}
	if _, err := NewEditFile(deps).Execute(ctx, mustJSON(map[string]any{
		"file_path": path,
		"edits":     []map[string]string{{"old_string": "hello", "new_string": "world"}},
	})); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{callphase.DiagBaseline, callphase.LSPNotify} {
		if !slices.Contains(rec.Names(), want) {
			t.Errorf("phase %q not timed; timed: %v", want, rec.Names())
		}
	}
}

// A git child run in the foreground is timed as the git phase.
func TestGit_TimesTheChild(t *testing.T) {
	requireGit(t)
	dir := gitAddDirFixture(t)
	ctx, rec := callphase.With(context.Background())
	tool := NewGit(WriteDeps{}, func() GitPolicy { return GitPolicy{} })
	raw, _ := json.Marshal(map[string]any{"subcommand": "status", "repo": dir})
	if _, err := tool.Execute(ctx, raw); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(rec.Names(), callphase.GitChild) {
		t.Errorf("git child not timed; timed: %v", rec.Names())
	}
}
