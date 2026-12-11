package tools

import (
	"bytes"
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"time"
)

// git_commit_stage.go: a path-limited commit that names a file git has never
// seen. `git commit -- <path>` only matches paths git already knows, so a newly
// created file used to be refused with "did not match any file(s) known to git"
// and a hint to stage it first: two calls to commit one new file, on the most
// ordinary agent workflow there is. The commit now stages the named new files
// itself and says so.

// stageNewForCommit stages the files named in a commit's `files` that exist on
// disk but are untracked, and returns them relative to the repository root. It stages
// EXACTLY those paths — never `add -A`, never a directory the caller named (a
// directory is not "a file the caller named": its contents were not chosen one
// by one, so it stays refused as before), never a git-ignored file (git itself
// refuses those, and staging one past .gitignore is not a courtesy a commit
// should extend), and never anything the caller left unnamed.
//
// A call naming a path that does not exist stages nothing at all, so the commit
// that follows still refuses it as it always did: a typo must not turn into a
// half-staged index. A failed precheck is "could not tell", not "nothing
// to stage", and returns no error either — the commit then reports git's own
// verdict on the named paths.
//
// The add and the commit are two separate lock holds, so a peer's plain commit
// can in principle land between them and sweep the staged file. That is the
// same exposure a caller had doing the add and the commit as two calls by hand.
func (t *Git) stageNewForCommit(ctx context.Context, a gitToolArgs, child gitChildSpec) ([]string, error) {
	repoRoot, err := findGitRoot(a.Repo)
	if err != nil {
		return nil, nil
	}
	if _, unmatched := t.partitionAddPaths(ctx, a); len(unmatched) > 0 {
		// A named path that is neither tracked nor on disk: the commit refuses the
		// whole call, so stage nothing for it.
		return nil, nil
	}
	root, canonicalFiles, pathspecs := canonicalAddPaths(repoRoot, a.Files)
	if len(pathspecs) == 0 {
		return nil, nil
	}
	// --others --exclude-standard lists untracked, not-ignored files; -z keeps
	// unusual names unquoted. Relative to repoRoot, the cmd.Dir below.
	args := gitReadArgv(append([]string{"ls-files", "--others", "--exclude-standard", "-z", "--"}, pathspecs...))
	cmd := gitCommand(ctx, args...)
	cmd.Dir = repoRoot
	out, lsErr := cmd.Output()
	if lsErr != nil || len(out) == 0 {
		return nil, nil
	}
	named := make(map[string]bool, len(a.Files))
	for _, f := range canonicalFiles {
		named[f] = true
	}
	var toStage []string
	for rel := range bytes.SplitSeq(bytes.TrimRight(out, "\x00"), []byte{0}) {
		// A trailing slash is a directory holding its own .git: staging it would
		// commit a gitlink, and a directory is never staged.
		if bytes.HasSuffix(rel, []byte("/")) {
			continue
		}
		if named[filepath.Join(root, string(rel))] {
			toStage = append(toStage, string(rel))
		}
	}
	if len(toStage) == 0 {
		return nil, nil
	}
	// --literal-pathspecs: a file named with glob characters is that file, not a pattern.
	addArgv := append([]string{"--literal-pathspecs", "add", "--"}, toStage...)
	if _, err := runGit(ctx, a.Repo, "add", addArgv, tierWrite, nil, nil, child, t.deps.writes(ctx), t.sessionKey(ctx), gitWindow{}); err != nil {
		return nil, fmt.Errorf("git commit: staging the new file(s) %s first failed: %w", strings.Join(toStage, ", "), err)
	}
	return toStage, nil
}

// stagedNewNote is the line a commit's result carries when it staged new files
// itself: `staged 1 new file before committing: new_file.go`. "" when none.
func stagedNewNote(staged []string) string {
	switch len(staged) {
	case 0:
		return ""
	case 1:
		return "\nstaged 1 new file before committing: " + staged[0]
	default:
		return fmt.Sprintf("\nstaged %d new files before committing: %s", len(staged), strings.Join(staged, ", "))
	}
}

// stagedNewFailure undoes stageNewForCommit after the commit failed, and says
// what it did. Whatever stopped the commit (a ref-guard refusal, an
// unmatchable sibling path, a hook), the index is left as the caller had it:
// the new files were staged only to be committed, and a staged file outlives
// the call where a peer's plain commit in the same checkout would sweep it in.
// Nothing is lost by unstaging, since the retried commit stages them again.
// The classification survives: toolerror.Classify finds the original error
// beneath this wrapper. headBefore is HEAD as the commit started ("" unborn).
//
// It runs after a kill or a timeout as often as after a refusal, so it does
// not inherit the call's cancellation: two short index-only git commands,
// bounded on their own.
func (t *Git) stagedNewFailure(ctx context.Context, a gitToolArgs, child gitChildSpec, err error, staged []string, headBefore string) error {
	if err == nil || len(staged) == 0 {
		return err
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), stagedNewCleanupTimeout)
	defer cancel()
	// HEAD moved AND took the staged files: the commit landed and git failed
	// after it (a post-commit hook it was killed in), or a peer's plain commit
	// swept them in. Either way the index matches HEAD, and unstaging would
	// record the files as deleted. HEAD moving alone proves nothing (a peer's
	// unrelated commit, landed while this one waited for the lock), and nor does
	// a path HEAD already held: a file the caller had `git rm --cached` is on
	// disk, untracked, and in HEAD.
	if after := headRevision(ctx, a.Repo); after != "" && after != headBefore && stagedLandedIn(ctx, a.Repo, headBefore, after, staged) {
		return fmt.Errorf("%w\n  The commit itself landed (HEAD moved to %.12s) before git failed, so the index was left as it is; check `git log -1` before retrying",
			err, after)
	}
	// --cached: the index only; the working-tree files stay. The files were
	// untracked before stageNewForCommit, so removing them from the index is
	// the exact inverse of its add. -f: a hook that rewrote a file after it was
	// staged leaves index, file and HEAD all different, which plain rm refuses;
	// nothing is lost, since the working-tree file is kept.
	argv := append([]string{"--literal-pathspecs", "rm", "--cached", "-f", "--quiet", "--"}, staged...)
	// The child's own bound: runGit runs a write without the caller's deadline
	// (WithoutCancel), so ctx's timeout alone bounds only the lock queue.
	// DetachAfter too: a configured detach_after below the bound would hand
	// back "still running" (nil error) and this would report the files
	// unstaged while `git rm` was still at work.
	bounded := child
	bounded.WriteTimeout = stagedNewCleanupTimeout
	bounded.DetachAfter = stagedNewCleanupTimeout
	if _, uerr := runGit(ctx, a.Repo, "rm", argv, tierWrite, nil, nil, bounded, t.deps.writes(ctx), t.sessionKey(ctx), gitWindow{}); uerr != nil {
		return fmt.Errorf("%w\n  The commit did not complete, and the new file(s) %s it staged could not be unstaged (%v); "+
			"unstage them with `git restore --staged` or retry the commit once the cause above is fixed",
			err, strings.Join(staged, ", "), uerr)
	}
	return fmt.Errorf("%w\n  The commit did not complete; the new file(s) %s it staged were unstaged again, so the index is as it was",
		err, strings.Join(staged, ", "))
}

// headBeforeStaging is HEAD read BEFORE stageNewForCommit: a peer's plain
// commit landing between the two would sweep the staged files in, and with HEAD
// read after it a failed commit here would look like "never landed" and unstage
// them, recording a deletion of what the peer just committed. Read first, the
// peer's commit reads as "landed" (stagedLandedIn) and the index is left alone.
// Not on the call's context: a cancel landing here would read as "unborn".
func headBeforeStaging(ctx context.Context, repo string) string {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), stagedNewCleanupTimeout)
	defer cancel()
	return headRevision(ctx, repo)
}

// stagedLandedIn reports whether a commit between before ("" for an unborn
// branch) and after changed any of the staged paths. git failing to tell reads
// as true: leaving a staged file staged is recoverable, recording it as deleted
// is the outcome to avoid.
func stagedLandedIn(ctx context.Context, repo, before, after string, staged []string) bool {
	repoRoot, err := findGitRoot(repo)
	if err != nil {
		return true
	}
	argv := make([]string, 0, 7+len(staged))
	if before == "" {
		argv = append(argv, "--literal-pathspecs", "ls-tree", "-r", "--name-only", after, "--")
	} else {
		argv = append(argv, "--literal-pathspecs", "diff", "--name-only", "--no-renames", before, after, "--")
	}
	cmd := gitCommand(ctx, gitReadArgv(append(argv, staged...))...)
	cmd.Dir = repoRoot
	out, rerr := cmd.Output()
	if rerr != nil {
		return true
	}
	return len(bytes.TrimSpace(out)) > 0
}

// stagedNewCleanupTimeout bounds stagedNewFailure's own git commands.
const stagedNewCleanupTimeout = 15 * time.Second

// headRevision is the commit HEAD names, or "" when there is none yet (an
// unborn branch) or git cannot tell.
func headRevision(ctx context.Context, repo string) string {
	repoRoot, err := findGitRoot(repo)
	if err != nil {
		return ""
	}
	cmd := gitCommand(ctx, gitReadArgv([]string{"rev-parse", "-q", "--verify", "HEAD^{commit}"})...)
	cmd.Dir = repoRoot
	out, rerr := cmd.Output()
	if rerr != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}
