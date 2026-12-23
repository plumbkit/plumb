package tools

import (
	"bytes"
	"context"
	"fmt"
	"os/exec"
	"strings"
	"time"

	"github.com/plumbkit/plumb/internal/callphase"
)

// git_childrun.go holds gitChildRun, one git child from start to reported
// outcome. runGitIn (git_exec.go) builds it; git_background.go hands it to a
// finisher when the child outlives the call.

// gitChildRun is one git child from start to reported outcome. It exists so a
// child that outlives the call's foreground deadline can be handed, whole, to a
// background finisher that reports it on the same terms a foreground call would.
//
// Concurrency: owned by one goroutine at a time — the calling one, then (once
// detached) the finisher alone; the caller touches nothing after detaching.
type gitChildRun struct {
	ctx, execCtx context.Context
	repoRoot     string
	sub          string
	argv         []string
	tier         gitTier
	child        gitChildSpec
	guard        *gitRefGuard
	// window is the read-tier output window this call asked for
	// (git_window.go); zero for every call that did not, and never consulted for
	// a detached op, because only reads window their output.
	window  gitWindow
	warning string
	cleanup func()
	// afterExit is the own-writes refresh (git_own_writes.go), run once the child
	// has exited and before the per-repo lock is released.
	afterExit func()
	// settle is the prepared child's (gitChildSpec.prepare), nil for every other.
	settle func(ctx context.Context, childErr error) (string, error)
	start  time.Time
	// detachAfter is the call's foreground deadline, measured from start; zero
	// means the call waits the child out.
	detachAfter    time.Duration
	stdout, stderr bytes.Buffer
	goWorkOff      string
}

func (r *gitChildRun) mutating() bool { return r.tier == tierWrite || r.tier == tierDestructive }

// exec starts the child and waits for it — or, past the foreground deadline,
// detaches it and returns the registered background op instead of a result.
// argv is passed rather than read from r so the argv reaching exec stays a
// visible parameter (it is always the tool's own classified argv), and is
// stored on r for the failure report.
func (r *gitChildRun) exec(argv []string) (string, *gitBackgroundOp, error) {
	defer callphase.Begin(r.ctx, callphase.GitChild)()
	r.argv = argv
	cmd := exec.CommandContext(r.execCtx, "git", argv...)
	cmd.Dir = r.repoRoot
	cmd.Env = r.child.Env
	cmd.Stdout = &r.stdout
	cmd.Stderr = &r.stderr
	goWorkOff, wait, err := startGitCmd(cmd, r.mutating(), r.repoRoot)
	r.goWorkOff = goWorkOff
	if err == nil {
		var op *gitBackgroundOp
		if op, err = r.awaitOrDetach(cmd, wait); op != nil {
			return "", op, nil
		}
	}
	note, serr := r.settled(err)
	if serr != nil {
		r.recordFailedRun()
		return "", nil, serr
	}
	if err != nil {
		// git check-ignore exits 1 when NONE of the listed paths are ignored —
		// a normal "no match" result, not a failure.
		if r.sub == "check-ignore" && exitedWithOne(err) && strings.TrimSpace(r.stderr.String()) == "" {
			out, perr := postProcessGit(r.ctx, r.repoRoot, r.sub, r.stdout.String(), r.window)
			return out, nil, perr
		}
		r.recordFailedRun()
		return "", nil, withGitNote(r.failure(err), note)
	}
	r.guard.postExec(r.execCtx)
	processed, err := postProcessGit(r.ctx, r.repoRoot, r.sub, r.output(), r.window)
	return r.warning + processed + note, nil, err
}

// settled runs settle once the child has exited.
func (r *gitChildRun) settled(childErr error) (note string, err error) {
	if r.settle == nil {
		return "", nil
	}
	return r.settle(r.execCtx, childErr)
}

func withGitNote(err error, note string) error {
	if note == "" {
		return err
	}
	return fmt.Errorf("%w%s", err, note)
}

// recordFailedRun records the ref state a child left behind when it failed. A
// failure can still have moved HEAD: a rebase that stops, on conflicts or on an
// untracked file the next pick would overwrite, is detached partway with some
// commits replayed. Without this record a peer's next write would run against
// the moved HEAD with no warning. postExec makes this session the mover only
// when HEAD or the branch actually changed, so a failure that moved nothing
// claims nothing.
func (r *gitChildRun) recordFailedRun() {
	r.guard.postExec(r.execCtx)
}

// output is the child's report: stdout, or stderr when stdout is empty
// (switch/push and friends report on stderr).
func (r *gitChildRun) output() string {
	if out := r.stdout.String(); strings.TrimSpace(out) != "" {
		return out
	}
	return r.stderr.String()
}
