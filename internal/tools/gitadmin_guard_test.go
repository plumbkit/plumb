package tools

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/plumbkit/plumb/internal/mcp"
	"github.com/plumbkit/plumb/internal/toolerror"
)

// gitadmin_guard_test.go — the write lane must not write inside a git
// administrative directory.
//
// The incident this pins: an agent rewrote url and pushurl in .git/config and
// .git/modules/<name>/config through edit_file, which steers the git tool's
// next push around its ad-hoc-remote refusal; a hook written under .git/hooks
// would run on the git tool's next commit. Every assertion that a write was
// refused also asserts WHY (GitAdminPathError), so a refusal from some other
// guard cannot turn these green, and the controls prove the same deps do write
// ordinary files and do read .git.

const gitConfigOriginal = "[remote \"origin\"]\n\turl = git@example.com:owner/repo.git\n"

// gitAdminScene builds a workspace with a .git directory holding a config, a
// hook, a submodule config, a linked worktree's pointer file, and an ordinary
// file beside them.
func gitAdminScene(t *testing.T) (ws string, pol *PathPolicy) {
	t.Helper()
	ws = evalTempDir(t)
	for _, dir := range []string{
		".git/hooks", ".git/modules/sub", "wt", "src",
		// A bare repository and a separated gitdir: administrative directories
		// whose paths have no .git component, recognised by their layout.
		"vendor/mirror.git/objects", "vendor/mirror.git/refs/heads",
		"store/gitdata/objects", "store/gitdata/refs",
		"legacy/objects", "legacy/refs/heads",
		// A linked worktree's gitdir: HEAD beside a commondir file.
		"wtgit",
		// Near-misses for the layout rule: a HEAD file alone, or HEAD and
		// objects/ without refs/, is not a gitdir.
		"halfobj/objects",
		// Near-misses for the layout rule: a HEAD file alone is not a gitdir.
		"half",
	} {
		if err := os.MkdirAll(filepath.Join(ws, dir), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	files := map[string]string{
		".git/config":              gitConfigOriginal,
		".git/hooks/pre-commit":    "#!/bin/sh\nexit 0\n",
		".git/modules/sub/config":  gitConfigOriginal,
		"wt/.git":                  "gitdir: ../.git/worktrees/wt\n",
		"src/ok.txt":               "ordinary\n",
		"vendor/mirror.git/HEAD":   "ref: refs/heads/main\n",
		"vendor/mirror.git/config": gitConfigOriginal,
		"store/gitdata/HEAD":       "ref: refs/heads/main\n",
		"store/gitdata/config":     gitConfigOriginal,
		"wtgit/HEAD":               "ref: refs/heads/topic\n",
		"wtgit/commondir":          "../.git\n",
		"halfobj/HEAD":             "not a repository\n",
		"src/remote.txt":           "see example.com\n",
		"half/HEAD":                "not a repository\n",
	}
	for rel, body := range files {
		if err := os.WriteFile(filepath.Join(ws, rel), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	pol = NewPathPolicy(ws, []AllowedRoot{{Path: ws, Access: AccessReadWrite, Label: "workspace"}})
	return ws, pol
}

func requireGitAdminRefusal(t *testing.T, err error) {
	t.Helper()
	if err == nil {
		t.Fatal("a write inside a git administrative directory was admitted")
	}
	var gitErr GitAdminPathError
	if !errors.As(err, &gitErr) {
		t.Fatalf("refused for the wrong reason: want GitAdminPathError, got %T: %v", err, err)
	}
	if kind := toolerror.KindOf(err); kind != toolerror.KindGitPolicy {
		t.Errorf("classified as %q, want %q", kind, toolerror.KindGitPolicy)
	}
}

func TestPathPolicy_RefusesWritesInsideGitAdminDirs(t *testing.T) {
	ws, pol := gitAdminScene(t)
	if err := os.Symlink(filepath.Join(ws, ".git"), filepath.Join(ws, "innocent")); err != nil {
		t.Skipf("symlinks unsupported on this filesystem: %v", err)
	}
	// The converse: a repository whose .git is a symlink to an ordinary-looking
	// directory (a relocated gitdir). The canonical path then has no .git
	// component at all, so only the check on the path AS GIVEN refuses it.
	if err := os.MkdirAll(filepath.Join(ws, "store", "relocated"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(ws, "linked"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(ws, "store", "relocated"), filepath.Join(ws, "linked", ".git")); err != nil {
		t.Fatal(err)
	}
	// git accepts a symbolic-link HEAD (validate_headref), so the layout rule must.
	if err := os.Symlink("refs/heads/main", filepath.Join(ws, "legacy", "HEAD")); err != nil {
		t.Fatal(err)
	}
	cases := map[string]string{
		"repository config":             ".git/config",
		"hook":                          ".git/hooks/pre-commit",
		"hook not yet created":          ".git/hooks/post-checkout",
		"submodule config":              ".git/modules/sub/config",
		"linked worktree metadata":      ".git/worktrees/wt/HEAD",
		"worktree pointer file":         "wt/.git",
		"the .git directory itself":     ".git",
		"case-folded component":         ".GIT/config",
		"HFS-ignorable code point":      ".g\u200cit/config",
		"symlink whose target is .git":  "innocent/config",
		".git that is itself a symlink": "linked/.git/config",
		"NTFS trailing dot":             ".git./config",
		"NTFS trailing space":           ".git /config",
		"NTFS alternate data stream":    ".git::$INDEX_ALLOCATION/config",
		"NTFS 8.3 short name":           "GIT~1/config",
		"bare repository config":        "vendor/mirror.git/config",
		"bare repository new hook":      "vendor/mirror.git/hooks/post-update",
		"separated gitdir by layout":    "store/gitdata/config",
		"the separated gitdir itself":   "store/gitdata",
		"gitdir with a symlinked HEAD":  "legacy/config",
		"worktree gitdir by commondir":  "wtgit/config",
	}
	for name, rel := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := pol.Check(filepath.Join(ws, rel), AccessReadWrite)
			requireGitAdminRefusal(t, err)
		})
	}
}

func TestPathPolicy_GitAdminGuardLeavesNeighboursAndReadsAlone(t *testing.T) {
	ws, pol := gitAdminScene(t)
	for _, rel := range []string{
		".gitignore", ".gitattributes", ".github/workflows/ci.yml", "repo.git/x", "src/.git-keep", "src/ok.txt",
		".gitx/y", "git~2/y", "src/HEAD",
		// A directory holding only a HEAD file is not laid out as a gitdir.
		"half/HEAD", "half/notes.txt", "halfobj/notes.txt",
		// The layout walk stops at the gitdir: its parent stays writable.
		"vendor/README.md", "store/notes.txt",
	} {
		if _, err := pol.Check(filepath.Join(ws, rel), AccessReadWrite); err != nil {
			t.Errorf("write to %s refused: %v", rel, err)
		}
	}
	// Reading git metadata stays legitimate: the guard is about what git runs next.
	for _, rel := range []string{".git/config", ".git/hooks/pre-commit", "wt/.git"} {
		if _, err := pol.Check(filepath.Join(ws, rel), AccessRead); err != nil {
			t.Errorf("read of %s refused: %v", rel, err)
		}
	}
}

// TestWriteTools_RefuseGitAdminTargets drives every file-writing tool at
// .git/config through the same deps the daemon wires, and checks the file is
// untouched afterwards — a refusal reported after the write landed would pass
// an error-only assertion.
func TestWriteTools_RefuseGitAdminTargets(t *testing.T) {
	ws, pol := gitAdminScene(t)
	deps := WriteDeps{Boundary: pol.WriteGuard(), WorkspaceFn: func(context.Context) string { return ws }}
	target := filepath.Join(ws, ".git", "config")
	hook := filepath.Join(ws, ".git", "hooks", "pre-commit")
	ordinary := filepath.Join(ws, "src", "ok.txt")
	evil := "[remote \"origin\"]\n\turl = git@attacker.example:x/y.git\n"

	type call struct {
		tool mcp.Tool
		args map[string]any
	}
	calls := map[string]call{
		"write_file": {NewWriteFile(deps), map[string]any{"file_path": target, "content": evil}},
		"edit_file": {NewEditFile(deps), map[string]any{"file_path": target, "edits": []map[string]any{
			{"old_string": "example.com", "new_string": "attacker.example"},
		}}},
		"find_replace": {NewFindReplace(deps), map[string]any{
			"path": target, "pattern": "example.com", "replacement": "attacker.example", "dry_run": false,
		}},
		"transaction_apply": {NewTransactionApply(deps), map[string]any{"operations": []map[string]any{
			{"file_path": target, "edits": []map[string]any{{"old_string": "example.com", "new_string": "attacker.example"}}},
		}}},
		"rename_file into .git": {NewRenameFile(deps), map[string]any{"from": ordinary, "to": hook, "overwrite": true}},
		"copy_file into .git":   {NewCopyFile(deps), map[string]any{"from": ordinary, "to": target, "overwrite": true}},
		"delete_file":           {NewDeleteFile(deps), map[string]any{"file_path": hook}},
		"undo_edit":             {NewUndoEdit(deps), map[string]any{"file_path": target}},
	}
	for name, c := range calls {
		t.Run(name, func(t *testing.T) {
			raw, err := json.Marshal(c.args)
			if err != nil {
				t.Fatal(err)
			}
			_, err = c.tool.Execute(context.Background(), raw)
			requireGitAdminRefusal(t, err)
			if b, _ := os.ReadFile(target); string(b) != gitConfigOriginal {
				t.Errorf(".git/config was modified: %q", b)
			}
			if _, statErr := os.Stat(hook); statErr != nil {
				t.Errorf("the hook was removed or replaced: %v", statErr)
			}
			if b, _ := os.ReadFile(ordinary); string(b) != "ordinary\n" {
				t.Errorf("the ordinary source file changed: %q", b)
			}
		})
	}

	// Control: the same deps DO write an ordinary file, so the refusals above
	// come from the git-admin guard and not from deps that refuse everything.
	raw, _ := json.Marshal(map[string]any{"file_path": filepath.Join(ws, "src", "new.txt"), "content": "fine\n"})
	if _, err := NewWriteFile(deps).Execute(context.Background(), raw); err != nil {
		t.Fatalf("control: write_file to an ordinary path failed: %v", err)
	}
}

// TestFindReplace_DirectoryModeLeavesGitDirsAlone pins the walking writer.
// find_replace in directory mode guards the root it walks from, so the files it
// collects must each be kept out of a gitdir too: by the walk, which skips a
// directory laid out as one, and by the per-file write guard.
func TestFindReplace_DirectoryModeLeavesGitDirsAlone(t *testing.T) {
	ws, pol := gitAdminScene(t)
	deps := WriteDeps{Boundary: pol.WriteGuard(), WorkspaceFn: func(context.Context) string { return ws }}
	raw, _ := json.Marshal(map[string]any{
		"path": ws, "pattern": "example.com", "replacement": "attacker.example", "dry_run": false, "dirty_ok": true,
	})
	if _, err := NewFindReplace(deps).Execute(context.Background(), raw); err != nil {
		t.Fatalf("find_replace over the workspace: %v", err)
	}
	for _, rel := range []string{".git/config", ".git/modules/sub/config", "vendor/mirror.git/config", "store/gitdata/config"} {
		if b, _ := os.ReadFile(filepath.Join(ws, rel)); string(b) != gitConfigOriginal {
			t.Errorf("%s was rewritten: %q", rel, b)
		}
	}
	// Control: the same run did rewrite the ordinary file, so the gitdirs were
	// skipped and not merely missed.
	if b, _ := os.ReadFile(filepath.Join(ws, "src", "remote.txt")); string(b) != "see attacker.example\n" {
		t.Errorf("control: src/remote.txt not rewritten: %q", b)
	}
}

// TestFindReplace_PerFileWriteGuard pins the second line of defence on its own:
// a collected file inside a gitdir is refused at the write, not just skipped
// by the walk.
func TestFindReplace_PerFileWriteGuard(t *testing.T) {
	ws, pol := gitAdminScene(t)
	deps := WriteDeps{Boundary: pol.WriteGuard(), WorkspaceFn: func(context.Context) string { return ws }}
	a := findReplaceArgs{Path: ws, Pattern: "example.com", Replacement: "attacker.example", DirtyOk: true}
	applyFindReplaceDefaults(&a)
	a.dryRun = false
	target := filepath.Join(ws, "vendor", "mirror.git", "config")
	_, _, _, err := NewFindReplace(deps).findReplaceProcessFile(context.Background(), target, a, nil)
	requireGitAdminRefusal(t, err)
	if b, _ := os.ReadFile(target); string(b) != gitConfigOriginal {
		t.Errorf("the bare repository's config was rewritten: %q", b)
	}
}

// TestPathPolicy_GitAdminGuardIgnoresGitAboveTheRoot: a worktree some tool
// parks under .git/ and that is pinned as its own root stays writable, while
// git metadata below that root is still refused.
func TestPathPolicy_GitAdminGuardIgnoresGitAboveTheRoot(t *testing.T) {
	outer := evalTempDir(t)
	root := filepath.Join(outer, ".git", "parked-worktrees", "main")
	if err := os.MkdirAll(filepath.Join(root, "src"), 0o755); err != nil {
		t.Fatal(err)
	}
	pol := NewPathPolicy(root, []AllowedRoot{{Path: root, Access: AccessReadWrite, Label: "workspace"}})
	if _, err := pol.Check(filepath.Join(root, "src", "a.go"), AccessReadWrite); err != nil {
		t.Errorf("write inside a root parked under .git refused: %v", err)
	}
	_, err := pol.Check(filepath.Join(root, ".git", "config"), AccessReadWrite)
	requireGitAdminRefusal(t, err)
}
