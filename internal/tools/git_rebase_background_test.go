//go:build unix

package tools

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/plumbkit/plumb/internal/toolerror"
)

// TestGit_BackgroundRebaseConflictStopRecordsTheMover: a rebase whose
// pre-rebase hook outlives the foreground deadline finishes in the background;
// when it stops on a conflict there, the finisher records the HEAD move just as
// a foreground stop does.
func TestGit_BackgroundRebaseConflictStopRecordsTheMover(t *testing.T) {
	repo, base, _ := conflictRepo(t)
	gwGit(t, repo, "config", "--unset", "core.editor")
	hooks := filepath.Join(repo, ".git", "hooks")
	gwGit(t, repo, "config", "core.hooksPath", hooks)
	if err := os.WriteFile(filepath.Join(hooks, "pre-rebase"), []byte("#!/bin/sh\nsleep 3\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	gwGit(t, repo, "switch", "-q", "topic")
	root, err := findGitRoot(repo)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		_ = waitGitBackground(ctx, root)
		gitBackgroundOps.Delete(root)
	})
	tool := func(id, name string) *Git {
		return NewGit(
			WriteDeps{WorkspaceFn: func(context.Context) string { return repo }},
			func() GitPolicy {
				return GitPolicy{AllowWrites: true, AllowDestructive: true, WriteTimeout: 30 * time.Second, DetachAfter: testDetachAfter}
			},
		).WithSession(func() string { return id }, func() string { return name })
	}
	sessA, sessB := tool("sess-a", "amber-fox"), tool("sess-b", "blue-heron")
	for _, s := range []*Git{sessA, sessB} {
		if _, err := callGit(t, s, map[string]any{"subcommand": "status"}); err != nil {
			t.Fatalf("baseline status: %v", err)
		}
	}
	out, err := callGit(t, sessA, map[string]any{"subcommand": "rebase", "args": []string{base}, "confirm": true})
	if err != nil || !strings.Contains(out, "STILL RUNNING") {
		t.Fatalf("want the rebase detached into the background, got %v:\n%s", err, out)
	}
	waitBackground(t, root)
	if unmerged := gwGit(t, repo, "diff", "--name-only", "--diff-filter=U"); unmerged != "c.txt" {
		t.Fatalf("fixture: want the background rebase stopped on c.txt, unmerged = %q", unmerged)
	}
	gwWrite(t, repo, "b.txt", "peer\n")
	_, err = callGit(t, sessB, map[string]any{"subcommand": "add", "files": []string{"b.txt"}})
	te, ok := toolerror.Classify(err)
	if !ok || te.Kind != toolerror.KindConcurrentRefMove || !strings.Contains(err.Error(), "amber-fox") {
		t.Errorf("peer write after a background rebase stopped on conflicts: want the ref-move refusal naming amber-fox, got %v", err)
	}
}
