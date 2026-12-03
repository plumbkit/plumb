package tools

// git_safe_bare.go — every git child plumb runs refuses to discover a bare
// repository implicitly (PLAN-566).
//
// plumb's write lane refuses to write inside a directory already laid out as a
// git directory (gitadmin_guard.go), but that check is order-dependent: an agent
// can write a bare repository's config first — core.fsmonitor, a textconv diff
// driver, core.sshCommand — and its HEAD, objects/ and refs/ last. A git child
// started inside that directory then discovers the planted repository and runs
// whatever its config names. git's safe.bareRepository=explicit closes exactly
// this class: git still works with a bare repository named by --git-dir or
// GIT_DIR, and with the gitfile of a worktree or submodule, but refuses one it
// would only have found by walking up from its working directory.
//
// The setting is honoured only from protected configuration (system, global,
// command line). The GIT_CONFIG_COUNT/GIT_CONFIG_KEY_n/GIT_CONFIG_VALUE_n
// environment is command-line scope, so a repository's own config cannot turn
// it back off. git older than 2.38 ignores the key: there the protection is
// absent, not broken.

import (
	"context"
	"os/exec"
	"strconv"
	"strings"
)

const (
	gitSafeBareKey   = "safe.bareRepository"
	gitSafeBareValue = "explicit"
)

// gitCommand is exec.CommandContext for a git child, with the environment every
// git child plumb starts must have (gitChildEnv): non-interactive, and no
// implicit bare-repository discovery. Use it for every git child; the
// exceptions are the clean-clone preview (git_clean_clone.go), which runs in an
// environment stripped of GIT_* in a bare repository plumb itself created and
// names it explicitly, and gitChildRun, whose environment comes from the same
// gitChildEnv through its spec. TestGitChildren_AllUseGitCommand holds the line.
func gitCommand(ctx context.Context, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Env = gitChildEnv(nil)
	return cmd
}

// withSafeBareRepository appends safe.bareRepository=explicit to env as one
// more GIT_CONFIG_* entry. It extends an existing GIT_CONFIG_COUNT rather than
// replacing it, so config a user passes the same way survives. A count git
// itself would reject ("bogus count", "too many entries") is left alone: git
// then refuses to run at all, which is safer than any guess at what the user
// meant.
func withSafeBareRepository(env []string) []string {
	n := 0
	if v, ok := envValue(env, "GIT_CONFIG_COUNT"); ok && v != "" {
		parsed, ok := parseGitConfigCount(v)
		if !ok {
			return env
		}
		n = parsed
	}
	idx := strconv.Itoa(n)
	env = withEnvVar(env, "GIT_CONFIG_KEY_"+idx, gitSafeBareKey)
	env = withEnvVar(env, "GIT_CONFIG_VALUE_"+idx, gitSafeBareValue)
	return withEnvVar(env, "GIT_CONFIG_COUNT", strconv.Itoa(n+1))
}

// parseGitConfigCount reads GIT_CONFIG_COUNT the way git does (strtol, base
// 10): leading whitespace and a sign are accepted, anything after the digits
// is not, and a negative count is refused. Reading it more strictly than git
// would leave the setting out of an environment git itself accepts, which is
// how " 1" or "+1" would get through.
func parseGitConfigCount(v string) (int, bool) {
	v = strings.TrimLeft(v, " \t\n\v\f\r")
	digits := strings.TrimPrefix(v, "+")
	if digits == "" || digits[0] < '0' || digits[0] > '9' {
		return 0, false
	}
	n, err := strconv.Atoi(digits)
	return n, err == nil
}

// envValue returns the last value env gives name, the one a child would see.
func envValue(env []string, name string) (string, bool) {
	val, found := "", false
	for _, kv := range env {
		if k, v, ok := strings.Cut(kv, "="); ok && k == name {
			val, found = v, true
		}
	}
	return val, found
}
