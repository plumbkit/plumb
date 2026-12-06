package tools

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/plumbkit/plumb/internal/paths"
)

// superproject_pin_submodule_worktree_test.go is PLAN-567's acceptance in the
// layout it was found in. Plumb-ops pins one agent at the private superproject,
// while the public source is a submodule (super/lib) and each PR is worked in a
// linked worktree of that submodule that sits BESIDE the checkout
// (super/lib-wt, like plumb-wt-NNN). The agent names that worktree by path and
// never re-pins. Each tool that acts on a work tree must act in the worktree it
// was handed. It must not act in the pinned superproject, which does not track
// these files, or in the submodule's checkout, which holds another branch.

// libWorktreeBeside adds the linked worktree super/lib-wt of the submodule
// super/lib, with a committed copy of test.sh that KILLS the 42→43 mutant, a
// MARK file only this worktree holds, and two changes to review: an edit to the
// tracked base.go and the untracked wrap.go. The tracked edit matters most: from
// the superproject, `git diff HEAD -- <a path in lib-wt>` exits 0 with nothing,
// which is PLAN-567's "reviews nothing, silently".
// newSubmoduleEnv(t, true) makes the checkout's own test.sh pass everything, so
// a run in the wrong tree is visible as SURVIVED.
func (e *submoduleEnv) libWorktreeBeside(t *testing.T) string {
	t.Helper()
	lib := filepath.Join(e.super, "lib")
	libwt := filepath.Join(e.super, "lib-wt")
	gwGit(t, lib, "worktree", "add", "-q", "-b", "libwt", libwt)
	gwWrite(t, libwt, "test.sh", fmt.Sprintf("echo \"$(/bin/pwd)\" >> %s\n", shellQuote(e.log))+
		"grep -q 43 \"$(dirname \"$0\")/target.txt\" && { echo '--- FAIL: TestAnswer (0.00s)'; exit 1; }\nexit 0\n")
	gwWrite(t, libwt, "MARK", "the lib-wt worktree\n")
	gwWrite(t, libwt, "base.go", "package lib\n\nfunc Base() int { return 1 }\n")
	gwGit(t, libwt, "config", "commit.gpgsign", "false")
	gwGit(t, libwt, "add", "-A")
	gwGit(t, libwt, "-c", "user.email=t@example.com", "-c", "user.name=t", "commit", "-q", "-m", "this copy kills")
	gwWrite(t, libwt, "base.go", "package lib\n\nfunc Base() int { return 2 }\n")
	gwWrite(t, libwt, "wrap.go", "package lib\n\nfunc Wrap(a int) int {\n\treturn a + 1\n}\n")
	return libwt
}

func TestSuperprojectPin_ToolsWorkASubmoduleWorktreeByPath(t *testing.T) {
	e := newSubmoduleEnv(t, true)
	libwt := e.libWorktreeBeside(t)
	lib := filepath.Join(e.super, "lib")
	pinned := func(context.Context) string { return e.super }

	t.Run("minimal_diff_review", func(t *testing.T) {
		files := []string{filepath.Join(libwt, "base.go"), filepath.Join(libwt, "wrap.go")}
		out, err := callReview(t, newReviewTool(e.super), map[string]any{"files": files})
		if err != nil {
			t.Fatalf("reviewing a submodule worktree from a superproject pin failed: %v", err)
		}
		if !strings.Contains(out, "base.go") || !strings.Contains(out, "wrap.go") || !strings.Contains(out, "2 file(s) reviewed") {
			t.Errorf("the worktree's tracked edit and new file were not both reviewed:\n%s", out)
		}
		if root, err := reviewRepoRoot(e.super, files); err != nil || root != paths.Canonical(libwt) {
			t.Errorf("review root = %q, %v; want the submodule worktree %q", root, err, libwt)
		}
	})

	t.Run("run_task", func(t *testing.T) {
		// As the daemon's resolver builds it for plumb-ops: {workspace} is the
		// pinned superproject, and `[tasks.go] working_dir = "plumb"` runs the
		// command in the submodule checkout. The path is workspace-relative, as an
		// agent writes it.
		tool := NewTasks(WriteDeps{Boundary: testBoundaryGuard(e.super), WorkspaceFn: pinned},
			func(context.Context, TaskRequest) (TaskCommand, error) {
				return TaskCommand{
					Slot: "test", Steps: [][]string{{"cat", "MARK"}},
					WorkingDir: lib, Root: e.super, Provenance: "default",
				}, nil
			})
		out, err := callRunTask(t, tool, map[string]any{"slot": "test", "path": "lib-wt"})
		if err != nil {
			t.Fatalf("run_task with a submodule worktree's path from a superproject pin: %v", err)
		}
		if !strings.Contains(out, "the lib-wt worktree") {
			t.Errorf("the command did not run in the worktree (only it holds MARK):\n%s", out)
		}
		if !strings.Contains(out, "running in "+libwt) {
			t.Errorf("the response must report the move to %s:\n%s", libwt, out)
		}
	})

	t.Run("mutation_test", func(t *testing.T) {
		// The commands run in the submodule checkout (working_dir), the same
		// repository as the worktree, so the run can move there.
		out, err := executeMutants(t, e.tool(e.super, lib, ""), filepath.Join(libwt, "target.txt"))
		if err != nil {
			t.Fatalf("mutating a file in a submodule worktree from a superproject pin: %v", err)
		}
		if !strings.Contains(out, "[1] KILLED") || !strings.Contains(out, "re-rooted") {
			t.Errorf("only the worktree's test.sh kills the mutant, after a re-root there; got:\n%s", out)
		}
		e.requireAllRanIn(t, libwt)
		requireContent(t, filepath.Join(libwt, "target.txt"), worktreeTargetOriginal)
	})
}
