package tools

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/plumbkit/plumb/internal/toolerror"
)

// git_rebase_test.go pins which rebases run at the write tier: the start form
// and --continue/--abort, each only on evidence, and nothing else.

// goodRebaseFacts is a branch every start-evidence check passes on.
var goodRebaseFacts = rebaseStartFacts{branch: "feat", reflog: true}

// stubRebase is a rebaseProbe with fixed answers.
func stubRebase(f rebaseStartFacts, startErr error, inProgress, unmerged bool, stateErr error) *rebaseProbe {
	return &rebaseProbe{
		state: func() (rebaseStateFacts, error) {
			return rebaseStateFacts{inProgress: inProgress, unmerged: unmerged}, stateErr
		},
		start: func(string) (rebaseStartFacts, error) { return f, startErr },
	}
}

func TestRefineRebase_Forms(t *testing.T) {
	good := stubRebase(goodRebaseFacts, nil, false, false, nil)
	for _, c := range []struct {
		args []string
		want gitTier
	}{
		// The start forms.
		{[]string{"main"}, tierWrite},
		{[]string{"origin/main"}, tierWrite},
		{[]string{"--onto", "main", "HEAD~2"}, tierWrite},
		{[]string{"--onto=main", "up"}, tierWrite},
		{[]string{"up", "--onto", "main"}, tierWrite},
		{[]string{"--ont", "main", "up"}, tierWrite}, // git expands the abbreviation
		{[]string{"--o=main", "up"}, tierWrite},
		// Everything else on a start: an option the allowlist does not vouch for.
		{[]string{"-i", "up"}, tierDestructive},
		{[]string{"--interactive", "up"}, tierDestructive},
		{[]string{"--exec", "make", "up"}, tierDestructive},
		{[]string{"--exe=make", "up"}, tierDestructive},
		{[]string{"-x", "make", "up"}, tierDestructive},
		{[]string{"-xmake", "up"}, tierDestructive},
		{[]string{"up", "-x", "make"}, tierDestructive},
		{[]string{"--onto", "main", "-xmake", "up"}, tierDestructive},
		{[]string{"--root"}, tierDestructive},
		{[]string{"--root", "up"}, tierDestructive},
		{[]string{"--autosquash", "up"}, tierDestructive},
		{[]string{"-s", "ort", "up"}, tierDestructive},
		{[]string{"--strategy=ours", "up"}, tierDestructive},
		{[]string{"-X", "theirs", "up"}, tierDestructive},
		{[]string{"--update-refs", "up"}, tierDestructive},
		{[]string{"--rebase-merges", "up"}, tierDestructive},
		{[]string{"-r", "up"}, tierDestructive},
		{[]string{"--autostash", "up"}, tierDestructive},
		{[]string{"--no-verify", "up"}, tierDestructive},
		{[]string{"--keep-base", "up"}, tierDestructive},
		{[]string{"--fork-point", "up"}, tierDestructive},
		{[]string{"-q", "up"}, tierDestructive},
		{[]string{"-Skey", "up"}, tierDestructive},
		{[]string{"--no-onto", "up"}, tierDestructive},
		{[]string{"up", "feat"}, tierDestructive}, // <upstream> <branch> switches branch first
		{nil, tierDestructive},                    // the configured upstream, unseen
		{[]string{"--onto", "main"}, tierDestructive},
		{[]string{"--onto", "a", "--onto", "b", "up"}, tierDestructive},
		{[]string{"--", "up"}, tierDestructive},
		{[]string{"--end-of-options", "up"}, tierDestructive},
		// -x hidden where a value goes: git reads it as --onto's value, a revision
		// named "-x"; a dash-leading revision is never lowered.
		{[]string{"--onto", "-x", "up"}, tierDestructive},
		{[]string{"--onto=-x", "up"}, tierDestructive},
		{[]string{"-C", "-x", "up"}, tierDestructive},
		{[]string{"^up"}, tierDestructive},
		{[]string{"a..b"}, tierDestructive},
		{[]string{"--onto", "a..b", "up"}, tierDestructive},
		// The state forms that stay destructive whatever the state.
		{[]string{"--skip"}, tierDestructive},
		{[]string{"--quit"}, tierDestructive},
		{[]string{"--edit-todo"}, tierDestructive},
		{[]string{"--continue", "up"}, tierDestructive},
		{[]string{"--abort", "--continue"}, tierDestructive},
		{[]string{"--continue=x"}, tierDestructive},
	} {
		got, why := refineRebase(c.args, tierDestructive, good, GitPolicy{})
		if got != c.want {
			t.Errorf("rebase %q: tier %s, want %s (%s)", c.args, gitTierNames[got], gitTierNames[c.want], why)
		}
		if got == tierDestructive && why == "" {
			t.Errorf("rebase %q stays destructive without saying why", c.args)
		}
	}
}

// TestRefineRebase_StartEvidence pairs each disqualifier with the same call on
// a repository that lacks only that one: the control lowers, so the refusal is
// about the disqualifier and nothing else.
func TestRefineRebase_StartEvidence(t *testing.T) {
	args := []string{"origin/main"}
	with := func(edit func(*rebaseStartFacts)) *rebaseProbe {
		f := goodRebaseFacts
		edit(&f)
		return stubRebase(f, nil, false, false, nil)
	}
	protected := GitPolicy{ProtectedBranches: []string{"main", "feat"}}
	for _, c := range []struct {
		name   string
		probe  *rebaseProbe
		policy GitPolicy
		why    string
	}{
		{"detached HEAD", with(func(f *rebaseStartFacts) { f.branch = "" }), GitPolicy{}, "detached"},
		{"protected branch", stubRebase(goodRebaseFacts, nil, false, false, nil), protected, "protected"},
		{"no reflog", with(func(f *rebaseStartFacts) { f.reflog = false }), GitPolicy{}, "logAllRefUpdates"},
		{"shared commit", with(func(f *rebaseStartFacts) { f.shared = true }), GitPolicy{}, "other than this branch's own"},
		{"git error", stubRebase(goodRebaseFacts, errors.New("boom"), false, false, nil), GitPolicy{}, "boom"},
		{"nil probe", nil, GitPolicy{}, "could not be inspected"},
	} {
		got, why := refineRebase(args, tierDestructive, c.probe, c.policy)
		if got != tierDestructive || !strings.Contains(why, c.why) {
			t.Errorf("%s: tier %s (%q), want destructive naming %q", c.name, gitTierNames[got], why, c.why)
		}
	}
	// The control: the same call with every check passing, and with the policy
	// protecting other branches only.
	if got, why := refineRebase(args, tierDestructive, with(func(*rebaseStartFacts) {}), GitPolicy{ProtectedBranches: []string{"main"}}); got != tierWrite {
		t.Errorf("control: tier %s (%s), want write", gitTierNames[got], why)
	}
	// A tier that is not destructive is never touched.
	if got, _ := refineRebase(args, tierRead, nil, GitPolicy{}); got != tierRead {
		t.Errorf("a read was re-tiered to %s", gitTierNames[got])
	}
}

func TestRefineRebase_StateForms(t *testing.T) {
	for _, c := range []struct {
		name                 string
		args                 []string
		inProgress, unmerged bool
		err                  error
		want                 gitTier
	}{
		{"continue", []string{"--continue"}, true, false, nil, tierWrite},
		{"continue abbreviated", []string{"--cont"}, true, false, nil, tierWrite},
		{"continue with unmerged paths", []string{"--continue"}, true, true, nil, tierDestructive},
		{"continue with no rebase", []string{"--continue"}, false, false, nil, tierDestructive},
		{"continue, git error", []string{"--continue"}, true, false, errors.New("boom"), tierDestructive},
		{"abort", []string{"--abort"}, true, true, nil, tierWrite},
		{"abort abbreviated", []string{"--ab"}, true, false, nil, tierWrite},
		{"abort with no rebase", []string{"--abort"}, false, false, nil, tierDestructive},
		{"abort, git error", []string{"--abort"}, true, false, errors.New("boom"), tierDestructive},
	} {
		probe := stubRebase(goodRebaseFacts, nil, c.inProgress, c.unmerged, c.err)
		if got, why := refineRebase(c.args, tierDestructive, probe, GitPolicy{}); got != c.want {
			t.Errorf("%s: tier %s (%s), want %s", c.name, gitTierNames[got], why, gitTierNames[c.want])
		}
	}
	updating := &rebaseProbe{state: func() (rebaseStateFacts, error) {
		return rebaseStateFacts{inProgress: true, updatesRefs: true}, nil
	}}
	if got, _ := refineRebase([]string{"--continue"}, tierDestructive, updating, GitPolicy{}); got != tierDestructive {
		t.Errorf("--continue of an --update-refs rebase: tier %s, want destructive", gitTierNames[got])
	}
	if got, _ := refineRebase([]string{"--abort"}, tierDestructive, updating, GitPolicy{}); got != tierWrite {
		t.Errorf("--abort of an --update-refs rebase: tier %s, want write (abort moves no other branch)", gitTierNames[got])
	}
	if got, _ := refineRebase([]string{"--continue"}, tierDestructive, nil, GitPolicy{}); got != tierDestructive {
		t.Errorf("--continue with no probe: tier %s, want destructive", gitTierNames[got])
	}
}

// rebaseRemoteFixture is a clone of a bare origin: main and feat are pushed,
// feat tracks origin/feat and carries one commit (f.txt), and main has moved on
// by one commit (m.txt) since feat branched. feat is checked out.
func rebaseRemoteFixture(t *testing.T) string {
	t.Helper()
	requireGit(t)
	origin := t.TempDir()
	gwGit(t, origin, "init", "-q", "--bare", "-b", "main")
	repo := initTestRepo(t)
	for _, s := range [][]string{
		{"branch", "-M", "main"},
		{"config", "commit.gpgsign", "false"},
		{"config", "core.hooksPath", filepath.Join(repo, ".git", "hooks")},
		{"remote", "add", "origin", origin},
		{"push", "-q", "-u", "origin", "main"},
	} {
		gwGit(t, repo, s...)
	}
	gwGit(t, repo, "switch", "-q", "-c", "feat")
	gwWrite(t, repo, "f.txt", "feat\n")
	gwGit(t, repo, "add", "f.txt")
	gwGit(t, repo, "commit", "-q", "-m", "feat work")
	gwGit(t, repo, "push", "-q", "-u", "origin", "feat")
	gwGit(t, repo, "switch", "-q", "main")
	gwWrite(t, repo, "m.txt", "main\n")
	gwGit(t, repo, "add", "m.txt")
	gwGit(t, repo, "commit", "-q", "-m", "main moves on")
	gwGit(t, repo, "push", "-q", "origin", "main")
	gwGit(t, repo, "switch", "-q", "feat")
	return repo
}

// realRebaseTier runs refineRebase with the real probe for repo.
func realRebaseTier(t *testing.T, repo string, policy GitPolicy, args ...string) (gitTier, string) {
	t.Helper()
	probe := writesOnlyGit(repo).rebaseProbeIn(context.Background(), gitToolArgs{})
	if probe == nil {
		t.Fatal("no rebase probe for a repository inside the workspace")
	}
	return refineRebase(args, tierDestructive, probe, policy)
}

// TestGitRebaseProbe_RealRepository drives the real probe. Each disqualifying
// repository is the fixture plus one change, so the fixture's own row is the
// positive control for all of them.
func TestGitRebaseProbe_RealRepository(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name  string
		setup [][]string
		args  []string
		want  gitTier
		why   string
	}{
		{"own published branch only", nil, []string{"origin/main"}, tierWrite, ""},
		{"onto form", nil, []string{"--onto", "origin/main", "main~1"}, tierWrite, ""},
		{"commit also on another remote branch", [][]string{{"push", "-q", "origin", "feat:other"}}, []string{"origin/main"}, tierDestructive, "other than this branch's own"},
		{"detached HEAD", [][]string{{"switch", "-q", "--detach"}}, []string{"origin/main"}, tierDestructive, "detached"},
		{"reflog off", [][]string{{"config", "core.logAllRefUpdates", "false"}}, []string{"origin/main"}, tierDestructive, "logAllRefUpdates"},
		// git init writes logAllRefUpdates = true; unset, git's default for a
		// repository with a working tree is still on.
		{"reflog unset", [][]string{{"config", "--unset", "core.logAllRefUpdates"}}, []string{"origin/main"}, tierWrite, ""},
		{"reflog always", [][]string{{"config", "core.logAllRefUpdates", "always"}}, []string{"origin/main"}, tierWrite, ""},
		{"unknown upstream", nil, []string{"nope"}, tierDestructive, "could not answer"},
		{"continue with no rebase", nil, []string{"--continue"}, tierDestructive, "no rebase is in progress"},
		{"abort with no rebase", nil, []string{"--abort"}, tierDestructive, "no rebase is in progress"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			repo := rebaseRemoteFixture(t)
			for _, s := range c.setup {
				gwGit(t, repo, s...)
			}
			got, why := realRebaseTier(t, repo, GitPolicy{}, c.args...)
			if got != c.want || !strings.Contains(why, c.why) {
				t.Errorf("tier %s (%q), want %s naming %q", gitTierNames[got], why, gitTierNames[c.want], c.why)
			}
		})
	}
}

// TestGitRebaseProbe_UpstreamThatIsNotTheBranchsOwn: a branch that tracks
// origin/main has the shared base as its upstream, not its own copy. Rebasing
// it onto an older base would replay origin/main's commit, so it stays
// destructive; the same rebase on a branch that tracks nothing is the control
// showing the shared commit, not the tracking, is what decides.
func TestGitRebaseProbe_UpstreamThatIsNotTheBranchsOwn(t *testing.T) {
	t.Parallel()
	for _, track := range []bool{true, false} {
		repo := rebaseRemoteFixture(t)
		args := []string{"switch", "-q", "-c", "work", "origin/main"}
		if track {
			args = append(args, "--track")
		} else {
			args = append(args, "--no-track")
		}
		gwGit(t, repo, args...)
		gwWrite(t, repo, "w.txt", "work\n")
		gwGit(t, repo, "add", "w.txt")
		gwGit(t, repo, "commit", "-q", "-m", "work")
		got, why := realRebaseTier(t, repo, GitPolicy{}, "--onto", "main~1", "main~1")
		if got != tierDestructive || !strings.Contains(why, "other than this branch's own") {
			t.Errorf("track=%v: tier %s (%q), want destructive for replaying origin/main's commit", track, gitTierNames[got], why)
		}
		if got, why := realRebaseTier(t, repo, GitPolicy{}, "origin/main"); got != tierWrite {
			t.Errorf("track=%v control: rebasing only the branch's own commit: tier %s (%q), want write", track, gitTierNames[got], why)
		}
	}
}

// TestGit_RebaseRunsAtTheWriteTier is the end-to-end form under the compiled
// default policy (writes on, destructive off): the rebase runs, its note names
// the undo and the push that publishes it, and a disqualified one is refused
// with the disqualifier named.
func TestGit_RebaseRunsAtTheWriteTier(t *testing.T) {
	t.Parallel()
	repo := rebaseRemoteFixture(t)
	before := gwGit(t, repo, "rev-parse", "HEAD")
	out, err := callGit(t, writesOnlyGit(repo), map[string]any{"subcommand": "rebase", "args": []string{"origin/main"}})
	if err != nil {
		t.Fatalf("rebase origin/main under writes-only: %v", err)
	}
	if got := gwGit(t, repo, "rev-parse", "HEAD~1"); got != gwGit(t, repo, "rev-parse", "origin/main") {
		t.Fatalf("feat was not rebased onto origin/main: HEAD~1 = %s", got)
	}
	for _, want := range []string{
		"rebased feat from " + before[:12],
		"undo: reset --hard " + before[:12],
		"push --force-with-lease origin feat",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("rebase output lacks %q:\n%s", want, out)
		}
	}

	protected := NewGit(
		WriteDeps{WorkspaceFn: func(context.Context) string { return repo }},
		func() GitPolicy { return GitPolicy{AllowWrites: true, ProtectedBranches: []string{"feat"}} },
	)
	_, err = callGit(t, protected, map[string]any{"subcommand": "rebase", "args": []string{"main"}})
	if err == nil || !strings.Contains(err.Error(), "destructive operations are disabled") ||
		!strings.Contains(err.Error(), `branch "feat" is protected`) {
		t.Errorf("rebase of a protected branch: want the destructive refusal naming the protection, got %v", err)
	}
}

// TestGit_RebaseConflictStopRecordsTheMover: a rebase that stops on a conflict
// has moved HEAD (it is detached partway), so a peer's next write must be told
// who moved it, as after any successful move. Before the fix only a successful
// child was recorded, and the peer wrote on with no warning.
func TestGit_RebaseConflictStopRecordsTheMover(t *testing.T) {
	t.Parallel()
	repo, base, _ := conflictRepo(t)
	gwGit(t, repo, "config", "--unset", "core.editor")
	gwGit(t, repo, "switch", "-q", "topic")
	sessA := sessionGitTool(repo, "sess-a", "amber-fox")
	sessB := sessionGitTool(repo, "sess-b", "blue-heron")
	for _, s := range []*Git{sessA, sessB} {
		if _, err := callGit(t, s, map[string]any{"subcommand": "status"}); err != nil {
			t.Fatalf("baseline status: %v", err)
		}
	}
	_, err := callGit(t, sessA, map[string]any{"subcommand": "rebase", "args": []string{base}, "confirm": true})
	if err == nil {
		t.Fatal("the rebase was expected to stop on a conflict")
	}
	for _, want := range []string{"git rebase: stopped with conflicts in 1 file", "\n  c.txt: 1 hunk, lines 1-5", "upstream you are rebasing onto", `args ["--continue"]`, `args ["--abort"]`} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("conflict report lacks %q:\n%v", want, err)
		}
	}
	gwWrite(t, repo, "b.txt", "peer\n")
	_, err = callGit(t, sessB, map[string]any{"subcommand": "add", "files": []string{"b.txt"}})
	te, ok := toolerror.Classify(err)
	if !ok || te.Kind != toolerror.KindConcurrentRefMove || !strings.Contains(err.Error(), "amber-fox") {
		t.Errorf("peer write after a conflict-stopped rebase: want the ref-move refusal naming amber-fox, got %v", err)
	}
}

// TestGit_RebaseContinueAndAbortAtTheWriteTier: once a rebase is under way,
// resolving and continuing, or abandoning it, needs only allow_writes.
func TestGit_RebaseContinueAndAbortAtTheWriteTier(t *testing.T) {
	t.Parallel()
	for _, finish := range []string{"--continue", "--abort"} {
		repo, base, topic := conflictRepo(t)
		gwGit(t, repo, "config", "--unset", "core.editor")
		gwGit(t, repo, "switch", "-q", "topic")
		tool := writesOnlyGit(repo)
		if _, err := callGit(t, tool, map[string]any{"subcommand": "rebase", "args": []string{base}}); err == nil {
			t.Fatalf("%s: the rebase was expected to stop on a conflict", finish)
		}
		if _, err := callGit(t, tool, map[string]any{"subcommand": "rebase", "args": []string{"--continue"}}); err == nil ||
			!strings.Contains(err.Error(), "unmerged paths") {
			t.Errorf("%s: --continue with the conflict unresolved: want the destructive refusal naming unmerged paths, got %v", finish, err)
		}
		if finish == "--continue" {
			resolveConflict(t, repo)
		}
		out, err := callGit(t, tool, map[string]any{"subcommand": "rebase", "args": []string{finish}})
		if err != nil {
			t.Fatalf("rebase %s under writes-only: %v", finish, err)
		}
		branch := gwGit(t, repo, "branch", "--show-current")
		head := gwGit(t, repo, "rev-parse", "HEAD")
		switch finish {
		case "--continue":
			if branch != "topic" || head == topic || !strings.Contains(out, "rebased topic from "+topic[:12]) {
				t.Errorf("--continue: on %q at %s, output:\n%s", branch, head, out)
			}
		case "--abort":
			if branch != "topic" || head != topic {
				t.Errorf("--abort left %q at %s, want topic at %s", branch, head, topic)
			}
		}
	}
}
