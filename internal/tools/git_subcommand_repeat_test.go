package tools

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestGit_RepeatedSubcommandInArgsRefused pins the guard against the observed
// caller slip: the subcommand given twice, the duplicate leading args. On the
// remote-leading verbs git then resolves the stray verb as the remote name and
// fails with the cryptic "does not appear to be a git repository" (verified
// against git 2.x), which has driven agents out of the plumb lane to shell git.
func TestGit_RepeatedSubcommandInArgsRefused(t *testing.T) {
	tool := NewGit(WriteDeps{}, nil)
	for _, sub := range []string{"push", "fetch", "pull"} {
		_, err := callGit(t, tool, map[string]any{"subcommand": sub, "args": []string{sub, "origin", "main"}})
		if err == nil || !strings.Contains(err.Error(), "must not repeat the subcommand") {
			t.Fatalf("git %s with duplicated leading arg: want the duplicated-subcommand refusal, got %v", sub, err)
		}
	}
}

// The refusal must not over-trigger: the correct arg shape gets past this
// check (it fails later, on policy — the nil policy refuses the network
// tier), and `git stash push`, whose first argument legitimately repeats a
// verb, is outside the guard entirely.
func TestGit_RepeatedSubcommandGuardDoesNotOverTrigger(t *testing.T) {
	tool := NewGit(WriteDeps{}, nil)
	if _, err := callGit(t, tool, map[string]any{"subcommand": "push", "args": []string{"origin", "main"}}); err != nil &&
		strings.Contains(err.Error(), "must not repeat the subcommand") {
		t.Fatalf("correct arg shape flagged as a duplicated subcommand: %v", err)
	}
	if _, err := callGit(t, tool, map[string]any{"subcommand": "stash", "args": []string{"push"}}); err != nil &&
		strings.Contains(err.Error(), "must not repeat the subcommand") {
		t.Fatalf("stash push wrongly caught by the duplicated-subcommand guard: %v", err)
	}
}

// A repeated verb used to reach git as a pathspec that matched nothing, so status
// answered "(no output)" for a dirty tree. It is refused by name; the same call
// without the repeat, and a path that really has the verb's name, still work.
func TestGit_RepeatedSubcommandNeverReadsAsAnEmptyAnswer(t *testing.T) {
	requireGit(t)
	dir := initTestRepo(t)
	if err := os.WriteFile(filepath.Join(dir, "status"), []byte("x\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	tool := NewGit(WriteDeps{}, func() GitPolicy { return GitPolicy{AllowWrites: true} })

	for _, tc := range []struct {
		sub  string
		args []string
	}{
		{"status", []string{"status", "--porcelain"}},
		{"status", []string{"git", "status", "--porcelain"}},
		{"status status", []string{"--porcelain"}},
		{"ls-files", []string{"ls-files"}},
		{"branch", []string{"branch", "--list"}},
	} {
		out, err := callGit(t, tool, map[string]any{"subcommand": tc.sub, "args": tc.args, "repo": dir})
		if err == nil || !strings.Contains(err.Error(), "must not repeat the subcommand") {
			t.Errorf("%s %q: want the repeat refused by name, got out=%q err=%v", tc.sub, tc.args, out, err)
		}
	}
	for _, args := range [][]string{{"--porcelain"}, {"--porcelain", "status"}, {"--", "status"}} {
		out, err := callGit(t, tool, map[string]any{"subcommand": "status", "args": args, "repo": dir})
		if err != nil || !strings.Contains(out, "status") {
			t.Errorf("status %q: want the untracked file named, got out=%q err=%v", args, out, err)
		}
	}
}

// The way out the refusal names for a branch spelled like the verb must reach the
// branch.
func TestGit_RepeatedSubcommandRemedyReachesABranch(t *testing.T) {
	requireGit(t)
	dir := initTestRepo(t)
	gitRun(t, dir, "branch", "log")
	tool := NewGit(WriteDeps{}, nil)
	out, err := callGit(t, tool, map[string]any{"subcommand": "log", "args": []string{"--end-of-options", "log"}, "repo": dir})
	if err != nil || !strings.Contains(out, "commit ") {
		t.Fatalf("log --end-of-options log: want the branch's history, got out=%q err=%v", out, err)
	}
}
