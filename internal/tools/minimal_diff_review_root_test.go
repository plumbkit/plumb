package tools

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"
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
	if root, err := reviewRepoRoot(dir, []string{filepath.Join(wt, "existing.go")}); err != nil || root != canonicalTemp(t, wt) {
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

// canonicalTemp resolves a temp path the way git reports it (macOS /var is a
// symlink to /private/var).
func canonicalTemp(t *testing.T, p string) string {
	t.Helper()
	r, err := filepath.EvalSymlinks(p)
	if err != nil {
		t.Fatal(err)
	}
	return r
}
