package tools

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/plumbkit/plumb/internal/paths"
)

// TestMinimalDiffReview_ReviewsAWorktreeUnderThePin is PLAN-567's finding: an
// agent pinned at a repository works a linked worktree that lives inside it
// (one worktree per PR). Reviewing that worktree's files must diff the
// worktree's own checkout, not run git diff in the pinned repository, where
// the files are not tracked at all.
func TestMinimalDiffReview_ReviewsAWorktreeUnderThePin(t *testing.T) {
	dir, run := setupReviewRepo(t)
	run("worktree", "add", "-q", "-b", "feature", "wt")
	wt := filepath.Join(dir, "wt")
	writeFileT(t, wt, "existing.go", "package pkg\n\nfunc Existing() {}\n\nfunc Added() int { return 1 }\n")
	writeFileT(t, wt, "wrap_one.go", "package pkg\n\nfunc WrapOne(a int) int {\n\treturn TargetOne(a)\n}\n")

	out, err := callReview(t, newReviewTool(dir), map[string]any{
		"files": []string{filepath.Join(wt, "existing.go"), filepath.Join(wt, "wrap_one.go")},
	})
	if err != nil {
		t.Fatalf("reviewing a worktree under the pinned repository failed: %v", err)
	}
	if !strings.Contains(out, "wrap_one.go") {
		t.Errorf("the worktree's new file was not reviewed:\n%s", out)
	}
	// The run moved to the worktree; the pinned repository does not track these
	// files at all.
	if root, err := reviewRepoRoot(dir, []string{filepath.Join(wt, "existing.go")}); err != nil || root != paths.Canonical(wt) {
		t.Errorf("review root = %q, %v; want the worktree %q", root, err, wt)
	}
}

// One git diff runs in one work tree, so files from two are refused with the
// reason, rather than silently reviewing only one of them.
func TestMinimalDiffReview_RefusesFilesFromTwoWorkTrees(t *testing.T) {
	dir, run := setupReviewRepo(t)
	run("worktree", "add", "-q", "-b", "feature", "wt")
	_, err := callReview(t, newReviewTool(dir), map[string]any{
		"files": []string{filepath.Join(dir, "existing.go"), filepath.Join(dir, "wt", "existing.go")},
	})
	if err == nil || !strings.Contains(err.Error(), "one review diffs one work tree") {
		t.Fatalf("files from two work trees were not refused: %v", err)
	}
	var mixed reviewMixedTreesError
	if !errors.As(err, &mixed) {
		t.Errorf("refusal is not classified as a bad argument with its cause: %T", err)
	}
}

// A tracked file deleted together with its directory is still reviewed from the
// work tree that held it, not reported as "not a git repository".
func TestMinimalDiffReview_DeletedFileInDeletedDirectory(t *testing.T) {
	dir, run := setupReviewRepo(t)
	if err := os.MkdirAll(filepath.Join(dir, "pkg", "old"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeFileT(t, dir, "pkg/old/gone.go", "package old\n\nfunc Gone() int { return 1 }\n")
	run("add", "pkg/old/gone.go")
	run("commit", "-q", "-m", "add gone")
	if err := os.RemoveAll(filepath.Join(dir, "pkg")); err != nil {
		t.Fatal(err)
	}

	out, err := callReview(t, newReviewTool(dir), map[string]any{
		"files": []string{filepath.Join(dir, "pkg", "old", "gone.go")},
	})
	if err != nil {
		t.Fatalf("reviewing a deleted file failed: %v", err)
	}
	if strings.Contains(out, "not a git repository") {
		t.Fatalf("a deleted file in a deleted directory was reported as outside git:\n%s", out)
	}
	if !strings.Contains(out, "1 file(s) reviewed") {
		t.Errorf("the deletion was not reviewed:\n%s", out)
	}
}

// A tracked symlink whose target is gone is reviewed from its directory's work
// tree, not reported as "not a git repository" (a dangling link stats as
// missing).
func TestMinimalDiffReview_DanglingSymlink(t *testing.T) {
	dir, run := setupReviewRepo(t)
	link := filepath.Join(dir, "link.go")
	if err := os.Symlink("existing.go", link); err != nil {
		t.Fatal(err)
	}
	run("add", "link.go")
	run("commit", "-q", "-m", "link")
	if err := os.Remove(link); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("missing.go", link); err != nil {
		t.Fatal(err)
	}

	out, err := callReview(t, newReviewTool(dir), map[string]any{"files": []string{link}})
	if err != nil {
		t.Fatalf("reviewing a dangling symlink failed: %v", err)
	}
	if strings.Contains(out, "not a git repository") {
		t.Fatalf("a dangling symlink was reported as outside git:\n%s", out)
	}
}

// A directory named in files is judged as itself: a worktree directory under
// the pin is reviewed in the worktree, not in the repository that holds it.
func TestReviewRepoRoot_DirectoryPathspecIsItsOwnTree(t *testing.T) {
	dir, run := setupReviewRepo(t)
	run("worktree", "add", "-q", "-b", "feature", "wt")
	wt := filepath.Join(dir, "wt")
	root, err := reviewRepoRoot(dir, []string{wt})
	if err != nil || root != paths.Canonical(wt) {
		t.Fatalf("review root for the worktree directory = %q, %v; want %q", root, err, wt)
	}
}
