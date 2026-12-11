package tools

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/plumbkit/plumb/internal/toolerror"
)

// git_rebase_guard_test.go pins what a rebase lowered to the write tier must
// never do, whatever the repository's own config says: move a branch other
// than the one being rebased (rebase.updateRefs), stash and reapply the
// caller's uncommitted work (rebase.autoStash), or keep merge commits
// (rebase.rebaseMerges). It also pins that a tag sharing a branch's name
// cannot disguise a protected branch, and that every rebase stop that moved
// HEAD is recorded for the session's peers.

// protectedMainGit is a writes-only tool on repo with the default protected
// branches.
func protectedMainGit(repo string) *Git {
	return NewGit(
		WriteDeps{WorkspaceFn: func(context.Context) string { return repo }},
		func() GitPolicy { return GitPolicy{AllowWrites: true, ProtectedBranches: []string{"main", "master"}} },
	)
}

// TestGit_RebaseUpdateRefsConfigLeavesProtectedBranchAlone: with
// rebase.updateRefs=true, a lowered `rebase origin/main` on feat2 (which
// branched from an unpushed commit on main) used to move the protected local
// main along with it.
func TestGit_RebaseUpdateRefsConfigLeavesProtectedBranchAlone(t *testing.T) {
	t.Parallel()
	repo := rebaseRemoteFixture(t)
	gwGit(t, repo, "switch", "-q", "main")
	gwWrite(t, repo, "u.txt", "unpushed\n")
	gwGit(t, repo, "add", "u.txt")
	gwGit(t, repo, "commit", "-q", "-m", "unpushed main")
	gwGit(t, repo, "switch", "-q", "-c", "feat2")
	gwWrite(t, repo, "g.txt", "g\n")
	gwGit(t, repo, "add", "g.txt")
	gwGit(t, repo, "commit", "-q", "-m", "feat2 work")
	gwGit(t, repo, "switch", "-q", "--detach", "origin/main")
	gwWrite(t, repo, "o.txt", "o\n")
	gwGit(t, repo, "add", "o.txt")
	gwGit(t, repo, "commit", "-q", "-m", "upstream")
	gwGit(t, repo, "push", "-q", "origin", "HEAD:main")
	gwGit(t, repo, "fetch", "-q")
	gwGit(t, repo, "switch", "-q", "feat2")
	gwGit(t, repo, "config", "rebase.updateRefs", "true")
	mainBefore := gwGit(t, repo, "rev-parse", "main")
	feat2Before := gwGit(t, repo, "rev-parse", "feat2")

	out, err := callGit(t, protectedMainGit(repo), map[string]any{"subcommand": "rebase", "args": []string{"origin/main"}})
	if err != nil {
		t.Fatalf("rebase origin/main on feat2 under writes-only: %v", err)
	}
	if after := gwGit(t, repo, "rev-parse", "main"); after != mainBefore {
		t.Errorf("a write-tier rebase moved protected main %s -> %s:\n%s", mainBefore, after, out)
	}
	if gwGit(t, repo, "rev-parse", "feat2") == feat2Before {
		t.Errorf("control: feat2 itself was not rebased:\n%s", out)
	}
}

// TestGit_RebaseAutoStashConfigIsIgnored: with rebase.autoStash=true a lowered
// rebase on a dirty tree used to stash the edit and reapply it afterwards, so
// the reported undo (reset --hard) would have thrown the edit away. Forced off,
// git refuses the rebase and the edit stays where it was.
func TestGit_RebaseAutoStashConfigIsIgnored(t *testing.T) {
	t.Parallel()
	repo := rebaseRemoteFixture(t)
	gwWrite(t, repo, "f.txt", "dirty\n")
	gwGit(t, repo, "config", "rebase.autoStash", "true")
	head := gwGit(t, repo, "rev-parse", "HEAD")

	out, err := callGit(t, writesOnlyGit(repo), map[string]any{"subcommand": "rebase", "args": []string{"origin/main"}})
	if err == nil {
		t.Fatalf("a write-tier rebase ran on a dirty tree:\n%s", out)
	}
	if body, _ := os.ReadFile(filepath.Join(repo, "f.txt")); string(body) != "dirty\n" {
		t.Errorf("f.txt = %q, want the uncommitted edit untouched", body)
	}
	if stashes := gwGit(t, repo, "stash", "list"); stashes != "" {
		t.Errorf("stash list = %q, want no autostash", stashes)
	}
	if now := gwGit(t, repo, "rev-parse", "HEAD"); now != head {
		t.Errorf("HEAD moved %s -> %s", head, now)
	}
}

// TestGit_RebaseMergesConfigIsIgnored: rebase.rebaseMerges=true would replay a
// merge commit as a merge; a write-tier rebase does the plain replay the
// evidence and the undo note were computed for.
func TestGit_RebaseMergesConfigIsIgnored(t *testing.T) {
	t.Parallel()
	repo := rebaseRemoteFixture(t)
	gwGit(t, repo, "switch", "-q", "-c", "side")
	gwWrite(t, repo, "s.txt", "side\n")
	gwGit(t, repo, "add", "s.txt")
	gwGit(t, repo, "commit", "-q", "-m", "side work")
	gwGit(t, repo, "switch", "-q", "feat")
	gwWrite(t, repo, "f2.txt", "f2\n")
	gwGit(t, repo, "add", "f2.txt")
	gwGit(t, repo, "commit", "-q", "-m", "more feat work")
	gwGit(t, repo, "merge", "-q", "--no-ff", "-m", "merge side", "side")
	gwGit(t, repo, "config", "rebase.rebaseMerges", "true")

	if out, err := callGit(t, writesOnlyGit(repo), map[string]any{"subcommand": "rebase", "args": []string{"origin/main"}}); err != nil {
		t.Fatalf("rebase under writes-only: %v\n%s", err, out)
	}
	if merges := gwGit(t, repo, "rev-list", "--merges", "origin/main..HEAD"); merges != "" {
		t.Errorf("the rebased branch kept merge commits %q; a write-tier rebase replays them flat", merges)
	}
}

// tagShadowedMain is the fixture checked out on main with an unpushed commit,
// so rebasing main would rewrite it.
func tagShadowedMain(t *testing.T) string {
	t.Helper()
	repo := rebaseRemoteFixture(t)
	gwGit(t, repo, "switch", "-q", "main")
	gwWrite(t, repo, "local.txt", "unpushed\n")
	gwGit(t, repo, "add", "local.txt")
	gwGit(t, repo, "commit", "-q", "-m", "unpushed on main")
	return repo
}

// TestGitRebaseProbe_TagCannotDisguiseAProtectedBranch: a tag named main makes
// `symbolic-ref --short HEAD` print heads/main, which no protected name
// matched, so rebasing main ran at the write tier.
func TestGitRebaseProbe_TagCannotDisguiseAProtectedBranch(t *testing.T) {
	t.Parallel()
	policy := GitPolicy{ProtectedBranches: []string{"main", "master"}}
	for _, c := range []struct {
		name  string
		setup [][]string
	}{
		{"control: on main", nil},
		{"tag main", [][]string{{"tag", "main"}}},
		{"tag main and branch heads/main", [][]string{{"tag", "main"}, {"branch", "heads/main", "HEAD"}}},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			repo := tagShadowedMain(t)
			for _, s := range c.setup {
				gwGit(t, repo, s...)
			}
			got, why := realRebaseTier(t, repo, policy, "--onto", "origin/main~1", "origin/main")
			if got != tierDestructive || !strings.Contains(why, `branch "main" is protected`) {
				t.Errorf("tier %s (%q), want destructive naming main as protected", gitTierNames[got], why)
			}
		})
	}
}

// TestGit_TagShadowedProtectedBranchIsNotRebased is the end-to-end form: every
// step at the write tier under the default protected list.
func TestGit_TagShadowedProtectedBranchIsNotRebased(t *testing.T) {
	t.Parallel()
	repo := tagShadowedMain(t)
	g := protectedMainGit(repo)
	before := gwGit(t, repo, "rev-parse", "refs/heads/main")
	for _, call := range []map[string]any{
		{"subcommand": "tag", "args": []string{"main"}},
		{"subcommand": "branch", "args": []string{"heads/main", "HEAD"}},
	} {
		if _, err := callGit(t, g, call); err != nil {
			t.Fatalf("%v: %v", call, err)
		}
	}
	_, err := callGit(t, g, map[string]any{"subcommand": "rebase", "args": []string{"--onto", "origin/main~1", "origin/main"}})
	if err == nil || !strings.Contains(err.Error(), "protected") {
		t.Errorf("rebasing the tag-shadowed main: want the destructive refusal naming the protection, got %v", err)
	}
	if after := gwGit(t, repo, "rev-parse", "refs/heads/main"); after != before {
		t.Errorf("protected main rewritten at the write tier: %s -> %s", before, after)
	}
}

// TestGit_RebaseOfATagShadowedBranchNamesTheBranch: a tag named like the
// (unprotected) branch must not change what the rebase reads or reports.
func TestGit_RebaseOfATagShadowedBranchNamesTheBranch(t *testing.T) {
	t.Parallel()
	repo := rebaseRemoteFixture(t)
	gwGit(t, repo, "tag", "feat")
	out, err := callGit(t, writesOnlyGit(repo), map[string]any{"subcommand": "rebase", "args": []string{"origin/main"}})
	if err != nil {
		t.Fatalf("rebase of feat with a tag named feat: %v", err)
	}
	for _, want := range []string{"# plumb-note: rebased feat from ", "push --force-with-lease origin feat"} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
}

// TestCheckPushProtection_HeadsPrefixedProtectedBranch: git reads a push
// refspec "heads/main" as refs/heads/main, so the force-push guard must too.
func TestCheckPushProtection_HeadsPrefixedProtectedBranch(t *testing.T) {
	p := GitPolicy{AllowPush: true, ProtectedBranches: []string{"main"}}
	for _, args := range [][]string{
		{"--force", "origin", "heads/main"},
		{"origin", "+heads/main"},
		{"--force", "origin", "feat:heads/main"},
		{"--force", "origin", "refs/heads/main"},
	} {
		if err := checkPushProtection(gitToolArgs{Subcommand: "push", Args: args}, p, tierNetwork); err == nil {
			t.Errorf("push %v: want the protected-branch refusal", args)
		}
	}
	if err := checkPushProtection(gitToolArgs{Subcommand: "push", Args: []string{"--force", "origin", "feat"}}, p, tierNetwork); err != nil {
		t.Errorf("control: force-pushing feat: %v", err)
	}
}

// TestGitRebaseProbe_ApplyBackendAndUpdateRefsState: the apply backend keeps
// its state in rebase-apply, and a rebase started elsewhere with --update-refs
// would move other branches on --continue, so it stays destructive.
func TestGitRebaseProbe_ApplyBackendAndUpdateRefsState(t *testing.T) {
	t.Parallel()
	t.Run("rebase-apply in progress", func(t *testing.T) {
		t.Parallel()
		repo := rebaseRemoteFixture(t)
		dir := gwGit(t, repo, "rev-parse", "--git-path", "rebase-apply")
		if !filepath.IsAbs(dir) {
			dir = filepath.Join(repo, dir)
		}
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if got, why := realRebaseTier(t, repo, GitPolicy{}, "--abort"); got != tierWrite {
			t.Errorf("--abort with rebase-apply present: tier %s (%q), want write", gitTierNames[got], why)
		}
	})
	t.Run("continue would update other refs", func(t *testing.T) {
		t.Parallel()
		repo, base, _ := conflictRepo(t)
		gwGit(t, repo, "config", "--unset", "core.editor")
		gwGit(t, repo, "switch", "-q", "topic")
		gwGit(t, repo, "branch", "mid")
		cmd := gitCommand(t.Context(), "rebase", "--update-refs", base)
		cmd.Dir = repo
		if out, err := cmd.CombinedOutput(); err == nil {
			t.Fatalf("the rebase was expected to stop on a conflict:\n%s", out)
		}
		resolveConflict(t, repo)
		if got, why := realRebaseTier(t, repo, GitPolicy{}, "--continue"); got != tierDestructive || !strings.Contains(why, "update-refs") {
			t.Errorf("--continue of an --update-refs rebase: tier %s (%q), want destructive naming update-refs", gitTierNames[got], why)
		}
	})
}

// TestGit_RebaseStopWithoutConflictsRecordsTheMover: a rebase can stop with no
// unmerged path (an untracked file the next pick would overwrite) and still
// have moved HEAD; a peer's next write must be refused until it re-checks.
func TestGit_RebaseStopWithoutConflictsRecordsTheMover(t *testing.T) {
	t.Parallel()
	repo, base, _ := conflictRepo(t)
	gwGit(t, repo, "config", "--unset", "core.editor")
	gwGit(t, repo, "switch", "-q", "-c", "work", base)
	gwWrite(t, repo, "n.txt", "tracked\n")
	gwGit(t, repo, "add", "n.txt")
	gwGit(t, repo, "commit", "-q", "-m", "add n")
	gwGit(t, repo, "rm", "-q", "n.txt")
	gwGit(t, repo, "commit", "-q", "-m", "drop n")
	gwGit(t, repo, "switch", "-q", base)
	gwWrite(t, repo, "x.txt", "base moves\n")
	gwGit(t, repo, "add", "x.txt")
	gwGit(t, repo, "commit", "-q", "-m", "base moves")
	gwGit(t, repo, "switch", "-q", "work")
	gwWrite(t, repo, "n.txt", "untracked\n")

	sessA := sessionGitTool(repo, "sess-a", "amber-fox")
	sessB := sessionGitTool(repo, "sess-b", "blue-heron")
	for _, s := range []*Git{sessA, sessB} {
		if _, err := callGit(t, s, map[string]any{"subcommand": "status"}); err != nil {
			t.Fatalf("baseline status: %v", err)
		}
	}
	if _, err := callGit(t, sessA, map[string]any{"subcommand": "rebase", "args": []string{base}, "confirm": true}); err == nil {
		t.Fatal("the rebase was expected to stop on the untracked file")
	}
	if unmerged := gwGit(t, repo, "diff", "--name-only", "--diff-filter=U"); unmerged != "" {
		t.Fatalf("fixture: want a stop with no unmerged paths, got %q", unmerged)
	}
	gwWrite(t, repo, "b.txt", "peer\n")
	_, err := callGit(t, sessB, map[string]any{"subcommand": "add", "files": []string{"b.txt"}})
	te, ok := toolerror.Classify(err)
	if !ok || te.Kind != toolerror.KindConcurrentRefMove || !strings.Contains(err.Error(), "amber-fox") {
		t.Errorf("peer write after a rebase that stopped without conflicts: want the ref-move refusal naming amber-fox, got %v", err)
	}
}
