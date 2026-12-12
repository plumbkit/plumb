package tools

import (
	"context"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

// mutationtest_shorten.go keeps locations out of mutation_test's report. A failing Go
// test names files by absolute path, and under a work tree that path opens with the
// same long prefix on every line, and runs through a TempDir ("<tree>/.testcache/
// TestFoo1234567/001/") the reader cannot use either. Twenty mutants of that repeated
// the prefix a hundred times and buried the verdicts. The report says where the
// commands ran once ("ran in:") and gives every other path relative to it.

// testTempDir is a Go test's TempDir under a checkout's .testcache (GOTMPDIR pointed
// there): a directory named for the test and a counter, unique per run and useless
// to the reader.
var testTempDir = regexp.MustCompile(`\.testcache/[^/\s]+/\d+`)

// reportRoots collects the directories whose prefix the report drops from paths: the
// workspace, where each command runs, and both ends of every re-root. Longest first,
// so a work tree nested under the workspace is stripped as itself and not left with
// half its path.
func (t *MutationTest) reportRoots(ctx context.Context, plan mutationPlan) []string {
	var roots []string
	add := func(dir string) {
		if dir = strings.TrimRight(dir, string(filepath.Separator)); dir != "" && !slices.Contains(roots, dir) {
			roots = append(roots, dir)
		}
	}
	if t.deps.WorkspaceFn != nil {
		add(t.deps.WorkspaceFn(ctx))
	}
	add(t.commandDir(ctx, plan.compile))
	add(t.commandDir(ctx, plan.test))
	for _, r := range plan.reroots {
		add(r.dir)
		add(r.from)
	}
	slices.SortStableFunc(roots, func(a, b string) int { return len(b) - len(a) })
	return roots
}

// pathShortener returns the function the report passes its text through: each root
// followed by a separator is dropped (so /work/tree/pkg/x_test.go reads pkg/x_test.go),
// and a test TempDir collapses to $TMP. Text with neither passes through untouched.
func pathShortener(roots []string) func(string) string {
	return func(s string) string {
		for _, r := range roots {
			s = strings.ReplaceAll(s, r+string(filepath.Separator), "")
		}
		return testTempDir.ReplaceAllLiteralString(s, "$TMP")
	}
}
