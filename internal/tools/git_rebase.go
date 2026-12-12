package tools

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// git_rebase.go keeps the everyday rebase at the write tier.
//
// classifyGit rates every rebase destructive, because a rebase rewrites the
// commits it replays. Rebasing your own branch onto a fresh base is routine
// agent work, though, and what makes it risky is narrow: commits someone else
// already has, a branch the policy protects, and an old tip nobody can find
// again. So once the repository is known, refineRebase lowers two families of
// call to the write tier, each only on evidence:
//
//   - starting a rebase, `rebase <upstream>` or `rebase --onto <newbase>
//     <upstream>` and nothing else, when HEAD is on a branch, the branch is not
//     protected (names compare without case where core.ignoreCase is on, since
//     there refs/heads/Main is refs/heads/main), core.logAllRefUpdates keeps
//     the old tip in the reflog, and no commit the rebase would replay
//     (`<upstream>..HEAD`) is on a remote branch other than this branch's own
//     published copy. Rebasing a branch you have
//     pushed for review is a write; the force-push that publishes it stays at
//     the network tier, with its own protected-branch guard.
//   - resuming one: `--continue` when a rebase is in progress, the index has no
//     unmerged paths and the rebase was not started with --update-refs, and
//     `--abort` when a rebase is in progress, which puts the branch back where
//     it started.
//
// The repository's config can widen a plain `rebase <upstream>`: rebase.updateRefs
// moves every other branch that points into the replayed range (a protected one
// included), rebase.autoStash stashes the caller's uncommitted edits and
// reapplies them after, beyond the reach of the undo the result names, and
// rebase.rebaseMerges replays merges as merges. A lowered start therefore runs
// with all three forced off (rebaseConfigPins), so it does exactly what the
// evidence was read for. `-c` reaches every git plumb supports, and a git too
// old to know a key ignores it.
//
// The branch is read as a full ref (refs/heads/<name>), never `--short`: a tag
// named like the branch makes `symbolic-ref --short` print heads/<name>, which
// would slip past the protected list.
//
// Everything else stays destructive: `--skip` drops a commit, `--quit` leaves
// HEAD mid-rebase, and every other option (`-i`, `--exec`, `--root`,
// `--autosquash`, a strategy, `--update-refs`, `--rebase-merges`,
// `--autostash`, `--no-verify`, …) or a second positional is a form this file
// does not vouch for. The start form is an allowlist on purpose: an option it
// did not foresee is a way to do more than replay commits, so it is not lowered.
//
// Accepted window, as for the ref resets (git_ref_reset.go): the evidence is
// read before the per-repository lock, so a peer that publishes the branch's
// commits in that instant would see them rebased at the write tier.

// rebaseState names a resuming form: continue or abort.
type rebaseState string

const (
	rebaseContinue rebaseState = "continue"
	rebaseAbort    rebaseState = "abort"
)

// rebaseStateForm recognises a call that is exactly one --continue or --abort
// (or an abbreviation git expands to one of them).
func rebaseStateForm(args []string) (rebaseState, bool) {
	if len(args) != 1 {
		return "", false
	}
	name, ok := strings.CutPrefix(args[0], "--")
	if !ok || strings.Contains(name, "=") {
		return "", false
	}
	switch {
	case isLongPrefix(name, "continue", len("cont")):
		return rebaseContinue, true
	case isLongPrefix(name, "abort", len("ab")):
		return rebaseAbort, true
	}
	return "", false
}

// rebaseStartForm recognises `rebase <upstream>` and `rebase --onto <newbase>
// <upstream>`: at most one --onto (however git may spell it), no other option,
// no end-of-options marker, and exactly one positional. Neither revision may
// start with "-" or "^" or name a range, so each reaches the probe as the one
// commit git would read it as.
func rebaseStartForm(args []string) (upstream string, ok bool) {
	if slices.ContainsFunc(args, isEndOfOptions) {
		return "", false
	}
	onto, other := 0, false
	rebaseGrammar.scan(args, false, func(o gitOption) bool {
		if o.is("", "onto") {
			onto++
			return true
		}
		other = true
		return false
	})
	if other || onto > 1 {
		return "", false
	}
	if onto == 1 && !plainRevision(ontoValue(args)) {
		return "", false
	}
	pos := rebaseGrammar.positionals(args)
	if len(pos) != 1 || !plainRevision(pos[0]) {
		return "", false
	}
	return pos[0], true
}

// ontoValue returns the value given to --onto: joined, or the next argument.
func ontoValue(args []string) string {
	for i, a := range args {
		name, ok := strings.CutPrefix(a, "--")
		if !ok {
			continue
		}
		key, v, joined := strings.Cut(name, "=")
		if !isLongPrefix(key, "onto", 1) {
			continue
		}
		if joined {
			return v
		}
		if i+1 < len(args) {
			return args[i+1]
		}
	}
	return ""
}

// plainRevision reports whether rev can be handed to the probe as a single
// commit: not empty, not option-like, not a negation and not a range.
func plainRevision(rev string) bool {
	return rev != "" && rev[0] != '-' && rev[0] != '^' && !strings.Contains(rev, "..")
}

// rebaseStartFacts is what lowering a rebase start needs to know about the
// repository.
type rebaseStartFacts struct {
	branch     string // the checked-out branch; "" when HEAD is detached
	reflog     bool   // core.logAllRefUpdates keeps the old tip in the reflog
	shared     bool   // a commit to be replayed is on another remote branch
	ignoreCase bool   // core.ignoreCase: refs/heads/Main is refs/heads/main, so branch names compare without case
}

// rebaseProbe asks git about the repository a rebase targets. Its funcs close
// over the call's context and repository, so a probe is never reused across
// calls.
type rebaseProbe struct {
	// state reports what a rebase in progress would do on --continue/--abort.
	state func() (rebaseStateFacts, error)
	// start gathers the facts for rebasing HEAD onto upstream.
	start func(upstream string) (rebaseStartFacts, error)
}

// refineRebase lowers a destructive rebase to the write tier when the call is
// one of the forms above and the evidence holds. A nil probe, an error from
// git, and every other case keep the call destructive; the string then says
// why, for the refusal to name.
func refineRebase(args []string, tier gitTier, probe *rebaseProbe, policy GitPolicy) (gitTier, string) {
	if tier != tierDestructive {
		return tier, ""
	}
	state, isState := rebaseStateForm(args)
	upstream, isStart := rebaseStartForm(args)
	switch {
	case !isState && !isStart:
		return tier, "only `rebase <upstream>`, `rebase --onto <newbase> <upstream>`, `--continue` and `--abort` can run at the write tier; " +
			"every other option or form (-i, --exec, --root, a strategy, --skip, --quit, a second positional, …) is destructive"
	case probe == nil:
		return tier, "the repository could not be inspected"
	case isState:
		return refineRebaseState(state, tier, probe)
	}
	f, err := probe.start(upstream)
	switch {
	case err != nil:
		return tier, fmt.Sprintf("git could not answer what the rebase would replay (%v)", err)
	case f.branch == "":
		return tier, "HEAD is detached, so no branch reflog would keep the old tip"
	case isProtectedBranch(f.branch, policy.ProtectedBranches, f.ignoreCase):
		return tier, fmt.Sprintf("branch %q is protected", f.branch)
	case !f.reflog:
		return tier, "core.logAllRefUpdates is false, so the reflog would not keep the old tip"
	case f.shared:
		return tier, fmt.Sprintf("a commit in %s..HEAD is already on a remote branch other than this branch's own, so rewriting it would fork shared history", upstream)
	}
	return tierWrite, ""
}

// rebaseStateFacts is what lowering --continue or --abort needs to know.
type rebaseStateFacts struct {
	inProgress  bool // git's rebase-merge or rebase-apply state directory exists
	unmerged    bool // the index has unmerged paths
	updatesRefs bool // the rebase was started with --update-refs and has refs to move
}

// refineRebaseState decides --continue and --abort.
func refineRebaseState(state rebaseState, tier gitTier, probe *rebaseProbe) (gitTier, string) {
	f, err := probe.state()
	switch {
	case err != nil:
		return tier, fmt.Sprintf("git could not report the rebase state (%v)", err)
	case !f.inProgress:
		return tier, "no rebase is in progress"
	case state == rebaseContinue && f.unmerged:
		return tier, "the index still has unmerged paths: resolve them and stage them with subcommand \"add\" first"
	case state == rebaseContinue && f.updatesRefs:
		return tier, "the rebase in progress was started with --update-refs, so finishing it would move other branches"
	}
	return tierWrite, ""
}

// rebaseProbeIn returns the rebase probe for the repository a call targets, or
// nil when that repository cannot be resolved inside the workspace boundary.
func (t *Git) rebaseProbeIn(ctx context.Context, a gitToolArgs) *rebaseProbe {
	run, root := t.probeRunnerIn(ctx, a)
	if run == nil {
		return nil
	}
	return &rebaseProbe{
		state: func() (rebaseStateFacts, error) { return gitRebaseState(run, root) },
		start: func(upstream string) (rebaseStartFacts, error) { return gitRebaseStart(run, upstream) },
	}
}

// gitRebaseState reads rebaseStateFacts from the repository.
func gitRebaseState(run gitProbeRun, root string) (rebaseStateFacts, error) {
	var f rebaseStateFacts
	for _, dir := range []string{"rebase-merge", "rebase-apply"} {
		info, err := gitStatePath(run, root, dir)
		if err != nil {
			return f, err
		}
		f.inProgress = f.inProgress || info != nil
	}
	// The merge backend lists the refs --update-refs will move here.
	info, err := gitStatePath(run, root, "rebase-merge/update-refs")
	if err != nil {
		return f, err
	}
	f.updatesRefs = info != nil && info.Size() > 0
	out, err := run("ls-files", "--unmerged")
	if err != nil {
		return f, err
	}
	f.unmerged = strings.TrimSpace(string(out)) != ""
	return f, nil
}

// gitStatePath stats name in the git directory, or returns nil when it does not
// exist. `rev-parse --git-path` resolves it for a linked worktree too,
// relative to root.
func gitStatePath(run gitProbeRun, root, name string) (fs.FileInfo, error) {
	out, err := run("rev-parse", "--git-path", name)
	if err != nil {
		return nil, err
	}
	p := strings.TrimSpace(string(out))
	if !filepath.IsAbs(p) {
		p = filepath.Join(root, p)
	}
	info, err := os.Stat(p)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	return info, err
}

// checkedOutBranch returns the branch HEAD is on, read as a full ref so a tag
// of the same name cannot change the answer. ok is false when HEAD is detached.
func checkedOutBranch(run gitProbeRun) (branch string, ok bool, err error) {
	out, err := run("symbolic-ref", "--quiet", "HEAD")
	if exitedWithOne(err) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	branch, ok = strings.CutPrefix(strings.TrimSpace(string(out)), branchRefPrefix)
	return branch, ok && branch != "", nil
}

// gitRebaseStart gathers rebaseStartFacts for rebasing HEAD onto upstream.
func gitRebaseStart(run gitProbeRun, upstream string) (rebaseStartFacts, error) {
	var f rebaseStartFacts
	branch, onBranch, err := checkedOutBranch(run)
	if err != nil || !onBranch {
		return f, err // detached: f.branch stays ""
	}
	f.branch = branch
	if f.ignoreCase, err = gitConfigBool(run, "core.ignoreCase"); err != nil {
		return f, err
	}
	if f.reflog, err = gitLogsRefUpdates(run); err != nil {
		return f, err
	}
	own, err := ownRemoteRefs(run, f.branch)
	if err != nil {
		return f, err
	}
	f.shared, err = replayedOnOtherRemote(run, upstream, own)
	return f, err
}

// gitConfigBool reads a boolean setting through git's own parsing (yes, on and 1
// are true as well), reporting false for one that is not set. A value git cannot
// read as a boolean is an error, so the caller keeps its call destructive instead
// of guessing.
func gitConfigBool(run gitProbeRun, key string) (bool, error) {
	out, err := run("config", "--bool", "--get", key)
	if exitedWithOne(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return strings.TrimSpace(string(out)) == "true", nil
}

// gitLogsRefUpdates reports whether core.logAllRefUpdates leaves branch
// updates in the reflog. Unset is git's default for a repository with a
// working tree, which is on.
func gitLogsRefUpdates(run gitProbeRun) (bool, error) {
	out, err := run("config", "--get", "core.logAllRefUpdates")
	if exitedWithOne(err) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	switch strings.ToLower(strings.TrimSpace(string(out))) {
	case "true", "yes", "on", "1", "always":
		return true, nil
	}
	return false, nil
}

// gitOwnRemoteRef is a remote-tracking ref that is the branch's own published
// copy, and the remote it belongs to.
type gitOwnRemoteRef struct {
	ref, remote string
}

// ownRemoteRefs returns the branch's own published copies: its upstream and its
// push destination, each only when it is the same-named branch on its remote
// (refs/remotes/<remote>/<branch>). A branch that tracks origin/main has main
// as its upstream, which is the shared base, not its own copy.
func ownRemoteRefs(run gitProbeRun, branch string) ([]gitOwnRemoteRef, error) {
	out, err := run("for-each-ref", "--format=%(upstream)%09%(upstream:remotename)%09%(push)%09%(push:remotename)", branchRefPrefix+branch)
	if err != nil {
		return nil, err
	}
	fields := strings.Split(strings.TrimRight(string(out), "\n"), "\t")
	if len(fields) != 4 {
		return nil, fmt.Errorf("unexpected for-each-ref output %q", out)
	}
	var own []gitOwnRemoteRef
	for _, pair := range [][2]string{{fields[0], fields[1]}, {fields[2], fields[3]}} {
		ref, remote := pair[0], pair[1]
		if remote == "" || ref != "refs/remotes/"+remote+"/"+branch {
			continue
		}
		if !slices.Contains(own, gitOwnRemoteRef{ref, remote}) {
			own = append(own, gitOwnRemoteRef{ref, remote})
		}
	}
	return own, nil
}

// replayedOnOtherRemote reports whether any commit in upstream..HEAD is
// reachable from a remote-tracking ref other than the branch's own: counting
// the range with every other remote ref excluded comes up short exactly when
// one of them holds a commit from it.
func replayedOnOtherRemote(run gitProbeRun, upstream string, own []gitOwnRemoteRef) (bool, error) {
	all, err := run("rev-list", "--count", upstream+"..HEAD")
	if err != nil {
		return false, err
	}
	args := []string{"rev-list", "--count", "HEAD", "--not", upstream}
	for _, o := range own {
		args = append(args, "--exclude="+strings.TrimPrefix(o.ref, "refs/remotes/"))
	}
	rest, err := run(append(args, "--remotes")...)
	if err != nil {
		return false, err
	}
	return strings.TrimSpace(string(all)) != strings.TrimSpace(string(rest)), nil
}

// rebaseConfigPins turn off the config that would make a plain rebase do more
// than replay the branch's commits (see the file comment).
var rebaseConfigPins = []string{
	"-c", "rebase.updateRefs=false",
	"-c", "rebase.autoStash=false",
	"-c", "rebase.rebaseMerges=false",
}

// pinRebaseConfig prefixes argv with rebaseConfigPins when the call is a
// rebase start lowered to the write tier, and returns argv unchanged otherwise.
func pinRebaseConfig(a gitToolArgs, tier gitTier, argv []string) []string {
	if a.Subcommand != "rebase" || tier != tierWrite {
		return argv
	}
	if _, ok := rebaseStartForm(a.Args); !ok {
		return argv
	}
	return append(slices.Clone(rebaseConfigPins), argv...)
}

// withTierReason adds to a tier refusal why a rebase stayed destructive, so the
// caller learns which disqualifier to fix rather than only that confirm or
// allow_destructive is missing. The classification of err is kept.
func withTierReason(err error, why string) error {
	if why == "" {
		return err
	}
	return fmt.Errorf("%w (this rebase stays destructive: %s)", err, why)
}

// rebaseNoteFor is runGitCommand's entry into rebaseOutcomeNote, with the tip
// the ref guard observed under the per-repository lock before the call.
func rebaseNoteFor(ctx context.Context, a gitToolArgs, guard *gitRefGuard) string {
	if a.Subcommand != "rebase" {
		return ""
	}
	old := ""
	if guard != nil && guard.preSet {
		old = guard.pre.head
	}
	return rebaseOutcomeNote(ctx, a.Repo, a.Args, old)
}

// rebaseOutcomeNote is appended to a rebase that finished: the branch, the tip
// it left, and the reset that undoes it; and for each of the branch's published
// copies that the new history no longer contains, the push that updates it.
// old is the tip before the call (the ref guard's pre-run observation), or ""
// to read it from ORIG_HEAD, which git sets when a rebase starts. It is "" when
// the call did not finish a rebase or moved nothing.
func rebaseOutcomeNote(ctx context.Context, repo string, args []string, old string) string {
	state, isState := rebaseStateForm(args)
	_, isStart := rebaseStartForm(args)
	if (!isState && !isStart) || state == rebaseAbort {
		return ""
	}
	run := gitRunnerIn(ctx, repo)
	if f, err := gitRebaseState(run, repo); err != nil || f.inProgress {
		return "" // stopped again, or still running in the background
	}
	if isState || old == "" {
		old = probeLine(run, "rev-parse", "--verify", "-q", "ORIG_HEAD")
	}
	branch, _, _ := checkedOutBranch(run)
	head := probeLine(run, "rev-parse", "--verify", "-q", "HEAD")
	if branch == "" || old == "" || head == "" || old == head {
		return ""
	}
	short := old[:min(len(old), 12)]
	var note strings.Builder
	fmt.Fprintf(&note, "\n# plumb-note: rebased %s from %s; undo: reset --hard %s (destructive tier).\n", branch, short, short)
	own, err := ownRemoteRefs(run, branch)
	if err != nil {
		return note.String()
	}
	for _, o := range own {
		if _, err := run("merge-base", "--is-ancestor", o.ref, "HEAD"); exitedWithOne(err) {
			fmt.Fprintf(&note, "# plumb-note: %s no longer contains %s's history; update it with push --force-with-lease %s %s (network tier).\n",
				strings.TrimPrefix(o.ref, "refs/remotes/"), branch, o.remote, branch)
		}
	}
	return note.String()
}

// probeLine runs a query and returns its trimmed output, or "" on failure.
func probeLine(run gitProbeRun, args ...string) string {
	out, err := run(args...)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}
