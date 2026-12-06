package tools

import (
	"fmt"
	"os"
	"path/filepath"
)

// reviewRepoRoot is the work tree minimal_diff_review diffs in. With no files
// it is the pinned workspace's repository. With files it is the work tree that
// holds them: a linked worktree or submodule checkout under the pinned
// workspace has its own HEAD and index, and diffing its files from the pinned
// repository silently reviews nothing or compares them against the wrong
// commit. Resolving it here means one agent working one worktree per PR does
// not have to re-pin the connection before every review (PLAN-567).
//
// Every file must sit in the same work tree, because one git diff runs in one.
// The paths have already passed the boundary guard, so this only chooses
// which admitted checkout to run in; it never widens what may be read.
func reviewRepoRoot(ws string, files []string) (string, error) {
	if len(files) == 0 {
		return findGitRoot(ws)
	}
	// Files usually share a few directories; ask git once per directory.
	byDir := map[string]string{}
	root := ""
	for _, f := range files {
		dir := reviewDirOf(f)
		tree, ok := byDir[dir]
		if !ok {
			var err error
			if tree, err = findGitRoot(dir); err != nil {
				return "", err
			}
			byDir[dir] = tree
		}
		if root == "" {
			root = tree
		} else if tree != root {
			return "", reviewMixedTreesError{first: root, other: tree, file: f}
		}
	}
	return root, nil
}

// reviewDirOf is the directory to find path's work tree from: path itself when
// it is a directory, the directory holding it when it is a file, and otherwise
// its closest existing ancestor. A file deleted in the working tree (possibly
// with its whole directory), or a symlink whose target is gone, is still
// reviewed from the work tree that held it. os.Stat follows the link, so a
// dangling one counts as missing.
func reviewDirOf(path string) string {
	for p := path; ; {
		if fi, err := os.Stat(p); err == nil {
			if fi.IsDir() {
				return p
			}
			return filepath.Dir(p)
		}
		parent := filepath.Dir(p)
		if parent == p {
			return p
		}
		p = parent
	}
}

// reviewMixedTreesError refuses files from two work trees in one review.
type reviewMixedTreesError struct {
	first, other, file string
}

func (e reviewMixedTreesError) Error() string {
	return fmt.Sprintf("minimal_diff_review: %s is in the work tree %s, but the first file is in %s; "+
		"one review diffs one work tree, so review each checkout in its own call", e.file, e.other, e.first)
}
