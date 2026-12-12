package tools

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/plumbkit/plumb/internal/toolerror"
)

// policyDisabled classifies a git op refused because its tier is switched off
// in configuration. Not retryable: the same call fails identically until the
// configuration changes, which is a user action rather than a caller one.
func policyDisabled(msg string) error {
	return toolerror.Wrap(errors.New(msg), toolerror.KindGitPolicy, toolerror.ClassEnablePolicy)
}

// confirmRequired classifies a git op the policy permits but which withholds
// its effect until the caller acknowledges the risk. Retryable, because the
// caller alone can satisfy it — by re-checking the state and re-issuing with
// confirm: true, never by replaying the identical call.
func confirmRequired(msg string) error {
	return toolerror.Wrap(errors.New(msg), toolerror.KindGitPolicy, toolerror.ClassPassConfirm)
}

// pushRecoverable classifies a network-tier guard the caller can satisfy by
// changing the invocation — swapping an ad-hoc URL for a named remote, or
// naming the destination branch of a force push. Both messages already say so;
// classifying them as terminal would have the side-car contradict the prose
// beside it, and a client keying on the class would abandon a push that a
// one-token change completes.
func pushRecoverable(err error) error {
	return toolerror.Wrap(err, toolerror.KindGitPolicy, toolerror.ClassFixArguments)
}

// pushRefusedOutright classifies the one network-tier guard no argument can
// satisfy: force-pushing a branch the policy names as protected. Unlike the
// two above, there is no corrected invocation — the branch itself is the
// objection — so the remediation class is none.
func pushRefusedOutright(err error) error {
	return toolerror.Wrap(err, toolerror.KindGitPolicy, toolerror.ClassNone)
}

// GitPolicy is the resolved per-connection gating policy for the git tool.
// It mirrors the [git] config section but lives in the tools package so the
// package keeps its no-import-config boundary (the daemon adapts config →
// policy via GitPolicyFn).
type GitPolicy struct {
	AllowWrites       bool
	AllowDestructive  bool
	AllowPush         bool
	ProtectedBranches []string
	// CommitTrailer stamps each plumb-mediated commit with a
	// `Plumb-Session: <session-name>` trailer ([git] commit_trailer, default
	// off). Not a gate — an attribution opt-in.
	CommitTrailer bool
	// Env holds [git] env: variables set on the git child ON TOP of the
	// daemon's inherited environment (gitChildEnv). Empty leaves the child
	// inheriting verbatim. It rides in GitPolicy rather than beside it because
	// a git child's environment IS a capability — GIT_SSH_COMMAND,
	// GIT_EXTERNAL_DIFF, GIT_PROXY_COMMAND and GIT_PAGER each name a command
	// git runs — so it must reach the tool through the same trust-gated [git]
	// block as the tier switches, never through a second, ungated channel.
	Env map[string]string
	// WriteTimeout is [git] write_timeout: how long plumb waits for an
	// index/ref-mutating git child (hooks included) before killing its process
	// group and reporting the operation as plumb's own timeout. Zero means the
	// compiled default — see gitChildSpec, which is where that is resolved.
	WriteTimeout time.Duration
	// DetachAfter is [git] detach_after: how long a call waits for an
	// index/ref-mutating git child before returning "still running in the
	// background" and letting the child finish (git_background.go). Zero means
	// the compiled default; a value at or above WriteTimeout never detaches.
	DetachAfter time.Duration
}

// GitPolicyFn resolves the current GitPolicy at call time. nil falls back to a
// safe default (writes on, destructive and network off).
type GitPolicyFn = func() GitPolicy

func gateGit(tier gitTier, p GitPolicy, confirm bool) error {
	switch tier {
	case tierRead:
		return nil
	case tierWrite:
		if !p.AllowWrites {
			return policyDisabled("git: write operations are disabled; set [git] allow_writes = true to enable")
		}
		return nil
	case tierDestructive:
		if !p.AllowDestructive {
			return policyDisabled("git: destructive operations are disabled; set [git] allow_destructive = true to enable")
		}
		if !confirm {
			return confirmRequired("git: this destructive operation requires confirm: true")
		}
		return nil
	case tierNetwork:
		if !p.AllowPush {
			return policyDisabled("git: network operations (push/fetch/pull) are disabled; set [git] allow_push = true to enable")
		}
		if !confirm {
			return confirmRequired("git: this network operation requires confirm: true")
		}
		return nil
	default:
		// An unknown tier is not a disabled one — nothing the caller enables will
		// make it run — so it takes the same "no remedy" shape as pushRefused.
		return toolerror.Wrap(errors.New("git: subcommand is not permitted"),
			toolerror.KindGitPolicy, toolerror.ClassNone)
	}
}

// checkPushProtection guards the network tier (push/fetch/pull): it refuses an
// ad-hoc URL/remote on ANY of them (an ext::/scp-like/:// positional remote, or
// any <transport>:: remote-helper form, is a git remote-helper RCE vector —
// `git fetch ext::sh -c <cmd>` runs the command). For `push` it also enforces
// protected branches against a force push (a -f/--force flag OR a +-prefixed
// refspec): a refspec that NAMES a protected branch is refused, and — because
// this guard matches lexically and does not resolve git's symbolic HEAD — a
// force push that relies on the current branch for its destination (`+HEAD`, or
// no refspec so push.default chooses it) is also refused when any branch is
// protected, since it could land on one. The cost of that safe bias is that a
// force push must name its destination branch explicitly. A refspec is compared
// without regard to case, since the remote may not tell Main from main. Enforced
// regardless of confirm.
func checkPushProtection(a gitToolArgs, p GitPolicy, tier gitTier) error {
	if tier != tierNetwork {
		return nil
	}
	for _, arg := range a.Args {
		if looksLikeGitURL(arg) {
			return pushRecoverable(fmt.Errorf("git %s: using an ad-hoc URL/remote is not permitted; use a named remote", a.Subcommand))
		}
	}
	if a.Subcommand != "push" {
		return nil
	}
	if !hasForceFlag(a.Args) && !hasForceRefspec(a.Args) {
		return nil
	}
	for _, arg := range a.Args {
		// Folded, unlike the rebase check, which reads this repository's core.ignoreCase
		// for a branch of this repository: a pushed refspec names a branch on the
		// remote, whose file system and case rules are not knowable from here, and on
		// a case-insensitive remote `HEAD:Main` rewrites the protected main. Refusing
		// every casing costs a force push to a branch that differs from a protected one
		// only in case; allowing one could cost the protected branch.
		if isProtectedBranch(arg, p.ProtectedBranches, true) {
			return pushRefusedOutright(fmt.Errorf("git push: force-pushing protected branch %q is not permitted", arg))
		}
	}
	// A force push that targets the current branch (`+HEAD`, or no refspec) names
	// no branch in argv, so the lexical check above cannot tell whether it lands on
	// a protected branch. Refuse it (safe-bias) when any branch is protected,
	// rather than let a possible protected-branch force-push slip through.
	if len(p.ProtectedBranches) > 0 && forcePushTargetsCurrentBranch(a.Args) {
		return pushRecoverable(errors.New("git push: refusing a force push with no explicit destination branch (it may target a protected branch); name the branch, e.g. `git push --force origin <branch>`"))
	}
	return nil
}

// pushValueFlags are `git push` flags whose value is the FOLLOWING argument (the
// separate-arg form; the --flag=value form carries its value inline and consumes
// nothing). They must be skipped together with their value when scanning for the
// positional remote/refspecs — otherwise the value is misread as the remote and
// shifts every positional, which is exactly how `git push -f -o ci.skip origin`
// (ci.skip consumed as the remote, origin demoted to a "refspec") would smuggle a
// no-explicit-destination force past forcePushTargetsCurrentBranch. -o is the
// short form of --push-option; --receive-pack/--exec are denied outright by the
// global-flag denylist but are listed here for completeness.
var pushValueFlags = map[string]bool{
	"-o":             true,
	"--push-option":  true,
	"--repo":         true,
	"--receive-pack": true,
	"--exec":         true,
}

// pushPositionals returns the positional arguments of a `git push` (the remote
// followed by any refspecs), arity-aware: it skips flags and the value consumed
// by a value-taking flag, so a flag value is never mistaken for the remote.
func pushPositionals(args []string) []string {
	var positional []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		if !strings.HasPrefix(a, "-") {
			positional = append(positional, a)
			continue
		}
		if pushValueFlags[a] && i+1 < len(args) {
			i++ // consume the flag's value so it is not read as the remote
		}
	}
	return positional
}

// forcePushTargetsCurrentBranch reports whether a push relies on git's current
// branch for its destination — an explicit HEAD/+HEAD refspec, or no refspec at
// all (push.default). Such a destination is not present in argv, so it cannot be
// matched against the protected list lexically, and a force push to it is refused
// when any branch is protected. The positional scan is arity-aware (pushPositionals)
// so a value-taking flag cannot shift the remote and hide a no-refspec force.
func forcePushTargetsCurrentBranch(args []string) bool {
	positional := pushPositionals(args)
	// positional[0] (if any) is the remote; the rest are refspecs.
	refspecs := positional
	if len(refspecs) > 0 {
		refspecs = refspecs[1:]
	}
	if len(refspecs) == 0 {
		return true // push.default chooses the current branch
	}
	for _, r := range refspecs {
		if r == "HEAD" || r == "+HEAD" {
			return true
		}
	}
	return false
}

func hasForceFlag(args []string) bool {
	for _, a := range args {
		if a == "-f" || strings.HasPrefix(a, "--force") {
			return true
		}
	}
	return false
}

// hasForceRefspec reports whether any positional refspec is force-prefixed with
// '+' (e.g. "+main" or "+feature:main"), git's non-flag way to force a
// non-fast-forward update — which hasForceFlag does not catch.
func hasForceRefspec(args []string) bool {
	for _, a := range args {
		if strings.HasPrefix(a, "-") {
			continue
		}
		if strings.HasPrefix(a, "+") {
			return true
		}
	}
	return false
}

func looksLikeGitURL(s string) bool {
	// A scheme URL (https://, git://, ssh://) or a transport remote-helper of the
	// generic `<transport>::<address>` form. ext:: is git's built-in
	// arbitrary-command transport, but ANY `name::` dispatches to a
	// git-remote-<name> helper on PATH, so match `::` generally, not just ext::.
	if strings.Contains(s, "://") || strings.Contains(s, "::") {
		return true
	}
	at := strings.IndexByte(s, '@')
	colon := strings.IndexByte(s, ':')
	return at >= 0 && colon > at // scp-like user@host:path
}

// isProtectedBranch reports whether a branch name or refspec names one of the
// protected branches. ignoreCase compares the names without regard to case, for a
// branch of a repository whose core.ignoreCase is on: there refs/heads/Main and
// refs/heads/main are one ref, so "Main" is the protected "main". It never
// touches the refs/heads/ prefix, which git always spells in lower case.
func isProtectedBranch(arg string, protected []string, ignoreCase bool) bool {
	if strings.HasPrefix(arg, "-") {
		return false
	}
	for part := range strings.SplitSeq(arg, ":") {
		name := strings.TrimPrefix(part, "+")
		name = strings.TrimPrefix(name, "refs/heads/")
		// git resolves heads/<name> to refs/heads/<name> before trying a tag or
		// branch of that literal name, so a refspec heads/main is main.
		name = strings.TrimPrefix(name, "heads/")
		for _, pb := range protected {
			if name == pb || (ignoreCase && strings.EqualFold(name, pb)) {
				return true
			}
		}
	}
	return false
}
