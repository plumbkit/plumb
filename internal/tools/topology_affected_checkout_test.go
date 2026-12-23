package tools_test

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/plumbkit/plumb/internal/config"
	"github.com/plumbkit/plumb/internal/tools"
	"github.com/plumbkit/plumb/internal/topology"
	goext "github.com/plumbkit/plumb/internal/topology/extractors/golang"
)

// affectedFixture is a workspace that holds one module in mod/, a loose copy of an
// importing test outside every module, and a linked worktree of the repository.
// It returns the tool over the workspace's index, and the workspace.
func affectedFixture(t *testing.T) (tool *tools.TopologyAffected, ws string) {
	t.Helper()
	// Not t.TempDir: make test points GOTMPDIR inside plumb's checkout, and there
	// plumb's own go.mod is above every file, so none is outside a module.
	ws, err := os.MkdirTemp("", "affected") //nolint:usetesting // t.TempDir may be inside plumb's own module, see above
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(ws) })
	importer := "import (\n\t\"testing\"\n\n\t\"example.com/m/core\"\n)\n\n"
	files := map[string]string{
		"mod/core/core.go":      "package core\n\nfunc Answer() int { return 42 }\n",
		"mod/core/core_test.go": "package core\n\nimport \"testing\"\n\nfunc TestCore(t *testing.T) { _ = Answer() }\n",
		"mod/user/user_test.go": "package user\n\n" + importer + "func TestUser(t *testing.T) { _ = core.Answer() }\n",
		"mod/go.mod":            "module example.com/m\n\ngo 1.27\n",
		"notes/frozen_test.go":  "package frozen\n\n" + importer + "func TestFrozen(t *testing.T) { _ = core.Answer() }\n",
	}
	for name, src := range files {
		path := filepath.Join(ws, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(src), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for _, args := range [][]string{
		{"init", "-q"},
		{"add", "-A"},
		{"-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-q", "--no-verify", "-m", "x"},
		{"worktree", "add", "-q", "-b", "side", ".wt/side"},
	} {
		if out, err := exec.Command("git", append([]string{"-C", ws}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	s, err := topology.Open(ws, config.TopologyConfig{MaxFileSizeBytes: 512 * 1024}, []topology.Extractor{goext.New()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	tool = tools.NewTopologyAffected(func(context.Context) *topology.Store { return s })
	// The import edges are resolved after the files are indexed, so wait for the
	// answer that needs one rather than for the files.
	deadline := time.Now().Add(15 * time.Second)
	for !strings.Contains(affected(t, tool, "mod/core/core.go"), "mod/user") {
		if time.Now().After(deadline) {
			t.Fatalf("the importer was never linked:\n%s", affected(t, tool, "mod/core/core.go"))
		}
		time.Sleep(20 * time.Millisecond)
	}
	return tool, ws
}

func affected(t *testing.T, tool *tools.TopologyAffected, file string) string {
	t.Helper()
	args, _ := json.Marshal(map[string]any{"files": []string{file}})
	out, err := tool.Execute(context.Background(), args)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// A changed file in a linked worktree matched nothing in the index, and the answer
// was "none found". It is answered from the main checkout's copy, and says so.
func TestTopologyAffected_WorktreeFileAnswersFromItsMainCheckout(t *testing.T) {
	tool, ws := affectedFixture(t)
	for _, file := range []string{".wt/side/mod/core/core.go", filepath.Join(ws, ".wt/side/mod/core/core.go")} {
		out := affected(t, tool, file)
		for _, want := range []string{"TestCore", "mod/user", ".wt/side is a linked git worktree", `run_task(path: ".wt/side"`} {
			if !strings.Contains(out, want) {
				t.Errorf("%s: answer lacks %q:\n%s", file, want, out)
			}
		}
	}
	// The workspace reached through a symlink is the same worktree.
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(ws, link); err != nil {
		t.Fatal(err)
	}
	if out := affected(t, tool, filepath.Join(link, ".wt/side/mod/core/core.go")); !strings.Contains(out, "TestCore") {
		t.Errorf("a worktree file spelled through a symlink found no tests:\n%s", out)
	}
	if out := affected(t, tool, "mod/core/core.go"); strings.Contains(out, "worktree") {
		t.Errorf("a file of the main checkout must carry no worktree note:\n%s", out)
	}
}

// An importer outside every Go module cannot be run by go test, so it is left out
// and counted.
func TestTopologyAffected_LeavesOutImportersInNoModule(t *testing.T) {
	tool, _ := affectedFixture(t)
	out := affected(t, tool, "mod/core/core.go")
	if strings.Contains(out, "notes") {
		t.Errorf("a loose file outside every module is listed as a package to run:\n%s", out)
	}
	if !strings.Contains(out, "left out: 1 Go file") {
		t.Errorf("the file left out is not counted:\n%s", out)
	}
}
