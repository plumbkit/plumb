package tools

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// git status --porcelain reports paths relative to the REPOSITORY root, whatever
// directory it runs in, so a dirty file below the root ("sub/y.txt") never
// matched the basename it was asked about ("y.txt"): the dirty guard protected
// only files at the root of a repository.
func TestPathIsDirtyBelowTheRepositoryRoot(t *testing.T) {
	requireGit(t)
	repo := t.TempDir()
	run := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", repo}, args...)...)
		cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
	}
	run("init", "-q")
	deep := filepath.Join(repo, "sub", "deeper")
	if err := os.MkdirAll(deep, 0o755); err != nil {
		t.Fatal(err)
	}
	files := []string{filepath.Join(repo, "x.txt"), filepath.Join(repo, "sub", "y.txt"), filepath.Join(deep, "z.txt")}
	for _, f := range files {
		if err := os.WriteFile(f, []byte("committed\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	run("add", "-A")
	run("commit", "-q", "-m", "init")

	ctx := context.Background()
	for _, f := range files {
		if pathIsDirty(ctx, f) {
			t.Errorf("control: committed %s reported dirty", f)
		}
		if err := os.WriteFile(f, []byte("uncommitted work\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if !pathIsDirty(ctx, f) {
			t.Errorf("modified %s was not reported dirty", f)
		}
		if !pathIsDirtyIgnoringUntracked(ctx, f) {
			t.Errorf("modified tracked %s was not reported dirty by the move/copy check", f)
		}
	}
	untracked := filepath.Join(deep, "new.txt")
	if err := os.WriteFile(untracked, []byte("new\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if !pathIsDirty(ctx, untracked) {
		t.Error("an untracked file below the root was not reported dirty")
	}
	if pathIsDirtyIgnoringUntracked(ctx, untracked) {
		t.Error("control: the move/copy check counted an untracked file")
	}
}

// A basename is matched literally: a file named "*.txt" is a name, not a glob
// that would report a dirty file elsewhere under the directory as one of the
// files asked about.
func TestDirtyBasenamesAreLiteral(t *testing.T) {
	requireGit(t)
	repo := t.TempDir()
	run := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", repo}, args...)...)
		cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
	}
	run("init", "-q")
	deep := filepath.Join(repo, "deep")
	if err := os.MkdirAll(deep, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{filepath.Join(repo, "*.txt"), filepath.Join(repo, "x.txt"), filepath.Join(deep, "x.txt")} {
		if err := os.WriteFile(f, []byte("committed\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	run("add", "-A")
	run("commit", "-q", "-m", "init")
	if err := os.WriteFile(filepath.Join(deep, "x.txt"), []byte("uncommitted\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	dirty := dirtyBasenamesInDir(context.Background(), repo, []string{"*.txt", "x.txt"}, false)
	if dirty["x.txt"] || dirty["*.txt"] {
		t.Errorf("clean files at the root were reported dirty through a glob: %v", dirty)
	}
	// Control: the dirty file is reported when asked about in its own directory.
	if !dirtyBasenamesInDir(context.Background(), deep, []string{"x.txt"}, false)["x.txt"] {
		t.Error("control: the modified deep/x.txt was not reported dirty")
	}
}
