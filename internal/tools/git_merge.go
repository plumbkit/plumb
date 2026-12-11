package tools

import "errors"

// git_merge.go holds what is particular to the merge subcommand (#530): which
// forms are writes and which are destructive, the flags refused because they
// escape the tool's contract, and how a merge that stops on conflicts is
// reported.
//
// Merging the base branch into a work branch is the non-rewriting way to update
// it, so an ordinary merge sits in the WRITE tier beside commit: it adds a
// commit (or fast-forwards) and runs the same kind of hooks. The state flags are
// treated as cherry-pick's are: --abort resets the working tree,
// discarding any conflict resolution, and --quit strands a half-done merge, so
// both are DESTRUCTIVE. --continue is refused outright rather than tiered: it
// runs `git commit` and takes git's prepared message unseen (the git child's
// editor is the no-op GIT_EDITOR=true, git_child.go), and the tool's own commit
// concludes a merge just as well, with a message the caller chose.

// classifyMerge is the merge arm of classifyGit. Safe-biased like its
// neighbours: a state flag anywhere in args lifts the whole call to destructive,
// read as git reads it (git_options.go) — so `--ab` IS --abort.
func classifyMerge(args []string) gitTier {
	if mergeGrammar.has(args, "", "abort", "quit", "continue") {
		return tierDestructive
	}
	return tierWrite
}

// checkMergeArgs refuses the merge flags that would step outside what the tool
// promises of a commit-making operation. It reads args exactly as git's option
// parser will (mergeGrammar.scan), because a refused flag hidden where git sees
// a VALUE is harmless, and one hidden where the check sees a value but git sees
// an option is a bypass. `--` does not end the check: it may be another
// option's value, and after a genuine `--` nothing git takes can start with "-"
// (no ref name can), so checking on costs nothing.
func checkMergeArgs(args []string) error {
	var err error
	mergeGrammar.scan(args, false, func(o gitOption) bool {
		switch {
		case o.is("", "no-verify"):
			err = errors.New("git merge: --no-verify is not permitted — the tool always runs the repository's hooks, " +
				"as it does for commit (pre-merge-commit and commit-msg here)")
		case o.is("e", "edit"):
			err = errMergeEditor
		case o.is("F", "file"):
			err = errMergeFile
		case o.is("", "continue"):
			err = errMergeContinue
		}
		return err == nil
	})
	return err
}

var (
	errMergeEditor = errors.New("git merge: -e/--edit is not permitted — the tool's editor is a no-op (GIT_EDITOR=true), so it would " +
		"take git's default message without letting you change it. Pass the message with -m, or --no-edit to accept git's default")
	errMergeFile = errors.New("git merge: -F/--file is not permitted — it reads the message from a file outside the tool's " +
		"path checks. Pass the message with -m")
	errMergeContinue = errors.New("git merge: --continue is not permitted — it runs `git commit` with no message of yours, taking git's " +
		"prepared one unseen. Conclude the merge with subcommand \"commit\" and a message instead: stage the resolved files with " +
		"subcommand \"add\" first, and the commit records the two-parent merge and runs the hooks")
)

// The report of a merge that stops on conflicts is git_conflict.go's
// conflictHeadline, which it shares with rebase.
