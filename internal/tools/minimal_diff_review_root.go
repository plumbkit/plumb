package tools

import (
	"fmt"
	"path/filepath"
)

// reviewRepoRoot is the work tree minimal_diff_review diffs in. With no files
// it is the pinned workspace's repository. With files it is the work tree that
// holds them: a linked worktree or submodule checkout under the pinned
// workspace has its own HEAD and index, and diffing its files from the pinned
// repository fails ("bad revision") or compares them against the wrong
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
	root, err := fileWorkTree(files[0])
	if err != nil {
		return "", err
	}
	for _, f := range files[1:] {
		other, err := fileWorkTree(f)
		if err != nil {
			return "", err
		}
		if other != root {
			return "", reviewMixedTreesError{first: root, other: other, file: f}
		}
	}
	return root, nil
}

// fileWorkTree finds the work tree holding path. A file deleted in the working
// tree no longer exists, so its directory answers instead.
func fileWorkTree(path string) (string, error) {
	if root, err := findGitRoot(path); err == nil {
		return root, nil
	}
	return findGitRoot(filepath.Dir(path))
}

// reviewMixedTreesError refuses files from two work trees in one review.
type reviewMixedTreesError struct {
	first, other, file string
}

func (e reviewMixedTreesError) Error() string {
	return fmt.Sprintf("minimal_diff_review: %s is in the work tree %s, but the first file is in %s; "+
		"one review diffs one work tree, so review each checkout in its own call", e.file, e.other, e.first)
}
