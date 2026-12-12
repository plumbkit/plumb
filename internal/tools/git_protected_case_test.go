package tools

import (
	"strings"
	"testing"
)

// caseRepo is a repository whose only branch is named branch, with one commit
// to replay on top of a "base" branch, and core.ignoreCase set to ignoreCase
// ("" leaves it unset). The branch is named with symbolic-ref before the first
// commit, so it is a real branch with history, not an unborn one that would
// make git fail for an unrelated reason.
func caseRepo(t *testing.T, branch, ignoreCase string) string {
	t.Helper()
	requireGit(t)
	repo := t.TempDir()
	gwGit(t, repo, "init", "-q")
	gwGit(t, repo, "symbolic-ref", "HEAD", "refs/heads/"+branch)
	for _, kv := range [][2]string{
		{"user.email", "test@example.com"},
		{"user.name", "Test User"},
		{"commit.gpgsign", "false"},
		{"core.hooksPath", repo + "/.git/hooks"},
	} {
		gwGit(t, repo, "config", kv[0], kv[1])
	}
	// git init on a case-insensitive file system writes core.ignoreCase itself, so
	// the setting is always forced, never left to the host. Unsetting a key that is
	// absent exits 5 (a Linux init writes none), so it is set first and then unset.
	if ignoreCase == "" {
		gwGit(t, repo, "config", "core.ignoreCase", "true")
		gwGit(t, repo, "config", "--unset", "core.ignoreCase")
	} else {
		gwGit(t, repo, "config", "core.ignoreCase", ignoreCase)
	}
	gwWrite(t, repo, "a.txt", "a\n")
	gwGit(t, repo, "add", "a.txt")
	gwGit(t, repo, "commit", "-q", "-m", "first")
	gwGit(t, repo, "branch", "base")
	gwWrite(t, repo, "b.txt", "b\n")
	gwGit(t, repo, "add", "b.txt")
	gwGit(t, repo, "commit", "-q", "-m", "second")
	return repo
}

// TestRefineRebase_ProtectedBranchHonoursCoreIgnoreCase: on a case-insensitive
// repository (a default macOS or Windows checkout) the branch refs/heads/Main is
// the same ref as refs/heads/main, so rebasing "Main" rewrites the protected
// "main". The compare was exact, and let it through at the write tier. It stays
// exact where git itself tells the two names apart.
//
// Every row rebases the same branch onto the same base, so the unprotected
// rows are the controls for the protected ones: the call is lowered to the write
// tier when the branch is not protected, and what keeps it destructive is the
// protection and nothing else.
func TestRefineRebase_ProtectedBranchHonoursCoreIgnoreCase(t *testing.T) {
	t.Parallel()
	policy := GitPolicy{ProtectedBranches: []string{"main"}}
	for _, c := range []struct {
		name, branch, ignoreCase string
		protected                bool
	}{
		{"exact name", "main", "false", true},
		{"exact name on a case-insensitive repository", "main", "true", true},
		{"other case on a case-insensitive repository", "Main", "true", true},
		{"upper case on a case-insensitive repository", "MAIN", "true", true},
		{"other case on a case-sensitive repository", "Main", "false", false},
		{"other case with core.ignoreCase unset", "Main", "", false},
		{"unrelated name on a case-insensitive repository", "feat", "true", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			repo := caseRepo(t, c.branch, c.ignoreCase)
			got, why := realRebaseTier(t, repo, policy, "base")
			if c.protected {
				if got != tierDestructive || !strings.Contains(why, "protected") {
					t.Errorf("branch %q (core.ignoreCase=%q): tier %s (%q), want destructive naming the protected branch", c.branch, c.ignoreCase, gitTierNames[got], why)
				}
				return
			}
			if got != tierWrite {
				t.Errorf("branch %q (core.ignoreCase=%q): tier %s (%q), want write: nothing protects it", c.branch, c.ignoreCase, gitTierNames[got], why)
			}
		})
	}
}

// TestCheckPushProtection_RefspecCaseIsFolded: a force push names a branch on
// the remote, and a remote on a case-insensitive file system treats Main and main
// as one ref, so `push --force origin HEAD:Main` rewrites the protected main there.
// Which remotes fold is not knowable from here (this repository's core.ignoreCase
// says nothing about the remote's file system), so the refusal folds case
// unconditionally: a force push to a differently-cased spelling of a protected
// branch is refused whatever the remote does. The cost is a branch that differs
// from a protected one only in case cannot be force-pushed through plumb; the
// controls show a branch that merely resembles one still can.
func TestCheckPushProtection_RefspecCaseIsFolded(t *testing.T) {
	p := GitPolicy{ProtectedBranches: []string{"main"}}
	for _, c := range []struct {
		args    []string
		refused bool
	}{
		{[]string{"--force", "origin", "HEAD:Main"}, true},
		{[]string{"--force", "origin", "Main"}, true},
		{[]string{"-f", "origin", "MAIN"}, true},
		{[]string{"origin", "+feat:Main"}, true},
		{[]string{"origin", "+Main"}, true},
		{[]string{"--force", "origin", "refs/heads/Main"}, true},
		{[]string{"--force", "origin", "feat:heads/MAIN"}, true},
		// Controls: the exact name is refused, and nothing else is.
		{[]string{"--force", "origin", "HEAD:main"}, true},
		{[]string{"--force", "origin", "HEAD:Mainline"}, false},
		{[]string{"--force", "origin", "HEAD:feat"}, false},
		// Not a force push, so no protected-branch refusal at all.
		{[]string{"origin", "HEAD:Main"}, false},
	} {
		err := checkPushProtection(gitToolArgs{Subcommand: "push", Args: c.args}, p, tierNetwork)
		switch {
		case c.refused && (err == nil || !strings.Contains(err.Error(), "force-pushing protected")):
			t.Errorf("push %v: err = %v, want the protected-branch refusal", c.args, err)
		case !c.refused && err != nil:
			t.Errorf("push %v: refused: %v", c.args, err)
		}
	}
}

// TestIsProtectedBranch_IgnoreCase is the compare on its own: the same refspec
// shapes match with and without the flag, and the flag only widens a name's case.
func TestIsProtectedBranch_IgnoreCase(t *testing.T) {
	protected := []string{"main", "release"}
	for _, c := range []struct {
		arg        string
		ignoreCase bool
		want       bool
	}{
		{"main", false, true},
		{"+main", false, true},
		{"refs/heads/main", false, true},
		{"HEAD:heads/main", false, true},
		{"feat:main", true, true},
		{"Main", false, false},
		{"Main", true, true},
		{"+REFS/HEADS/main", true, false}, // the ref prefix is lower case in git, whatever the file system
		{"refs/heads/RELEASE", true, true},
		{"mains", true, false},
		{"feat", true, false},
		{"-f", true, false},
	} {
		if got := isProtectedBranch(c.arg, protected, c.ignoreCase); got != c.want {
			t.Errorf("isProtectedBranch(%q, ignoreCase=%v) = %v, want %v", c.arg, c.ignoreCase, got, c.want)
		}
	}
}
