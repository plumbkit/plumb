package tools

import (
	"path/filepath"
	"strings"

	"github.com/plumbkit/plumb/internal/paths"
)

// isInWorkspace reports whether uri's path lies inside workspace and is not
// in a common dependency-cache location (Go module cache, GOROOT). Returns
// true if workspace is empty (can't filter without a root, fall back to gopls).
//
// LSP servers (especially gopls workspace_symbols) sometimes return symbols
// from $GOPATH/pkg/mod, /usr/local/go/src, etc. when the query is broad.
// Filtering them out keeps results focused on the user's own code.
func isInWorkspace(uri, workspace string) bool {
	if workspace == "" {
		return true
	}
	path := paths.URIToPath(uri)

	// Reject obvious dependency paths regardless of workspace.
	switch {
	case strings.Contains(path, "/pkg/mod/"):
		return false
	case strings.Contains(path, "/go/libexec/"):
		return false
	case strings.HasPrefix(path, "/usr/local/go/src/"):
		return false
	case strings.HasPrefix(path, "/usr/lib/go/src/"):
		return false
	case strings.HasPrefix(path, "/opt/homebrew/Cellar/go/"):
		return false
	}

	cleaned := filepath.Clean(path)
	cleanedWs := filepath.Clean(workspace)
	return cleaned == cleanedWs || strings.HasPrefix(cleaned, cleanedWs+string(filepath.Separator))
}

// linkedWorktreeFilter answers whether a path lies inside a linked git worktree
// nested under the workspace (`git worktree add .claude/worktrees/x`). Language
// servers index those second checkouts as more of the workspace, so a symbol
// search over a repository with three worktrees under it returned every hit
// four times. The topology index and the file watcher already leave them out
// (paths.LinkedWorktreesOf); this brings the LSP lane into line.
//
// A workspace that is itself a linked worktree is not filtered: LinkedWorktreesOf
// lists only checkouts strictly below the root. LinkedWorktreesOf answers in
// canonical paths, so each worktree is re-spelt under the workspace as given
// (/var versus /private/var on macOS): isInWorkspace compares against that
// spelling, so a hit spelt any other way never reaches this filter.
type linkedWorktreeFilter []string

func newLinkedWorktreeFilter(workspace string) linkedWorktreeFilter {
	if workspace == "" {
		return nil
	}
	var prefixes linkedWorktreeFilter
	canonWs := paths.Canonical(workspace)
	for _, wt := range paths.LinkedWorktreesOf(workspace) {
		if rel, err := filepath.Rel(canonWs, wt); err == nil && !strings.HasPrefix(rel, "..") {
			prefixes = append(prefixes, filepath.Join(filepath.Clean(workspace), rel)+string(filepath.Separator))
		}
	}
	return prefixes
}

// contains reports whether uri's path is inside one of the linked worktrees.
func (f linkedWorktreeFilter) contains(uri string) bool {
	return len(f) > 0 && f.enclosing(paths.URIToPath(uri)) != ""
}

// enclosing is the linked worktree that path is inside, or "".
func (f linkedWorktreeFilter) enclosing(path string) string {
	p := filepath.Clean(path)
	for _, prefix := range f {
		if strings.HasPrefix(p, prefix) {
			return strings.TrimSuffix(prefix, string(filepath.Separator))
		}
	}
	return ""
}
