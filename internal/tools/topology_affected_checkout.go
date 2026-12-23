package tools

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/plumbkit/plumb/internal/paths"
	"github.com/plumbkit/plumb/internal/topology"
)

// Which checkout and which Go module topology_affected answers for. The index holds
// the main checkout only, and it links files by import path alone, so two kinds of
// path need care: a changed file inside a linked worktree, and an importer that no
// module contains.

// indexedCheckoutFiles re-spells each changed file that lies in a linked worktree
// under root as the same file of the checkout the worktree belongs to, which is
// the one the index holds, and returns the note that says so ("" when there was
// none). Without it such a file matched nothing and the answer was "none found",
// which reads as "no tests to run".
func indexedCheckoutFiles(root string, files []string) ([]string, string) {
	var worktrees linkedWorktreeFilter // resolved on the first file, and only then
	out := slices.Clone(files)
	var note strings.Builder
	noted := map[string]bool{}
	for i, f := range files {
		if i == 0 {
			worktrees = newLinkedWorktreeFilter(root)
		}
		if len(worktrees) == 0 {
			break
		}
		abs := f
		if !filepath.IsAbs(abs) {
			abs = filepath.Join(root, f)
		}
		wt := worktrees.enclosing(abs)
		if wt == "" {
			// The same file through a symlink (/private/var for /var): the worktrees
			// are spelled under root as given, so spell the file that way too.
			rel, err := filepath.Rel(paths.Canonical(root), paths.Canonical(abs))
			if err != nil {
				continue
			}
			abs = filepath.Join(root, rel)
			if wt = worktrees.enclosing(abs); wt == "" {
				continue
			}
		}
		main := mainCheckoutAbove(root, wt)
		if main != "" {
			rel, err := filepath.Rel(wt, abs)
			if err != nil {
				continue
			}
			out[i] = relativeTo(root, filepath.Join(main, rel))
		}
		if !noted[wt] {
			noted[wt] = true
			note.WriteString(worktreeNote(relativeTo(root, wt), relativeTo(root, main), main != ""))
		}
	}
	return out, note.String()
}

// worktreeNote says that wt is not indexed and what the answer is about instead.
func worktreeNote(wt, main string, mapped bool) string {
	if !mapped {
		return fmt.Sprintf("NOT INDEXED — %s is a linked git worktree, which the index leaves out, and its main checkout "+
			"is not above it in this workspace: nothing below speaks for its files. Pin it with session_start to ask there.\n\n", wt)
	}
	return fmt.Sprintf("note: %s is a linked git worktree, which the index leaves out. This answers for the same files in its "+
		"main checkout (%s), so tests and imports that only the worktree has are missing. "+
		"Run the targets in the worktree: run_task(path: %q, …).\n\n", wt, main, wt)
}

// relativeTo is path as the index spells it, relative to root.
func relativeTo(root, path string) string {
	if rel, err := filepath.Rel(root, path); err == nil {
		return rel
	}
	return path
}

// mainCheckoutAbove is the main checkout that the linked worktree wt belongs to,
// looked for among the directories from wt up to root; "" when it is not there.
func mainCheckoutAbove(root, wt string) string {
	c, ok := paths.CheckoutAt(wt)
	if !ok {
		return ""
	}
	for dir := filepath.Dir(wt); ; dir = filepath.Dir(dir) {
		if m, ok := paths.CheckoutAt(dir); ok && m.GitDir == c.CommonDir {
			return dir
		}
		if dir == filepath.Clean(root) || dir == filepath.Dir(dir) {
			return ""
		}
	}
}

// goModuleScope leaves out the Go files that no module contains when the change
// itself is in one. The index resolves an import by its path wherever the
// importing file lies, so a stray copy of a test (a frozen fixture, a saved
// probe) counts as an importer, yet go test cannot run it. In a tree that does not
// use modules nothing is left out.
//
// Not safe for concurrent use: it belongs to one gather.
type goModuleScope struct {
	root    string
	inside  map[string]bool // directory -> a go.mod is in it or above it
	dropped map[string]bool // files left out
}

func newGoModuleScope(root string) *goModuleScope {
	return &goModuleScope{root: root, inside: map[string]bool{}, dropped: map[string]bool{}}
}

// excludes reports whether n, which depends on changed, is to be left out.
func (s *goModuleScope) excludes(changed, n topology.Node) bool {
	if n.Language != "go" || changed.Language != "go" ||
		s.inModule(filepath.Dir(n.Path)) || !s.inModule(filepath.Dir(changed.Path)) {
		return false
	}
	s.dropped[n.Path] = true
	return true
}

func (s *goModuleScope) leftOut() int { return len(s.dropped) }

// inModule reports whether dir or a directory above it holds a go.mod. It looks past
// the workspace root, which may itself be a directory of a larger module.
func (s *goModuleScope) inModule(dir string) bool {
	if !filepath.IsAbs(dir) {
		dir = filepath.Join(s.root, dir)
	}
	if in, ok := s.inside[dir]; ok {
		return in
	}
	info, err := os.Stat(filepath.Join(dir, "go.mod"))
	in := err == nil && info.Mode().IsRegular()
	if parent := filepath.Dir(dir); !in && parent != dir {
		in = s.inModule(parent)
	}
	s.inside[dir] = in
	return in
}
