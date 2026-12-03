package tools

import (
	"fmt"
	"path/filepath"
	"strings"

	"github.com/plumbkit/plumb/internal/toolerror"
)

// GitAdminPathError is a write aimed inside a git administrative directory:
// a repository's .git directory (config, hooks, refs, the index, info/,
// modules/, worktrees/) or the .git pointer FILE at the root of a linked
// worktree or submodule.
//
// plumb's file tools refuse every such write, because a write there changes
// what git itself does next. A hook under .git/hooks runs on the next commit
// the git tool makes. A url or pushurl in .git/config chooses where the git
// tool's next push goes, so it defeats the network tier's refusal of ad-hoc
// remotes, which inspects only the remote NAME in argv. A .git pointer file
// chooses which repository a checkout belongs to. Both of those were observed
// in the call record: an agent rewrote url and pushurl in .git/config and
// .git/modules/<name>/config through edit_file. The git tool, which is where
// repository state is meant to change, cannot do either (it refuses `config`
// and `remote` outright), so the file lane was the only way round it.
//
// Reads are unaffected: inspecting .git/config or a hook is legitimate and
// harmless.
type GitAdminPathError struct {
	Path string
}

func (e GitAdminPathError) Error() string {
	return fmt.Sprintf(
		"path access denied: %s is inside a git administrative directory (.git). plumb's file tools do not "+
			"write repository metadata — config, hooks, refs, the index, or a worktree's or submodule's .git "+
			"pointer — because a write there changes what git runs and where it pushes, around the git tool's "+
			"policy. Change repository state through the git tool; anything it does not offer is for a human "+
			"to do outside plumb.",
		e.Path,
	)
}

// refuseGitAdminWrite returns the classified refusal when path names a
// location inside a git administrative directory, and nil otherwise.
//
// It checks two spellings of the path, and both are load-bearing:
//
//   - The path as given, so a write THROUGH a .git component is refused even
//     when that component is a symlink or gitdir redirect whose target looks
//     ordinary once resolved.
//   - The canonical path (symlinks resolved, nearest existing ancestor for a
//     file not yet created), so an innocently named link whose target lies
//     inside .git cannot be used to reach it.
func refuseGitAdminWrite(path string) error {
	given := cleanToolPath(path)
	if !inGitAdminPath(given) && !inGitAdminPath(canonicalRoot(path)) {
		return nil
	}
	return toolerror.New(toolerror.KindGitPolicy, GitAdminPathError{Path: given}, toolerror.Remediation{
		Class: toolerror.ClassNone,
		Tool:  "git",
		Reason: "Writes inside a .git directory are refused by design; change repository state " +
			"through the git tool instead.",
	})
}

// inGitAdminPath reports whether any component of p names a git
// administrative directory or pointer file.
func inGitAdminPath(p string) bool {
	for part := range strings.SplitSeq(filepath.ToSlash(p), "/") {
		if isGitAdminComponent(part) {
			return true
		}
	}
	return false
}

// isGitAdminComponent reports whether one path component is ".git" the way a
// filesystem might resolve it, which is not always byte-for-byte:
//
//   - Case-folded, because the default macOS and Windows filesystems are
//     case-insensitive, so ".GIT/config" opens .git/config there.
//   - Ignoring the zero-width and directional code points HFS+ discards when it
//     normalises a name, so ".g" + U+200C + "it" also opens .git. This is the same rule
//     git applies to the paths it checks out (is_hfs_dotgit, CVE-2014-9390).
//
// Applying both everywhere, rather than only on the filesystems that need them,
// costs nothing: a path component that folds to ".git" names nothing a tool has
// any business writing on any platform.
func isGitAdminComponent(name string) bool {
	if len(name) < len(".git") {
		return false
	}
	return strings.EqualFold(strings.Map(dropHFSIgnorable, name), ".git")
}

// dropHFSIgnorable maps the code points HFS+ ignores in file names to -1 (drop)
// and returns every other rune unchanged. The set is git's: U+200C..U+200F,
// U+202A..U+202E, U+206A..U+206F and U+FEFF.
func dropHFSIgnorable(r rune) rune {
	switch {
	case r >= 0x200C && r <= 0x200F,
		r >= 0x202A && r <= 0x202E,
		r >= 0x206A && r <= 0x206F,
		r == 0xFEFF:
		return -1
	}
	return r
}
