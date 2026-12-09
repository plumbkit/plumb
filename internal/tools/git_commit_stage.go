package tools

import (
	"bytes"
	"context"
	"fmt"
	"path/filepath"
	"strings"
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
		if named[filepath.Join(root, string(rel))] {
			toStage = append(toStage, string(rel))
		}
	}
	if len(toStage) == 0 {
		return nil, nil
	}
	// --literal-pathspecs: a file named with glob characters is that file, not a pattern.
	addArgv := append([]string{"--literal-pathspecs", "add", "--"}, toStage...)
	if _, err := runGit(ctx, a.Repo, "add", addArgv, tierWrite, nil, nil, child, t.deps.writes(ctx), t.sessionKey(), gitWindow{}); err != nil {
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

// stagedNewFailure appends to a failed commit's error what the commit had
// already staged. The files stay staged on purpose — the retry then needs no
// second add, and unstaging would be one more write to undo — but a caller must
// not have to discover that from `git status`. The classification survives:
// toolerror.Classify finds the original error beneath this wrapper.
func stagedNewFailure(err error, staged []string) error {
	if err == nil || len(staged) == 0 {
		return err
	}
	return fmt.Errorf("%w\n  The commit did not complete, but the new file(s) %s staged for it are still staged; "+
		"retry the commit once the cause above is fixed, or unstage them with `git restore --staged`",
		err, strings.Join(staged, ", "))
}
