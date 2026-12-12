package tools

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The dirty guard used to fail open: with git missing, or `git status` failing,
// it answered "not dirty" and the write went ahead, over uncommitted work it had
// not been able to look at. Inside a git work tree it now refuses instead, and
// says the check could not run and that dirty_ok: true overrides. Outside any
// repository there is no uncommitted work to lose, so nothing changes there.

// breakUnparseableConfig and breakDanglingGitLink name breakers below that leave
// git a repository it can find but not read.
const (
	breakUnparseableConfig = "git cannot parse the repository's config"
	breakDanglingGitLink   = "the .git file names a directory that is gone"
)

// gitBreakers each make `git status` unusable for a repository that exists on disk.
// Each leaves git able to find the repository and unable to answer for it: a HEAD
// git cannot parse would not do, because git then calls the directory "not a git
// repository" and there is nothing for the guard to protect.
var gitBreakers = map[string]func(t *testing.T, repo string){
	// No git binary at all: the repository is still there, but nothing can read it.
	"git is not installed": func(t *testing.T, _ string) {
		t.Helper()
		t.Setenv("PATH", t.TempDir())
	},
	// `git status` exits non-zero with "bad config line": the repository is found and
	// its config cannot be read.
	breakUnparseableConfig: func(t *testing.T, repo string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(repo, ".git", "config"), []byte("[core\n\tbad\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	},
	// The repository's .git is a gitdir link to a directory that no longer exists,
	// which is what a linked worktree is left with when its administrative directory
	// is pruned: git fails ("gitfile does not point to a valid repository") rather
	// than walking up, and the working files it tracked are still here.
	breakDanglingGitLink: func(t *testing.T, repo string) {
		t.Helper()
		dotGit := filepath.Join(repo, ".git")
		if err := os.RemoveAll(dotGit); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(dotGit, []byte("gitdir: "+filepath.Join(repo, "gone")+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	},
}

// committedFile commits a file and returns its path; the file is clean.
func committedFile(t *testing.T, repo string) string {
	t.Helper()
	f := filepath.Join(repo, "tracked.txt")
	writeCommitted(t, repo, "committed\n", "tracked.txt")
	return f
}

func TestDirtyGuard_FailsClosedInAWorkTree(t *testing.T) {
	for name, breakGit := range gitBreakers {
		t.Run(name, func(t *testing.T) {
			repo := initGitRepo(t)
			f := committedFile(t, repo)
			breakGit(t, repo)

			// write_file: refused, and the refusal says why and how to override.
			_, err := callWriteFile(t, map[string]any{"file_path": f, "content": "new\n"})
			if err == nil {
				t.Fatal("write_file went ahead although the uncommitted-changes check could not run")
			}
			for _, want := range []string{"could not run", "dirty_ok: true"} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("the refusal lacks %q: %v", want, err)
				}
			}
			if strings.Contains(err.Error(), "has uncommitted changes") {
				t.Errorf("the refusal claims the file is dirty, which nobody checked: %v", err)
			}
			if got, _ := os.ReadFile(f); string(got) != "committed\n" {
				t.Errorf("the refused write changed the file: %q", got)
			}

			// dirty_ok: true is the override.
			if _, err := callWriteFile(t, map[string]any{"file_path": f, "content": "new\n", "dirty_ok": true}); err != nil {
				t.Errorf("dirty_ok: true did not override the failed check: %v", err)
			}

			// transaction_apply runs the same guard over a batch.
			err = txDirtyCheck(context.Background(), WriteDeps{}, []string{f}, false)
			if err == nil || !strings.Contains(err.Error(), "could not run") || !strings.Contains(err.Error(), "dirty_ok: true") {
				t.Errorf("transaction_apply's check did not fail closed with the same message: %v", err)
			}
			if err := txDirtyCheck(context.Background(), WriteDeps{}, []string{f}, true); err != nil {
				t.Errorf("transaction_apply's dirty_ok: true did not override the failed check: %v", err)
			}

			// A file plumb wrote this session is its own uncommitted work and is never
			// asked of git, so the failed check cannot refuse it.
			w := NewWriteTracker()
			w.Record(f)
			if err := txDirtyCheck(context.Background(), WriteDeps{Writes: w}, []string{f}, false); err != nil {
				t.Errorf("a file plumb wrote this session was refused for a check it never needed: %v", err)
			}
		})
	}
}

// TestDirtyGuard_NoRepositoryIsNotRefused is the other side of the same line: a
// file outside every git work tree has no concept of dirty, so a git that is
// missing or failing there must not stop a write.
func TestDirtyGuard_NoRepositoryIsNotRefused(t *testing.T) {
	requireGit(t)
	for _, name := range []string{"git is installed", "git is not installed"} {
		t.Run(name, func(t *testing.T) {
			dir := outsideAnyRepository(t)
			f := filepath.Join(dir, "plain.txt")
			if err := os.WriteFile(f, []byte("old\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			if name == "git is not installed" {
				t.Setenv("PATH", t.TempDir())
			}
			if _, err := callWriteFile(t, map[string]any{"file_path": f, "content": "new\n"}); err != nil {
				t.Errorf("a write outside any repository was refused: %v", err)
			}
			if err := txDirtyCheck(context.Background(), WriteDeps{}, []string{f}, false); err != nil {
				t.Errorf("transaction_apply refused a file outside any repository: %v", err)
			}
		})
	}
}

// outsideAnyRepository is a fresh directory under the system temp directory, not
// t.TempDir(): go test's TempDir honours GOTMPDIR, which `make test` points inside
// this repository, so a directory made there is in a work tree and a test of "no
// repository" would pass without ever reaching the case.
func outsideAnyRepository(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "plumb-norepo-*") //nolint:usetesting // t.TempDir() honours GOTMPDIR, which make test points inside this repository, so it could never be repository-free
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	if repositoryOnDisk(dir) {
		t.Skip("the system temp directory is inside a git repository, so there is no repository-free place to test")
	}
	return dir
}

// TestDirtyGuard_WorkingGitStillSeparatesCleanFromDirty is the control for both
// tests above: with git healthy, a clean file is allowed and a dirty one is
// refused for being dirty, not for a check that could not run.
func TestDirtyGuard_WorkingGitStillSeparatesCleanFromDirty(t *testing.T) {
	repo := initGitRepo(t)
	f := committedFile(t, repo)
	if _, err := callWriteFile(t, map[string]any{"file_path": f, "content": "clean write\n"}); err != nil {
		t.Fatalf("a write to a clean committed file was refused: %v", err)
	}
	// That write dirtied the file, and this tool has no record of having made it.
	_, err := callWriteFile(t, map[string]any{"file_path": f, "content": "second write\n"})
	if err == nil || !strings.Contains(err.Error(), "has uncommitted changes") {
		t.Fatalf("a dirty file was not refused as dirty: %v", err)
	}
	if strings.Contains(err.Error(), "could not run") {
		t.Errorf("a healthy git reported a failed check: %v", err)
	}
}
