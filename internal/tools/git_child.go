package tools

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"sort"
	"strings"
	"time"
)

// git_child.go holds how plumb RUNS the git child, as opposed to git_exec.go's
// what it runs: the environment the child is given, and the bound on waiting
// for it. Both were previously left at Go's defaults, and both defaults are
// wrong for a long-lived daemon that runs a repository's own hooks.

// gitChildSpec bundles the two settings that decide how the git child runs.
// They travel together, as one value threaded through runGit, so a call site
// cannot pick up the environment and silently miss the bound; both come from
// the same trust-gated [git] block, and neither has a meaningful default a
// caller should be inventing locally.
//
// Concurrency: immutable once built; safe to share.
type gitChildSpec struct {
	// Env is the child's environment as gitChildEnv built it. nil (a spec built
	// by hand) is treated by startGitCmd as gitChildEnv(nil), never as a bare
	// inherited environment: that would drop the non-interactive defaults, and
	// a child that can open an editor holds the per-repository lock for as long
	// as the editor waits.
	Env []string
	// WriteTimeout is [git] write_timeout. ZERO means the compiled default, not
	// "no bound": GitPolicy is constructed by hand in tests and by any consumer
	// that does not care about this knob, and an unset field resolving to an
	// unbounded child is the one outcome that must be unreachable — such a child
	// holds the per-repository lock and a drain token for as long as it lives.
	WriteTimeout time.Duration
	// DetachAfter is [git] detach_after: how long the CALL waits for an
	// index/ref-mutating child before returning a "still running in the
	// background" result and leaving the child to finish (git_background.go).
	// ZERO means the compiled default, for the same reason as WriteTimeout. It
	// bounds the caller's wait, never the child: the child stays bounded only
	// by WriteTimeout.
	DetachAfter time.Duration
	// JoinBackground is how long a READ waits for a write that an earlier call left
	// running in the background before it answers (git_wait.go). ZERO is no wait: a
	// read always answers at once, noting the write. It is set by waiting().
	JoinBackground time.Duration
	// Owner is the calling session's name, recorded on a child that outlives its call
	// so a peer that finds it running can tell whose it is. "" for a caller with no name.
	Owner string
	// prepare, when set, runs under the per-repository lock just before the child starts
	// (git_own_index.go). Its error refuses the call.
	prepare func(ctx context.Context, repoRoot string) (*preparedChild, error)
}

// gitChildSpecFor adapts a resolved GitPolicy into the spec runGit needs.
func gitChildSpecFor(p GitPolicy) gitChildSpec {
	return gitChildSpec{Env: gitChildEnv(p.Env), WriteTimeout: p.WriteTimeout, DetachAfter: p.DetachAfter}
}

// waiting is the spec for a call that asked to wait (`wait: true`): a mutating child
// is waited out, bounded by the write bound, not detached at the foreground deadline,
// and a read waits up to that foreground deadline for a write left running in the
// background, so it can be repeated until the outcome is known.
func (s gitChildSpec) waiting() gitChildSpec {
	s.JoinBackground, _ = s.detachAfter()
	s.DetachAfter = s.writeTimeout()
	return s
}

// detachAfter resolves the foreground deadline actually applied, and reports
// whether it applies at all: a deadline at or beyond the write bound can never
// fire before the bound kills the child, so the call simply waits the child
// out, as it did before detaching existed.
func (s gitChildSpec) detachAfter() (time.Duration, bool) {
	d := s.DetachAfter
	if d <= 0 {
		d = defaultGitDetachAfter
	}
	return d, d < s.writeTimeout()
}

// writeTimeout resolves the bound actually applied, substituting the compiled
// default for an unset (or nonsensical) value. See the field comment.
func (s gitChildSpec) writeTimeout() time.Duration {
	if s.WriteTimeout <= 0 {
		return defaultGitWriteTimeout
	}
	return s.WriteTimeout
}

// defaultGitWriteTimeout is the compiled default for [git] write_timeout: the
// bound on an index/ref-mutating git child once it is decoupled from request
// and daemon cancellation, so a shutdown mid-commit lets git finish and release
// .git/index.lock rather than being SIGKILLed holding it.
//
// It was 2 minutes, under a comment calling that "generous enough for a slow
// pre-commit hook (go build + golangci-lint)". That claim does not survive a
// machine running several agents: such a hook queues behind a peer's run on the
// shared golangci-lint cache, and those waits have been measured well past two
// minutes on plumb's own repository. Ten minutes covers the observed contention
// with room to spare while still bounding a genuinely wedged child — and, since
// the number is now a knob, a repository whose hooks need longer has an answer
// that is not "plumb kills my commits".
const defaultGitWriteTimeout = 10 * time.Minute

// gitChildEnv builds the environment for the git child process: the daemon's
// inherited environment, then plumb's non-interactive defaults
// (gitNonInteractiveEnv), then the resolved [git] env overrides.
//
// It EXTENDS the daemon's inherited environment rather than replacing it, and
// that direction is not a convenience — it is the only one that works. git
// needs PATH to find itself and its subcommands, HOME to read the user's
// ~/.gitconfig and known_hosts, and SSH_AUTH_SOCK to authenticate a fetch or
// push; a hook needs whatever toolchain the user's shell would have given it.
// A replacing knob would make every entry a complete environment the user has
// to reconstruct by hand, and getting it subtly wrong fails at the worst
// moment — mid-push, against a remote.
//
// It is never nil, even with nothing configured: the non-interactive defaults
// have to reach every child, and an inherited environment cannot carry them.
// (That is this builder's contract, not the child's final environment:
// startGitCmd may add GOWORK=off — never over a GOWORK set here or inherited —
// and PWD naming the repository; see git_gowork.go.)
//
// An override REPLACES any inherited value of the same name, and any default of
// the same name; that is the point (GOWORK=off has to beat an inherited GOWORK,
// and a GIT_EDITOR set under [git] env is the one plumb runs). Setting a name to
// the empty string sets the variable to empty. There is deliberately no way to
// UNSET an inherited variable: any sentinel meaning "unset" would collide with a
// legitimate value, and no need for one has been demonstrated.
//
// Concurrency: pure apart from reading os.Environ(); safe for concurrent use.
func gitChildEnv(overrides map[string]string) []string {
	env := os.Environ()
	for _, kv := range gitNonInteractiveEnv() {
		env = withEnvVar(env, kv[0], kv[1])
	}
	// Deterministic order. withEnvVar matches names case-SENSITIVELY, which is
	// right on Linux and Darwin (both have case-sensitive environments) but not
	// on Windows, where os/exec folds case when it deduplicates cmd.Env and keeps
	// the LAST of the matching entries. Sorting the names is what makes that last
	// one a defined choice rather than map-iteration luck.
	names := make([]string, 0, len(overrides))
	for k := range overrides {
		names = append(names, k)
	}
	sort.Strings(names)
	for _, k := range names {
		env = withEnvVar(env, k, overrides[k])
	}
	// Last, so an override of GIT_CONFIG_COUNT is extended rather than lost, and
	// so no override can drop it (git_safe_bare.go).
	return withSafeBareRepository(env)
}

// gitNonInteractiveEnv is what every git child plumb runs is given so that it
// cannot wait on a human, in the order it is applied (#544).
//
// plumb runs git with no terminal and nobody to type into one, so a subcommand
// that opens core.editor — `rebase --continue`, `rebase -i`, `cherry-pick -e`,
// `revert --edit` — either failed outright ("cannot exec
// '/usr/local/bin/nvim'") or parked until the write timeout, holding the
// per-repository lock. (git's own cherry-pick and revert --continue skip the
// editor when stdin is not a terminal; rebase --continue does not.)
// GIT_EDITOR=true accepts the message git prepared (the picked commit's,
// "Revert …"), which is exactly what --no-edit would do; a verb with no prepared message (`tag -a` without -m)
// gets an empty one and git refuses it, loudly. GIT_SEQUENCE_EDITOR=true runs a
// `rebase -i` todo list as git wrote it. GIT_TERMINAL_PROMPT=0 makes an HTTPS
// credential prompt fail instead of waiting on a /dev/tty a hand-started daemon
// may still have.
//
// These beat an INHERITED value, unlike GOWORK. The daemon's environment is
// whatever shell or launcher started it, and a GIT_EDITOR exported there is the
// user's interactive editor — precisely the thing that cannot run here — not a
// choice about plumb. A value set under [git] env is such a choice, and wins.
func gitNonInteractiveEnv() [][2]string {
	return [][2]string{
		{"GIT_EDITOR", "true"},
		{"GIT_SEQUENCE_EDITOR", "true"},
		{"GIT_TERMINAL_PROMPT", "0"},
	}
}

// gitDirCommand is gitCommand for a read that must see the repository found from
// the directory it is run in (-C dir), whatever environment plumb itself was
// started in. A process launched from a git hook, or by a tool that exports
// GIT_DIR, hands every child that variable, and git then reads the named
// repository instead of the one at -C: the report would describe the wrong
// repository without a sign of it. gitRepoSelection lists what is dropped.
func gitDirCommand(ctx context.Context, args ...string) *exec.Cmd {
	cmd := gitCommand(ctx, args...)
	cmd.Env = withoutGitRepoSelection(cmd.Env)
	return cmd
}

// withoutGitRepoSelection returns env without the variables that name a
// repository, a work tree, an index or an object store (gitRepoSelection).
// Configuration (GIT_CONFIG_*), identity and GIT_EXEC_PATH are kept, so the
// user's settings still apply and git still finds its helpers.
//
// GIT_CEILING_DIRECTORIES is kept too, on purpose: it only stops git looking
// higher, so honouring it can turn a read into "not a repository" (undetermined,
// a safe failure) but never into another repository's history, which dropping it
// could.
func withoutGitRepoSelection(env []string) []string {
	out := make([]string, 0, len(env))
	for _, kv := range env {
		if name, _, ok := strings.Cut(kv, "="); ok && gitRepoSelection(name) {
			continue
		}
		out = append(out, kv)
	}
	return out
}

// gitRepoSelection reports whether name is an environment variable that points
// git at a particular repository, work tree, index or object store, or changes
// which objects a read sees (replace refs, grafts, a shallow file), or is set by
// git for a hook (GIT_PREFIX, GIT_QUARANTINE_PATH).
func gitRepoSelection(name string) bool {
	switch name {
	case "GIT_DIR", "GIT_WORK_TREE", "GIT_COMMON_DIR", "GIT_INDEX_FILE", "GIT_INDEX_VERSION",
		"GIT_OBJECT_DIRECTORY", "GIT_ALTERNATE_OBJECT_DIRECTORIES", "GIT_NAMESPACE", "GIT_PREFIX",
		"GIT_QUARANTINE_PATH", "GIT_NO_REPLACE_OBJECTS", "GIT_REPLACE_REF_BASE", "GIT_GRAFT_FILE",
		"GIT_SHALLOW_FILE", "GIT_INTERNAL_SUPER_PREFIX":
		return true
	}
	return false
}

// gitChildWaitDelay bounds how long cmd.Wait may keep waiting on the output
// pipes once the git child itself is gone. Matches RunArgv's (cmdexec.go).
const gitChildWaitDelay = 5 * time.Second

// boundGitChildWait applies the exec hygiene a git child needs, exactly as
// RunArgv does for task commands (cmdexec.go): its own process group, a
// group-kill on cancellation, and a WaitDelay. startGitCmd is the caller, so
// every git child routed through that chokepoint gets it — which is the one
// that runs the repository's hooks and can open an editor, i.e. the only one
// with a realistic way to trigger the hazard below. The auxiliary read queries
// spawned around it (git_ref_guard.go, git_exec.go's helpers, git.go,
// git_init.go) run neither, and are left unbounded rather than plumbed for a
// case that cannot arise.
//
// Without the WaitDelay, cmd.Wait() on a command whose Stdout/Stderr are
// bytes.Buffers can block FOREVER — long past the context deadline, and past
// the death of git itself. os/exec gives such a command an os.Pipe and copies
// from it in a goroutine, and Wait waits for that copy to reach EOF; EOF comes
// only when every holder of the write end closes it. Any descendant that
// inherited it therefore pins Wait for its own lifetime. Cancelling the
// context does not help: it SIGKILLs the direct child, which is not the
// process holding the pipe.
//
// For plumb that is worse than a hung call. runGit's mutating tiers hold the
// per-repo lock and a gitWriteInflight token, both released by
// beginSerialisedGit's deferred cleanup — which never runs while Wait is
// parked. One such call wedges EVERY later non-read git op on that repository,
// from every session, and leaves the shutdown drain unable to complete. It is
// reachable today: a pre-commit hook that backgrounds a process without
// redirecting its output does it accidentally, and so does an editor someone
// sets under [git] env in place of plumb's GIT_EDITOR=true
// (gitNonInteractiveEnv).
//
// The residual cost is small and preferable: when the delay does expire on a
// child that exited SUCCESSFULLY, Wait returns exec.ErrWaitDelay and plumb
// reports the op as failed even though git did the work (gitExitDescription
// explains that case). The alternative is the unbounded park above.
func boundGitChildWait(cmd *exec.Cmd) {
	setProcessGroup(cmd)
	cmd.Cancel = func() error { return killProcessGroup(cmd) }
	cmd.WaitDelay = gitChildWaitDelay
}

// gitWaitDelayNote explains an exec.ErrWaitDelay to the caller, which otherwise
// surfaces as the bare, unactionable "exec: WaitDelay expired before I/O
// complete". git ran; something it started outlived it while still holding the
// output pipes, so plumb stopped waiting rather than park forever.
func gitWaitDelayNote() string {
	return fmt.Sprintf(
		"a process started by this command outlived git while still holding its output pipes, so plumb stopped waiting after %s "+
			"rather than block indefinitely. The git operation itself may well have completed — check the repository state before retrying. "+
			"The usual cause is a hook that backgrounds a process without redirecting its output, or an editor the command opened",
		gitChildWaitDelay)
}
