package tools

import (
	"fmt"
	"strings"
)

// normaliseGitCall puts a call in canonical shape before any check reads it:
// the subcommand split, then validate (whose amend and clean_clone rules
// name the verb), then `switch -c/-C` rewritten to --create/--force-create
// ahead of the global-flag denylist, which otherwise refuses the colliding
// -c/-C. The notes of both rewrites are returned together for the output.
func normaliseGitCall(a gitToolArgs) (gitToolArgs, string, error) {
	a, splitNote, err := splitGitSubcommand(a)
	if err != nil {
		return a, "", err
	}
	if err := a.validate(); err != nil {
		return a, "", err
	}
	newArgs, switchNote := normaliseSwitchCreate(a.Subcommand, a.Args)
	a.Args = newArgs
	return a, splitNote + switchNote, nil
}

// splitRecordedGitCall is a recorded call as Execute would classify it, for the
// readers of call history (the peer write feed): a recorded `worktree add`
// is a write, not a refused verb. ok is false when Execute would refuse it.
func splitRecordedGitCall(sub string, args []string) (gitToolArgs, bool) {
	a, _, err := splitGitSubcommand(gitToolArgs{Subcommand: sub, Args: args})
	return a, err == nil
}

// splitGitSubcommand reads a subcommand that carries more than the verb —
// `worktree add`, `status -s`, `log -n 5 --oneline`, `git diff --stat` — as
// the verb plus leading args, the way the agent meant it. Agents send that
// shape often enough to matter: the live call log held 15 refused
// `worktree list` / `worktree add` calls and about ten more whole command
// lines (PLAN-600), each a failed call and, as often as not, a switch to the
// shell.
//
// It changes nothing about what is allowed: the words land in args exactly
// as if the agent had put them there, and classification, the global-flag
// denylist and every read-arg check run afterwards on the result. A leading
// "git" word is dropped. Text with quotes, backslashes, backticks or "$" is
// refused instead of split, because splitting it on spaces would not be what
// a shell does with it — `commit -m "two words"` would become three args.
//
// The note it returns is prepended to the output, so the agent learns the
// canonical form from the call that worked.
func splitGitSubcommand(a gitToolArgs) (gitToolArgs, string, error) {
	sub := strings.TrimSpace(a.Subcommand)
	if !strings.ContainsAny(sub, " \t\r\n") {
		a.Subcommand = sub
		return a, "", nil
	}
	if strings.ContainsAny(sub, "\"'`\\$") {
		return a, "", badArgument(fmt.Errorf("git: subcommand %q carries quoted or shell text; pass the verb alone "+
			"in subcommand and each argument as its own element of args (a message goes in message)", sub))
	}
	// Trimmed text with inner whitespace has at least two words, so dropping
	// a leading "git" still leaves a verb.
	words := strings.Fields(sub)
	if words[0] == "git" {
		words = words[1:]
	}
	// add and commit build their argv from files and message alone, never from
	// args, so a split `commit --amend` would silently become a plain commit
	// (found in review). Refuse it rather than drop the words.
	if (words[0] == "add" || words[0] == "commit") && len(words) > 1 {
		return a, "", badArgument(fmt.Errorf("git: subcommand %q carries arguments, and %s takes none in args: "+
			"pass subcommand %q with files (and message, amend) instead", sub, words[0], words[0]))
	}
	a.Subcommand = words[0]
	a.Args = append(words[1:len(words):len(words)], a.Args...)
	note := fmt.Sprintf("# plumb-note: read subcommand %q as subcommand %q with args %q — "+
		"pass the verb alone in subcommand next time.\n", sub, a.Subcommand, words[1:])
	return a, note, nil
}
