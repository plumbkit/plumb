package tools

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The other surfaces that read the dirty guard: a new file, file_status, and the
// worktree-removal guard.

// TestDirtyGuard_NothingToLoseIsNotRefused: a path that is not on disk holds no
// work-tree content, so a check that could not run has nothing to refuse for.
// Creating a file, or a file in a directory that does not exist yet, is the
// ordinary case. The existing-file refusal beside it (TestDirtyGuard_FailsClosedInAWorkTree)
// is the control: this repository's git is just as broken there.
func TestDirtyGuard_NothingToLoseIsNotRefused(t *testing.T) {
	for name, breakGit := range gitBreakers {
		t.Run(name, func(t *testing.T) {
			repo := initGitRepo(t)
			existing := committedFile(t, repo)
			breakGit(t, repo)

			if _, err := callWriteFile(t, map[string]any{"file_path": existing, "content": "x\n"}); err == nil {
				t.Fatal("control: the existing file was not refused, so this repository's git is not broken")
			}
			for _, rel := range []string{"brand-new.txt", filepath.Join("not", "yet", "there.txt")} {
				fresh := filepath.Join(repo, rel)
				if _, err := callWriteFile(t, map[string]any{"file_path": fresh, "content": "new\n"}); err != nil {
					t.Errorf("creating %s was refused for a check that has nothing to look at: %v", rel, err)
				}
			}
		})
	}
}

// TestFileStatus_GitDirtyIsUnknownWhenGitCannotBeAsked: file_status reports what
// the guard knows, and a file it could not check is neither "true" nor "false".
func TestFileStatus_GitDirtyIsUnknownWhenGitCannotBeAsked(t *testing.T) {
	repo := initGitRepo(t)
	f := committedFile(t, repo)
	tool := NewFileStatus(nil)
	if out := callFileStatus(t, tool, f); !strings.Contains(out, "git_dirty: false") {
		t.Fatalf("control: a healthy repository did not report git_dirty: false:\n%s", out)
	}
	gitBreakers["git cannot read the repository"](t, repo)
	if out := callFileStatus(t, tool, f); !strings.Contains(out, "git_dirty: unknown") {
		t.Errorf("an unreadable repository did not report git_dirty: unknown:\n%s", out)
	}
}

// TestGit_WorktreeRemoveRefusesWhenTheCheckCannotRun: the removal guard asks the
// same question as the write guard, and a worktree it cannot read may hold work it
// cannot see, so it pauses for confirm:true rather than reading silence as clean.
func TestGit_WorktreeRemoveRefusesWhenTheCheckCannotRun(t *testing.T) {
	requireGit(t)
	repo := initTestRepo(t)
	wt := filepath.Join(t.TempDir(), "probe")
	gitRun(t, repo, "worktree", "add", "-b", "probe", wt)

	tool := NewGit(WriteDeps{}, func() GitPolicy { return GitPolicy{AllowWrites: true} })
	args := gitToolArgs{Subcommand: "worktree", Args: []string{"remove", wt}, Repo: repo}
	if err := tool.checkWorktreeRemove(context.Background(), args); err != nil {
		t.Fatalf("control: a clean, readable worktree was refused: %v", err)
	}

	// The worktree's own git directory, where its HEAD lives, is what git reads
	// first: damage it and `git status` in the worktree fails.
	worktreeGitDir := filepath.Join(repo, ".git", "worktrees", "probe")
	if err := os.WriteFile(filepath.Join(worktreeGitDir, "HEAD"), []byte("not a ref\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	err := tool.checkWorktreeRemove(context.Background(), args)
	if err == nil {
		t.Fatal("a worktree git cannot read was not refused")
	}
	for _, want := range []string{"could not run", "confirm:true"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the refusal lacks %q: %v", want, err)
		}
	}
	args.Confirm = true
	if err := tool.checkWorktreeRemove(context.Background(), args); err != nil {
		t.Errorf("confirm:true did not lift the refusal: %v", err)
	}
}

// TestParsePorcelainZ pins the record format the dirty guard and the own-writes
// filter both read, record by record, including the shapes a name cannot fake.
func TestParsePorcelainZ(t *testing.T) {
	for _, c := range []struct {
		name string
		out  string
		want []porcelainEntry
	}{
		{"empty output", "", nil},
		{"one entry", " M a.go\x00", []porcelainEntry{{" M", "a.go"}}},
		{"untracked", "?? new.go\x00", []porcelainEntry{{"??", "new.go"}}},
		{"names are raw", " M héllo.go\x00 M a\"q.go\x00 M a -> b.go\x00", []porcelainEntry{{" M", "héllo.go"}, {" M", "a\"q.go"}, {" M", "a -> b.go"}}},
		{"a staged rename drops its source record", "R  new.go\x00old.go\x00 M next.go\x00", []porcelainEntry{{"R ", "new.go"}, {" M", "next.go"}}},
		{"a staged copy drops its source record", "C  copy.go\x00orig.go\x00?? z.go\x00", []porcelainEntry{{"C ", "copy.go"}, {"??", "z.go"}}},
		{"a work-tree rename drops its source record", " R new.go\x00old.go\x00 M next.go\x00", []porcelainEntry{{" R", "new.go"}, {" M", "next.go"}}},
		{"a source that looks like an entry is still a source", "R  new.go\x00 M old.go\x00 M next.go\x00", []porcelainEntry{{"R ", "new.go"}, {" M", "next.go"}}},
		{"a short record is skipped", "ab\x00 M ok.go\x00", []porcelainEntry{{" M", "ok.go"}}},
		{"a record without the separating space is skipped", "XYok.go\x00 M ok.go\x00", []porcelainEntry{{" M", "ok.go"}}},
	} {
		t.Run(c.name, func(t *testing.T) {
			got := parsePorcelainZ([]byte(c.out))
			if len(got) != len(c.want) {
				t.Fatalf("got %d entries %v, want %d %v", len(got), got, len(c.want), c.want)
			}
			for i := range got {
				if got[i] != c.want[i] {
					t.Errorf("entry %d = %+v, want %+v", i, got[i], c.want[i])
				}
			}
		})
	}
}
