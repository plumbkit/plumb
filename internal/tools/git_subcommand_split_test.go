package tools

import (
	"slices"
	"strings"
	"testing"

	"github.com/plumbkit/plumb/internal/stats"
)

// A subcommand that carries args is read as verb plus args, and lands in the
// same tier as the canonical call; nothing the split produces escapes a check
// the canonical form would meet.
func TestSplitGitSubcommand_SameTierAsCanonical(t *testing.T) {
	for _, c := range []struct {
		sub       string
		args      []string
		wantSub   string
		wantArgs  []string
		wantTier  gitTier
		wantSplit bool
	}{
		{"worktree list", nil, "worktree", []string{"list"}, tierRead, true},
		{"worktree add", []string{"-b", "x", "/w/x"}, "worktree", []string{"add", "-b", "x", "/w/x"}, tierWrite, true},
		{"worktree remove", []string{"/w/x"}, "worktree", []string{"remove", "/w/x"}, tierWrite, true},
		{"worktree prune", nil, "worktree", []string{"prune"}, tierDestructive, true},
		{"stash drop", nil, "stash", []string{"drop"}, tierDestructive, true},
		{"status -s", nil, "status", []string{"-s"}, tierRead, true},
		{"log -n 5 --oneline", nil, "log", []string{"-n", "5", "--oneline"}, tierRead, true},
		{"git diff --stat", nil, "diff", []string{"--stat"}, tierRead, true},
		{"  status  ", nil, "status", nil, tierRead, false},
	} {
		got, note, err := splitGitSubcommand(gitToolArgs{Subcommand: c.sub, Args: c.args})
		if err != nil {
			t.Errorf("%q: %v", c.sub, err)
			continue
		}
		if got.Subcommand != c.wantSub || !slices.Equal(got.Args, c.wantArgs) {
			t.Errorf("%q → %q %q, want %q %q", c.sub, got.Subcommand, got.Args, c.wantSub, c.wantArgs)
		}
		if (note != "") != c.wantSplit {
			t.Errorf("%q: note %q, want a note: %v", c.sub, note, c.wantSplit)
		}
		canon, err := classifyGitCall(gitToolArgs{Subcommand: c.wantSub, Args: c.wantArgs})
		if err != nil {
			t.Fatalf("%q canonical form refused: %v", c.sub, err)
		}
		tier, err := classifyGitCall(got)
		if err != nil || tier != canon || tier != c.wantTier {
			t.Errorf("%q: tier %v (%v), canonical %v, want %v", c.sub, tier, err, canon, c.wantTier)
		}
	}
}

// What the split cannot read the way a shell would is refused, and what it
// reads still meets every check after it.
func TestSplitGitSubcommand_Refusals(t *testing.T) {
	for _, sub := range []string{
		`commit -m "two words"`,
		`log --format='%H'`,
		"diff $(touch x)",
		"show `id`",
		`grep a\ b`,
	} {
		if _, _, err := splitGitSubcommand(gitToolArgs{Subcommand: sub}); err == nil ||
			!strings.Contains(err.Error(), "each argument as its own element of args") {
			t.Errorf("%q: want the shell-text refusal, got %v", sub, err)
		}
	}
	// Split words meet the global-flag denylist and the unknown-verb refusal;
	// a bare "git" is left alone and refused as an unknown verb.
	for _, sub := range []string{"status -c core.pager=sh", "worktree frobnicate", "filter-branch HEAD", " git ", "git git status"} {
		a, _, err := splitGitSubcommand(gitToolArgs{Subcommand: sub})
		if err != nil {
			t.Fatalf("%q: %v", sub, err)
		}
		if _, err := classifyGitCall(a); err == nil {
			t.Errorf("%q split into an allowed call", sub)
		}
	}
}

// Through Execute: the split runs before the tier gate and before validate,
// and the note reaches the output of the call that worked.
func TestGit_TwoWordSubcommandThroughExecute(t *testing.T) {
	// A destructive verb inside the subcommand string is still gated as one.
	tool := NewGit(WriteDeps{}, func() GitPolicy { return GitPolicy{AllowWrites: true} })
	_, err := callGit(t, tool, map[string]any{"subcommand": "worktree prune", "confirm": true})
	if err == nil || !strings.Contains(err.Error(), "destructive operations are disabled") {
		t.Fatalf("worktree prune: want destructive-tier refusal, got %v", err)
	}
	// amend is checked against the verb, not the whole string.
	_, err = callGit(t, tool, map[string]any{"subcommand": "status -s", "amend": true})
	if err == nil || !strings.Contains(err.Error(), `not "status"`) {
		t.Fatalf("amend on a split status: want the amend refusal naming status, got %v", err)
	}

	requireGit(t)
	dir := initTestRepo(t)
	out, err := callGit(t, tool, map[string]any{"subcommand": "worktree list", "repo": dir})
	if err != nil {
		t.Fatalf("worktree list: %v", err)
	}
	if !strings.Contains(out, `read subcommand "worktree list" as subcommand "worktree"`) {
		t.Errorf("no split note in output:\n%s", out)
	}
}

// add and commit take no args, so their words in subcommand are refused, not
// dropped: a split `commit --amend` must not become a plain commit (review).
func TestSplitGitSubcommand_AddCommitRefuseArgs(t *testing.T) {
	for _, sub := range []string{"commit --amend", "commit -a", "add .", "git commit -m x"} {
		if _, _, err := splitGitSubcommand(gitToolArgs{Subcommand: sub}); err == nil ||
			!strings.Contains(err.Error(), "takes none in args") {
			t.Errorf("%q: want the add/commit refusal, got %v", sub, err)
		}
	}
	if a, _, err := splitGitSubcommand(gitToolArgs{Subcommand: " commit "}); err != nil || a.Subcommand != "commit" {
		t.Errorf("padded commit: %q %v", a.Subcommand, err)
	}
}

// The peer write feed classifies a recorded call as Execute ran it.
func TestGitCallTier_ReadsSplitSubcommands(t *testing.T) {
	for in, want := range map[string]gitTier{
		`{"subcommand":"worktree add","args":["/w/x"]}`: tierWrite,
		`{"subcommand":"status -s"}`:                    tierRead,
		`{"subcommand":"worktree prune"}`:               tierDestructive,
		`{"subcommand":"commit --amend"}`:               tierReject,
		`{"subcommand":"log --format='%H'"}`:            tierReject,
	} {
		if got := gitCallTier(in); got != want {
			t.Errorf("%s: tier %v, want %v", in, got, want)
		}
	}

	w := stats.RecentCall{Tool: "git", Success: true, InputJSON: `{"subcommand":" commit "}`, OutputText: "abc1234 add x"}
	if sha, _, ok := gitCommitAttribution(w); !ok || sha != "abc1234" {
		t.Errorf("padded commit not attributed: %q %v", sha, ok)
	}
}
