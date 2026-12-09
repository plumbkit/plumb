package tools_test

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/plumbkit/plumb/internal/lsp/protocol"
	"github.com/plumbkit/plumb/internal/tools"
)

// A language server indexes linked worktrees nested in the workspace as more
// of the workspace, so each symbol came back once per checkout. The worktree
// copies are left out and counted; a search from the worktree itself keeps
// its own copy (the control half).
func TestWorkspaceSymbols_LeavesOutNestedLinkedWorktrees(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not on PATH")
	}
	repo := t.TempDir()
	git := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = repo
		cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	git("init", "-q")
	git("commit", "-q", "--allow-empty", "-m", "init")
	wt := filepath.Join(repo, ".claude", "worktrees", "feature")
	git("worktree", "add", "-q", "-b", "feature", wt)

	sym := func(path string) protocol.SymbolInformation {
		return protocol.SymbolInformation{
			Name: "Handle", Kind: protocol.SKFunction,
			Location: protocol.Location{URI: "file://" + path},
		}
	}
	mainFile := filepath.Join(repo, "handle.go")
	wtFile := filepath.Join(wt, "handle.go")
	// A plain directory whose name extends the worktree's ("feature-docs" beside
	// "feature") is ordinary workspace code: a prefix match without the
	// separator would drop it as a worktree copy.
	siblingFile := filepath.Join(repo, ".claude", "worktrees", "feature-docs", "handle.go")
	args, _ := json.Marshal(map[string]any{"query": "Handle"})

	run := func(ws string) string {
		t.Helper()
		mock := &mockLSP{wsSymbols: []protocol.SymbolInformation{sym(mainFile), sym(wtFile), sym(siblingFile)}}
		tool := tools.NewWorkspaceSymbols(mock, nil, 0, 0, func(context.Context) string { return ws })
		out, err := tool.Execute(context.Background(), args)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}

	out := run(repo)
	if !strings.Contains(out, "Found 2 symbol(s)") || strings.Contains(out, wtFile) || !strings.Contains(out, siblingFile) {
		t.Errorf("the worktree copy was not left out:\n%s", out)
	}
	if !strings.Contains(out, "1 match(es) inside linked git worktrees") {
		t.Errorf("the left-out copy is not counted:\n%s", out)
	}

	own := run(wt)
	if !strings.Contains(own, wtFile) || strings.Contains(own, "linked git worktrees") {
		t.Errorf("a search from the worktree must keep its own copy:\n%s", own)
	}
}
