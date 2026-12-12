package tools

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/plumbkit/plumb/internal/paths"
	"github.com/plumbkit/plumb/internal/toolerror"
)

// Whether the dirty guard applies to a path is git's call, not the guard's. A
// directory git says is in no repository holds no uncommitted work git could be
// asked about, however much of a .git is lying around; a directory in a
// repository git found and could not read does. These tests make the decision git
// makes for each shape of marker, with controls alongside, so a row that is
// allowed is allowed for git's reason and not because the guard stopped asking.

// notARepositoryMarkers are the .git entries git walks past: it answers "not a git
// repository" for each, and so does the disk reading used when git cannot be asked.
// A .git file that IS a gitdir link is another matter (see
// TestDirtyGuard_AGitLinkGitCannotFollowIsARepository): only git writes one, and
// git does not walk past it. The last marker is the boundary of that rule, a file
// that is not a link at all.
var notARepositoryMarkers = []struct {
	name string
	mark func(t *testing.T, dotGit string)
}{
	{"an empty .git directory", func(t *testing.T, dotGit string) {
		t.Helper()
		if err := os.Mkdir(dotGit, 0o755); err != nil {
			t.Fatal(err)
		}
	}},
	{"a .git directory holding only a HEAD", func(t *testing.T, dotGit string) {
		t.Helper()
		if err := os.Mkdir(dotGit, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dotGit, "HEAD"), []byte("ref: refs/heads/main\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}},
	{"a .git file that holds no gitdir line, so is not git's", func(t *testing.T, dotGit string) {
		t.Helper()
		if err := os.WriteFile(dotGit, []byte("not a link\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}},
}

// TestDirtyGuard_AMarkerGitDoesNotAcceptIsNotARepository: each marker above, in a
// directory below any repository, with git installed (git says no repository) and
// without (the disk is read as git would read it). A walk of the disk that took any
// .git for a repository refused every write under them.
func TestDirtyGuard_AMarkerGitDoesNotAcceptIsNotARepository(t *testing.T) {
	requireGit(t)
	for _, m := range notARepositoryMarkers {
		for _, gitInstalled := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s, git installed: %v", m.name, gitInstalled), func(t *testing.T) {
				dir := outsideAnyRepository(t)
				m.mark(t, filepath.Join(dir, ".git"))
				f := filepath.Join(dir, "plain.txt")
				if err := os.WriteFile(f, []byte("old\n"), 0o644); err != nil {
					t.Fatal(err)
				}
				if !gitInstalled {
					t.Setenv("PATH", t.TempDir())
				}
				if _, err := callWriteFile(t, map[string]any{"file_path": f, "content": "new\n"}); err != nil {
					t.Errorf("a write under %s was refused: %v", m.name, err)
				}
			})
		}
	}
}

// nestedRepoFile is a committed file in repo/sub whose content has then been
// changed, so git, when it sees the repository at all, calls it dirty.
func nestedRepoFile(t *testing.T) (repo, file string) {
	t.Helper()
	repo = paths.Canonical(initGitRepo(t))
	sub := filepath.Join(repo, "sub")
	if err := os.Mkdir(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	writeCommitted(t, sub, "committed\n", "f.txt")
	file = filepath.Join(sub, "f.txt")
	if err := os.WriteFile(file, []byte("edited\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return repo, file
}

// TestDirtyGuard_FollowsGitOnARealRepository: the repositories whose .git is
// genuine, where git's answer and a walk of the disk part. The first two are
// allowed because git says there is no repository; the last two are the controls,
// the same layouts when git does see the repository or cannot read it.
func TestDirtyGuard_FollowsGitOnARealRepository(t *testing.T) {
	requireGit(t)
	for _, c := range []struct {
		name string
		// build arranges a repository and returns a file to write to.
		build   func(t *testing.T) string
		refused bool
	}{
		{
			// git's own answer to a HEAD it cannot parse is "not a git repository", the
			// same as for a directory with no .git at all.
			name: "a repository whose HEAD git cannot parse: git says it is not a repository",
			build: func(t *testing.T) string {
				t.Helper()
				repo := initGitRepo(t)
				f := committedFile(t, repo)
				if err := os.WriteFile(filepath.Join(repo, ".git", "HEAD"), []byte("not a ref\n"), 0o644); err != nil {
					t.Fatal(err)
				}
				return f
			},
		},
		{
			// GIT_CEILING_DIRECTORIES stops git's walk up from repo/sub before it reaches
			// repo, so git says "not a git repository" while a .git sits one level up.
			name: "a repository above a GIT_CEILING_DIRECTORIES entry: git does not look there",
			build: func(t *testing.T) string {
				t.Helper()
				repo, f := nestedRepoFile(t)
				t.Setenv("GIT_CEILING_DIRECTORIES", repo)
				return f
			},
		},
		{
			name: "control: the same nested file with no ceiling is dirty to git",
			build: func(t *testing.T) string {
				t.Helper()
				_, f := nestedRepoFile(t)
				return f
			},
			refused: true,
		},
		{
			name: "control: a repository whose config git cannot parse is one it cannot read",
			build: func(t *testing.T) string {
				t.Helper()
				repo := initGitRepo(t)
				f := committedFile(t, repo)
				gitBreakers[breakUnparseableConfig](t, repo)
				return f
			},
			refused: true,
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := c.build(t)
			_, err := callWriteFile(t, map[string]any{"file_path": f, "content": "new\n"})
			switch {
			case c.refused && err == nil:
				t.Error("the write went ahead over a repository git sees, or could not read")
			case !c.refused && err != nil:
				t.Errorf("the write was refused where git says there is no repository: %v", err)
			}
		})
	}
}

// TestDirtyGuard_WithoutGitALinkedWorktreeIsStillARepository: with no git to ask,
// the disk decides, and a linked worktree's .git file (a gitdir link to the main
// repository's administrative directory for it, which holds only a HEAD and a link
// back) must still mark a repository, or every worktree would read as "no
// repository" and a write be waved through. The file is clean in both rows, so the
// first, with git working, is the control: only the missing git differs.
func TestDirtyGuard_WithoutGitALinkedWorktreeIsStillARepository(t *testing.T) {
	for _, gitInstalled := range []bool{true, false} {
		t.Run(fmt.Sprintf("git installed: %v", gitInstalled), func(t *testing.T) {
			repo := initGitRepo(t)
			wt := filepath.Join(t.TempDir(), "wt")
			gitExec(t, repo, "worktree", "add", "-q", "-b", "wt", wt)
			f := committedFile(t, wt)
			if !gitInstalled {
				t.Setenv("PATH", t.TempDir())
			}

			_, err := callWriteFile(t, map[string]any{"file_path": f, "content": "edited\n"})
			switch {
			case gitInstalled && err != nil:
				t.Errorf("a clean file in a linked worktree was refused with git working: %v", err)
			case !gitInstalled && (err == nil || !strings.Contains(err.Error(), "could not run")):
				t.Errorf("a write in a linked worktree with no git to ask: err = %v, want the check-could-not-run refusal", err)
			}
		})
	}
}

// TestDirtyGuard_AGitLinkGitCannotFollowIsARepository: a .git FILE is written only
// by git, for a linked worktree or a submodule, and git does not walk past one it
// cannot follow: it fails ("gitfile does not point to a valid repository"), so the
// working files beside it hold uncommitted work git cannot look at. The guard
// refuses a write there, as for any check that could not run, and dirty_ok: true
// overrides. The first row is the real case, a worktree pruned from under its
// files, and it is dirty to git until then (the control inside it); the others show
// the rule does not depend on how the link's target is bad. The empty and HEAD-only
// .git DIRECTORIES that git does walk past, and a .git file with no link in it, are
// the allowed controls in TestDirtyGuard_AMarkerGitDoesNotAcceptIsNotARepository.
func TestDirtyGuard_AGitLinkGitCannotFollowIsARepository(t *testing.T) {
	requireGit(t)
	linkInOutsideDir := func(target func(t *testing.T, dir string) string) func(t *testing.T) string {
		return func(t *testing.T) string {
			t.Helper()
			dir := outsideAnyRepository(t)
			if err := os.WriteFile(filepath.Join(dir, ".git"), []byte("gitdir: "+target(t, dir)+"\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			f := filepath.Join(dir, "plain.txt")
			if err := os.WriteFile(f, []byte("old\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			return f
		}
	}
	for _, c := range []struct {
		name  string
		build func(t *testing.T) string // arranges the repository and returns a file in it
	}{
		{"a linked worktree whose administrative directory was removed", func(t *testing.T) string {
			t.Helper()
			repo := initGitRepo(t)
			wt := filepath.Join(t.TempDir(), "wt")
			gitExec(t, repo, "worktree", "add", "-q", "-b", "wt", wt)
			f := committedFile(t, wt)
			if err := os.WriteFile(f, []byte("uncommitted work\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			// The control: while git can see the worktree the file is dirty to it.
			if te := mustClassify(t, dirtyGuardSurfaces["write_file"](t, f)); te.Kind != toolerror.KindDirtyFile {
				t.Fatalf("before the removal: kind = %q, want %q", te.Kind, toolerror.KindDirtyFile)
			}
			if err := os.RemoveAll(filepath.Join(repo, ".git", "worktrees", "wt")); err != nil {
				t.Fatal(err)
			}
			return f
		}},
		{"a .git file naming a directory that does not exist", linkInOutsideDir(func(_ *testing.T, dir string) string {
			return filepath.Join(dir, "nowhere")
		})},
		{"a .git file naming a relative directory that does not exist", linkInOutsideDir(func(*testing.T, string) string {
			return "../nowhere"
		})},
		{"a .git file naming an existing directory that is no git directory", linkInOutsideDir(func(t *testing.T, dir string) string {
			t.Helper()
			empty := filepath.Join(dir, "empty")
			if err := os.Mkdir(empty, 0o755); err != nil {
				t.Fatal(err)
			}
			return empty
		})},
	} {
		for _, gitInstalled := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s, git installed: %v", c.name, gitInstalled), func(t *testing.T) {
				f := c.build(t)
				if !gitInstalled {
					t.Setenv("PATH", t.TempDir())
				}

				te := mustClassify(t, dirtyGuardSurfaces["write_file"](t, f))
				if te.Kind != toolerror.KindDirtyCheckFailed {
					t.Errorf("kind = %q, want %q: git could not look, and nobody checked that the file is dirty", te.Kind, toolerror.KindDirtyCheckFailed)
				}
				if !strings.Contains(te.Error(), "could not run") {
					t.Errorf("the refusal does not say the check could not run: %v", te)
				}
				if _, err := callWriteFile(t, map[string]any{"file_path": f, "content": "new\n", "dirty_ok": true}); err != nil {
					t.Errorf("dirty_ok: true did not override the failed check: %v", err)
				}
			})
		}
	}
}

// TestGitDirectoryOnDisk is git's is_git_directory on its own: a HEAD, and the
// objects and refs of the COMMON directory, which is the directory itself unless a
// commondir file names another. The worktree rows put a decoy in the directory
// itself (an objects or refs that git does not read there) so a reading from the
// wrong directory differs from git's.
func TestGitDirectoryOnDisk(t *testing.T) {
	// layout makes each named entry under root: a name ending in "/" is a directory,
	// anything else a file holding the text after "=" (empty when there is none).
	layout := func(t *testing.T, entries ...string) string {
		t.Helper()
		root := t.TempDir()
		for _, e := range entries {
			name, body, _ := strings.Cut(e, "=")
			p := filepath.Join(root, filepath.FromSlash(name))
			if strings.HasSuffix(name, "/") {
				if err := os.MkdirAll(p, 0o755); err != nil {
					t.Fatal(err)
				}
				continue
			}
			if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		return root
	}
	for _, c := range []struct {
		name    string
		entries []string
		dir     string // the git directory, relative to the layout's root
		want    bool
	}{
		{"a git directory", []string{"g/HEAD=ref: refs/heads/main", "g/objects/", "g/refs/"}, "g", true},
		{"no HEAD", []string{"g/objects/", "g/refs/"}, "g", false},
		{"no objects", []string{"g/HEAD=x", "g/refs/"}, "g", false},
		{"no refs", []string{"g/HEAD=x", "g/objects/"}, "g", false},
		{
			"a worktree's directory, objects and refs in the common directory",
			[]string{"w/HEAD=x", "w/commondir=../c", "c/objects/", "c/refs/"},
			"w", true,
		},
		{
			"a worktree's directory whose common directory has no refs, though its own has",
			[]string{"w/HEAD=x", "w/commondir=../c", "w/refs/", "c/objects/"},
			"w", false,
		},
		{
			"a worktree's directory whose common directory has no objects, though its own has",
			[]string{"w/HEAD=x", "w/commondir=../c", "w/objects/", "c/refs/"},
			"w", false,
		},
		{"a commondir that names nothing", []string{"w/HEAD=x", "w/commondir=../gone", "w/objects/", "w/refs/"}, "w", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			root := layout(t, c.entries...)
			if got := gitDirectoryOnDisk(filepath.Join(root, c.dir)); got != c.want {
				t.Errorf("gitDirectoryOnDisk = %v, want %v", got, c.want)
			}
		})
	}
}
