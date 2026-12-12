package tools

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"github.com/plumbkit/plumb/internal/callphase"
	"github.com/plumbkit/plumb/internal/paths"
)

// dirty_guard.go is the uncommitted-changes guard: it asks git which files a
// destructive write would lose work from, and turns the answer into a refusal.
//
// The guard fails closed inside a git work tree. If git is missing, or cannot
// read the repository, "not dirty" would be a guess made over the very work the
// guard exists to protect, so the write is refused and the refusal says the check
// could not run and that dirty_ok: true overrides it. A path outside every work
// tree, or one that does not exist yet, holds nothing git could be asked about,
// and is never refused for that.

// errDirtyCheckFailed opens the refusal for a check that could not run, in every
// tool that applies the guard. It is wrapped, not just printed, so dirtyWrite can
// tell the refusal from one about a file that is dirty and give it its own kind.
var errDirtyCheckFailed = errors.New("the uncommitted-changes check could not run")

// dirtyBasenamesInDir runs one `git status` call for a set of files within dir
// and returns the set of dirty basenames. A non-nil error means dir is inside a
// git work tree (or holds the files asked about) but git could not say what is
// dirty: the caller must not read the empty set as "clean". dir outside every
// work tree, or without any of the files, is not an error.
//
// Batching files from the same directory avoids spawning one git process per
// file in transaction_apply. files == nil asks about the whole of dir.
//
// skipUntracked controls how untracked files ("??") are reported. A destructive
// write (overwrite, edit, delete) that lands on an untracked file destroys content
// git cannot recover, so those callers pass false and an untracked file counts as
// dirty. A move/copy (rename_file, copy_file) preserves the source content, so
// those callers pass true to skip untracked files and avoid blocking on a
// brand-new file that has nothing at HEAD to lose.
func dirtyBasenamesInDir(ctx context.Context, dir string, files []string, skipUntracked bool) (map[string]bool, error) {
	dirty, err := statusDirtyBasenames(ctx, dir, files, skipUntracked)
	if err != nil {
		return nil, unlessNothingToLose(ctx, dir, files, err)
	}
	return dirty, nil
}

// statusDirtyBasenames is dirtyBasenamesInDir before it decides what a failure
// means: the error is `git status`'s own, whether or not dir is in a work tree.
// A nil error means git ran, which it does only in a work tree.
func statusDirtyBasenames(ctx context.Context, dir string, files []string, skipUntracked bool) (map[string]bool, error) {
	out, err := gitStatusPorcelainZ(ctx, dir, files)
	if err != nil {
		return nil, err
	}
	dirty := make(map[string]bool)
	for _, e := range parsePorcelainZ(out) {
		if skipUntracked && e.untracked() {
			continue
		}
		// Porcelain paths are relative to the REPOSITORY root, not to dir, so a file
		// below the root reads "sub/y.txt". The literal pathspecs confine every
		// entry to dir, so its basename is the file asked about.
		dirty[filepath.Base(e.path)] = true
	}
	return dirty, nil
}

// gitStatusPorcelainZ returns the NUL-separated porcelain status of files in dir.
func gitStatusPorcelainZ(ctx context.Context, dir string, files []string) ([]byte, error) {
	args := make([]string, 0, 4+len(files))
	args = append(args, "status", "--porcelain=v1", "-z", "--")
	for _, f := range files {
		// Literal: a basename is never a glob, so it matches only itself in dir.
		args = append(args, ":(literal)"+f)
	}
	// Read-only: never take .git/index.lock (see gitReadArgv). This runs on
	// every destructive write, so it is the likeliest source of a stranded lock.
	cmd := gitCommand(ctx, gitReadArgv(args)...) //nolint:gosec // G204: argv is package literals plus `files`, which are basenames within dir supplied by plumb's own write path and passed after the "--" separator, so they cannot be read as flags
	cmd.Dir = dir
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("git status in %s: %w", dir, withGitStderr(err))
	}
	return out, nil
}

// withGitStderr adds git's own first line to an exit error, whose text alone is
// only "exit status 128".
func withGitStderr(err error) error {
	if ee, ok := errors.AsType[*exec.ExitError](err); ok {
		if msg := gitFirstLine(strings.TrimSpace(string(ee.Stderr))); msg != "" {
			return fmt.Errorf("%s: %w", msg, err)
		}
	}
	return err
}

// unlessNothingToLose is the answer to a failed `git status`: err when dir could
// hold uncommitted work git was not able to look at, nil when it cannot.
func unlessNothingToLose(ctx context.Context, dir string, files []string, err error) error {
	if !anyOnDisk(dir, files) || !insideWorkTree(ctx, dir) {
		return nil
	}
	return err
}

// anyOnDisk reports whether any of files (or dir itself, for none) exists. A path
// that is not there holds no working-tree content to lose, whatever git says.
func anyOnDisk(dir string, files []string) bool {
	if len(files) == 0 {
		_, err := os.Stat(dir)
		return !errors.Is(err, fs.ErrNotExist)
	}
	for _, f := range files {
		if _, err := os.Lstat(filepath.Join(dir, f)); !errors.Is(err, fs.ErrNotExist) {
			return true
		}
	}
	return false
}

// insideWorkTree reports whether dir is in a git work tree, as git decides it. It
// runs only after a failed `git status`, and it separates the two ways that fails:
//
//   - git says dir is in no repository ("not a git repository"). Then there is no
//     work tree and nothing for the guard to protect, whatever the disk shows: git
//     says so for a ceiling directory (GIT_CEILING_DIRECTORIES) between dir and a
//     .git, for an empty .git, for one holding only a HEAD, and for a repository
//     whose HEAD it cannot parse. A walk of the disk would find a .git in each.
//   - git could not say (no git binary, a config it cannot parse, an owner it does
//     not trust, a .git file naming a directory that is gone). It never looked, so
//     the disk decides: a repository there that git would take, or a gitdir link
//     git fails on, is one whose uncommitted work cannot be seen.
func insideWorkTree(ctx context.Context, dir string) bool {
	switch probeGitDir(ctx, dir).place {
	case placeTree:
		return true
	case placeNoRepo:
		return false
	}
	return repositoryOnDisk(dir)
}

// repositoryOnDisk reports whether a git repository is at or above dir, read from
// the disk as git's own discovery accepts one, for when git cannot be asked. A .git
// directory counts only if it is a git directory (gitDirectoryOnDisk), and a
// directory that is not one is not a repository to git, which walks past it, and so
// does this. A .git FILE counts whenever it is a gitdir link (dotGitIsRepository).
func repositoryOnDisk(dir string) bool {
	for d := paths.Canonical(dir); ; {
		if dotGitIsRepository(filepath.Join(d, ".git"), d) {
			return true
		}
		parent := filepath.Dir(d)
		if parent == d {
			return false
		}
		d = parent
	}
}

// dotGitIsRepository reports whether the entry at dotGit, in the directory top,
// marks a repository: a git directory, or a gitdir link.
//
// The two are not alike. An empty directory or one holding a HEAD is what a
// fixture or a stray mkdir leaves, and git walks past it. A .git file is written
// only by git, for a linked worktree or a submodule, so a parseable link says a
// repository was here whether or not its target survives: a worktree whose
// directory under the main repository's .git/worktrees was removed still holds
// the working files that repository tracked, and git fails on it ("gitfile does
// not point to a valid repository") rather than walking up. Counting the link
// whatever it names is what refuses a write over those files, where reading the
// target would have waved it through. A file that holds no gitdir line is not
// git's, and does not count.
func dotGitIsRepository(dotGit, top string) bool {
	info, err := os.Lstat(dotGit)
	if err != nil {
		return false
	}
	if info.IsDir() {
		return gitDirectoryOnDisk(dotGit)
	}
	_, ok := readGitLink(dotGit, top)
	return ok
}

// gitDirectoryOnDisk reports whether dir looks like a git directory to git's own
// test: a HEAD, and the objects and refs of its common directory, which is dir
// itself unless a commondir file names another, as it does in a linked worktree's
// administrative directory (a HEAD and a link back, nothing else). A directory
// with only a HEAD is not one, and git answers "not a git repository" for it.
// It is asked of a .git directory; a .git file is read by dotGitIsRepository.
func gitDirectoryOnDisk(dir string) bool {
	common, _, err := commonDirOf(dir)
	if err != nil {
		return false
	}
	return fileExists(filepath.Join(dir, "HEAD")) &&
		fileExists(filepath.Join(common, "objects")) &&
		fileExists(filepath.Join(common, "refs"))
}

// dirtyVerdict is what the guard concluded about one file.
type dirtyVerdict struct {
	// dirty: the file has uncommitted changes (an untracked file counts, unless the
	// caller asked for the move/copy reading).
	dirty bool
	// err: the file is in a git work tree and git could not say. dirty is false
	// then, and blocks still reports true.
	err error
}

// blocks reports whether the verdict must stop a destructive write.
func (v dirtyVerdict) blocks() bool { return v.dirty || v.err != nil }

// String renders the verdict for file_status: true, false, or unknown.
func (v dirtyVerdict) String() string {
	switch {
	case v.err != nil:
		return "unknown"
	case v.dirty:
		return "true"
	}
	return "false"
}

// refusal is the error for a blocked write, or nil when the verdict does not
// block. tool names the refusing tool and path the file; proceed is what
// dirty_ok: true lets the call do ("proceed", "overwrite").
func (v dirtyVerdict) refusal(tool, path, proceed string) error {
	if v.err != nil {
		return fmt.Errorf("%s: %w for %q (%w); pass dirty_ok: true to %s without it", tool, errDirtyCheckFailed, path, v.err, proceed)
	}
	if v.dirty {
		return fmt.Errorf("%s: %q has uncommitted changes; review and commit first, or pass dirty_ok: true to %s", tool, path, proceed)
	}
	return nil
}

// pathDirtiness is the guard's verdict on one file. skipUntracked is the
// move/copy reading of dirtyBasenamesInDir.
func pathDirtiness(ctx context.Context, path string, skipUntracked bool) dirtyVerdict {
	_, v := pathStatus(ctx, path, skipUntracked)
	return v
}

// pathStatus is pathDirtiness that also says whether `git status` ran, which it
// does only in a work tree. A status that did not run is no repository (a zero
// verdict) unless the file is in a work tree git could not read (verdict.err), so
// a caller that wants to know whether path is in a work tree has its answer
// without asking git again: ran, or an error.
func pathStatus(ctx context.Context, path string, skipUntracked bool) (ran bool, v dirtyVerdict) {
	dir, base := filepath.Dir(path), filepath.Base(path)
	dirty, err := statusDirtyBasenames(ctx, dir, []string{base}, skipUntracked)
	if err != nil {
		return false, dirtyVerdict{err: unlessNothingToLose(ctx, dir, []string{base}, err)}
	}
	return true, dirtyVerdict{dirty: dirty[base]}
}

// writeDirtiness is the verdict on a destructive write to path (overwrite, edit,
// delete): the guard is enabled ([edits] block_dirty_writes) AND the file is dirty
// (untracked files included — overwriting or deleting one is unrecoverable) or
// could not be checked, AND plumb did not write it earlier this session. A file
// plumb wrote this session is its own uncommitted work, so re-editing it is never
// blocked, and git is not asked about it; pre-existing uncommitted work still is.
func writeDirtiness(ctx context.Context, d WriteDeps, path string) dirtyVerdict {
	return guardedDirtiness(ctx, d, path, false)
}

// moveDirtiness is the move/copy (content-preserving) variant of writeDirtiness:
// untracked sources don't count, and a source plumb wrote this session is never
// blocked. It, too, is a no-op when the guard is disabled.
func moveDirtiness(ctx context.Context, d WriteDeps, path string) dirtyVerdict {
	return guardedDirtiness(ctx, d, path, true)
}

func guardedDirtiness(ctx context.Context, d WriteDeps, path string, skipUntracked bool) dirtyVerdict {
	if !d.blockDirtyAt(ctx, path) || d.writes(ctx).Wrote(path) {
		return dirtyVerdict{}
	}
	defer callphase.Begin(ctx, callphase.DirtyCheck)()
	return pathDirtiness(ctx, path, skipUntracked)
}

// checkDirtyWrite is the guard as a destructive write tool applies it: nil when
// dirtyOK is set (git is not asked), when the guard is off, when plumb wrote the
// file this session, or when the file is clean; otherwise the refusal. The tool
// wraps it in whatever classification its error path uses.
func checkDirtyWrite(ctx context.Context, d WriteDeps, path string, dirtyOK bool, tool, proceed string) error {
	if dirtyOK {
		return nil
	}
	return writeDirtiness(ctx, d, path).refusal(tool, path, proceed)
}

// checkDirtyMove is checkDirtyWrite for a move or copy source.
func checkDirtyMove(ctx context.Context, d WriteDeps, path string, dirtyOK bool, tool, proceed string) error {
	if dirtyOK {
		return nil
	}
	return moveDirtiness(ctx, d, path).refusal(tool, path, proceed)
}

// txDirtyCheck batches paths by directory and refuses if any are dirty, or in a
// git work tree that git could not be asked about, and not written by plumb this
// session. It is a no-op when dirty_ok is set; a path is checked only where the
// dirty guard holds for it (blockDirtyAt).
func txDirtyCheck(ctx context.Context, deps WriteDeps, targets []string, dirtyOk bool) error {
	if dirtyOk {
		return nil
	}
	// The caller's own write record, as edit_file uses: on a shared connection
	// another agent's uncommitted plumb write is still work this caller would lose.
	writes := deps.writes(ctx)
	targets = slices.DeleteFunc(slices.Clone(targets), func(p string) bool {
		return !deps.blockDirtyAt(ctx, p) || writes.Wrote(p)
	})
	type dirBatch struct {
		bases []string
		fulls []string
	}
	batches := make(map[string]*dirBatch, len(targets))
	for _, p := range targets {
		dir := filepath.Dir(p)
		if batches[dir] == nil {
			batches[dir] = &dirBatch{}
		}
		batches[dir].bases = append(batches[dir].bases, filepath.Base(p))
		batches[dir].fulls = append(batches[dir].fulls, p)
	}
	var dirtyPaths, uncheckedPaths []string
	var checkErr error
	// In directory order, so the cause a refusal names is the same on every run.
	for _, dir := range slices.Sorted(maps.Keys(batches)) {
		batch := batches[dir]
		dirty, err := dirtyBasenamesInDir(ctx, dir, batch.bases, false)
		if err != nil {
			if checkErr == nil {
				checkErr = err // the first, in directory order
			}
			uncheckedPaths = append(uncheckedPaths, batch.fulls...)
			continue
		}
		for i, base := range batch.bases {
			if dirty[base] {
				dirtyPaths = append(dirtyPaths, batch.fulls[i])
			}
		}
	}
	if len(dirtyPaths) > 0 {
		sort.Strings(dirtyPaths)
		return dirtyWrite(&editLogicErr{fmt.Errorf(
			"transaction_apply: %d file(s) have uncommitted changes; "+
				"review and commit first, or pass dirty_ok: true to overwrite:\n  %s",
			len(dirtyPaths), strings.Join(dirtyPaths, "\n  "),
		)})
	}
	if len(uncheckedPaths) > 0 {
		sort.Strings(uncheckedPaths)
		return dirtyWrite(&editLogicErr{fmt.Errorf(
			"transaction_apply: %w for %d file(s) (%w); "+
				"pass dirty_ok: true to overwrite without it:\n  %s",
			errDirtyCheckFailed, len(uncheckedPaths), checkErr, strings.Join(uncheckedPaths, "\n  "),
		)})
	}
	return nil
}
