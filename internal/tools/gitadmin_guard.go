package tools

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/plumbkit/plumb/internal/toolerror"
)

// GitAdminPathError is a write aimed inside a git administrative directory:
// a repository's .git directory (config, hooks, refs, the index, info/,
// modules/, worktrees/), the .git pointer FILE at the root of a linked
// worktree or submodule, or any directory laid out as a git directory
// whatever its name (a bare repository, a separated gitdir).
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
		"path access denied: %s is inside a git administrative directory. plumb's file tools do not "+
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
// It asks three questions, and each is load-bearing:
//
//   - Does the path AS GIVEN have a .git component? A write through a .git that
//     is itself a symlink to a relocated gitdir resolves to an ordinary-looking
//     path, so only the given spelling shows it.
//   - Does the CANONICAL path (symlinks resolved, nearest existing ancestor for
//     a file not yet created) have one? An innocently named link whose target
//     lies inside .git shows only there.
//   - Is the canonical path inside a directory LAID OUT as a git directory,
//     whatever it is called? A bare repository, a `--separate-git-dir` target
//     or any `repo.git` directory is an administrative directory with no .git
//     component in its path at all.
//
// root bounds the layout walk: it is the allowed root that admitted the write,
// so the walk never stats outside what the policy already ruled on.
func refuseGitAdminWrite(path, root string) error {
	given := cleanToolPath(path)
	canonical := canonicalRoot(path)
	if !inGitAdminPath(given) && !inGitAdminPath(canonical) && !withinGitDirLayout(canonical, root) {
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
// filesystem might resolve it, which is not always byte-for-byte. These are
// the rules git applies to the paths it checks out (is_hfs_dotgit and
// is_ntfs_dotgit, CVE-2014-9390; git enables both on every platform by
// default):
//
//   - Case-folded, because the default macOS and Windows filesystems are
//     case-insensitive, so ".GIT/config" opens .git/config there.
//   - Ignoring the zero-width and directional code points HFS+ discards when it
//     normalises a name, so ".g" + U+200C + "it" also opens .git.
//   - Ignoring what NTFS ignores: trailing dots and spaces, and an alternate
//     data stream suffix (".git::$INDEX_ALLOCATION"). The 8.3 short name
//     "git~1" opens .git there too.
//
// Applying all of them everywhere, rather than only on the filesystems that
// need them, costs nothing: a component that folds to ".git" names nothing a
// tool has any business writing on any platform.
func isGitAdminComponent(name string) bool {
	name = strings.Map(dropHFSIgnorable, name)
	if before, _, ok := strings.Cut(name, ":"); ok {
		name = before
	}
	name = strings.TrimRight(name, ". ")
	return strings.EqualFold(name, ".git") || strings.EqualFold(name, "git~1")
}

// withinGitDirLayout reports whether canonical, or any directory above it up
// to and including root, is laid out as a git directory: a HEAD file beside
// objects/ and refs/ directories, the test git itself uses (is_git_directory)
// before it will treat a directory as a repository. A path that does not exist
// yet starts the walk at its parent. The walk costs one Lstat per directory
// that has no HEAD, so an ordinary write pays a handful of syscalls.
func withinGitDirLayout(canonical, root string) bool {
	if root == "" || !withinRoot(root, canonical) {
		return false
	}
	dir := canonical
	if info, err := os.Lstat(dir); err != nil || !info.IsDir() {
		dir = filepath.Dir(dir)
	}
	for withinRoot(root, dir) {
		if isGitDirLayout(dir) {
			return true
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return false
		}
		dir = parent
	}
	return false
}

func isGitDirLayout(dir string) bool {
	head, err := os.Lstat(filepath.Join(dir, "HEAD"))
	if err != nil || !head.Mode().IsRegular() {
		return false
	}
	for _, sub := range []string{"objects", "refs"} {
		info, err := os.Stat(filepath.Join(dir, sub))
		if err != nil || !info.IsDir() {
			return false
		}
	}
	return true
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
