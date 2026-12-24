//go:build integration

package cli

// write_settings_isolation_integration_test.go — the [edits] write settings
// (strict, block_dirty_writes) on a connection that carries two conversations
// pinned to two projects. Each setting must be the project the WRITING caller
// works in, not the connection's.

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/plumbkit/plumb/internal/config"
	"github.com/plumbkit/plumb/internal/mcp"
	"github.com/plumbkit/plumb/internal/testkit"
	"github.com/plumbkit/plumb/internal/tools"
)

// newMultiAgentConnWith is newMultiAgentConn over a global config of the test's
// choosing, so a project's one-way (tighten-only) [edits] keys have a looser
// global value to tighten.
func newMultiAgentConnWith(t *testing.T, global config.Config) *multiAgentConn {
	t.Helper()
	_, ss := newOriginStore(t)
	s := newPersistSession(t, config.NewStore(global), ss, "proxy-writesettings")
	if s.collabPool == nil {
		s.collabPool = newCollabPool()
		t.Cleanup(s.collabPool.closeAll)
	}
	start := tools.NewSessionStart(s.workspaceFor, nil, nil, nil, func() string { return "" }, nil).
		WithRepin(s.repinWorkspace).
		WithUnpinned(s.sessionStartUnpinnedErr).
		WithDeclaredAgent(s.declaredAgentCtx).
		WithLinkage(s.linkExternalID)
	return &multiAgentConn{s: s, start: start, write: tools.NewWriteFile(s.buildWriteDeps())}
}

// committedRepo is a git repository holding x.txt, committed and clean, with
// the given .plumb/config.toml (none when cfg is "").
func committedRepo(t *testing.T, cfg string) string {
	t.Helper()
	dir := testkit.TempDir(t)
	run := func(args ...string) {
		cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
		cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Skipf("git %v: %v: %s", args, err, out)
		}
	}
	run("init", "-q")
	if err := os.WriteFile(filepath.Join(dir, "x.txt"), []byte("original\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if cfg != "" {
		if err := os.MkdirAll(filepath.Join(dir, ".plumb"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, ".plumb", "config.toml"), []byte(cfg), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	run("add", "-A")
	run("commit", "-q", "-m", "init")
	return dir
}

// twoProjectConn opens a connection on wsA (conv-a, the connection's owner) and
// pins conv-b to wsB on it.
func twoProjectConn(t *testing.T, global config.Config, wsA, wsB string) *multiAgentConn {
	t.Helper()
	m := newMultiAgentConnWith(t, global)
	if err := m.sessionStart(t, map[string]any{"workspace": wsA, "session_id": "conv-a"}); err != nil {
		t.Fatalf("setup: conv-a: %v", err)
	}
	if err := m.sessionStart(t, map[string]any{"workspace": wsB, "session_id": "conv-b", "force": true}); err != nil {
		t.Fatalf("setup: conv-b: %v", err)
	}
	if got := m.s.workspaceFor(agentCtx("conv-b")); got != wsB {
		t.Fatalf("setup: conv-b resolves to %q, want %q", got, wsB)
	}
	return m
}

func editUnread(t *testing.T, s *connSession, ctx context.Context, ws string) string {
	t.Helper()
	args := `{"file_path":` + quoteJSON(t, filepath.Join(ws, "x.txt")) + `,"edits":[{"old_string":"original","new_string":"edited"}]}`
	out, err := registeredTool(t, s, "edit_file").Execute(ctx, []byte(args))
	if err != nil {
		return out + " ERROR: " + err.Error()
	}
	return out
}

const strictRefusal = "strict"

func TestIsolationAudit_StrictModeOfTheConnectionsProjectGovernsAnotherProject(t *testing.T) {
	global := config.Defaults()
	global.Edits.BlockDirtyWrites = false // keep the dirty guard out of this test
	wsA := committedRepo(t, "")
	wsB := committedRepo(t, "[edits]\nstrict = true\n")

	// Control: a connection opened on B honours B's own strict mode.
	solo := newMultiAgentConnWith(t, global)
	if err := solo.sessionStart(t, map[string]any{"workspace": wsB}); err != nil {
		t.Fatalf("control setup: %v", err)
	}
	if got := editUnread(t, solo.s, context.Background(), wsB); !strings.Contains(got, strictRefusal) {
		t.Fatalf("control: project B's [edits] strict = true is not honoured on its own connection, so this test proves nothing: %s", got)
	}
	if err := exec.Command("git", "-C", wsB, "checkout", "-q", "--", "x.txt").Run(); err != nil {
		t.Fatal(err)
	}

	m := twoProjectConn(t, global, wsA, wsB)
	if got := editUnread(t, m.s, agentCtx("conv-b"), wsB); !strings.Contains(got, strictRefusal) {
		t.Errorf("an agent pinned to B edited a file there it never read, under project A's strict = false, though B's own config sets strict = true: %s", firstLine(got))
	}
	// Control: conv-a, on the connection's own project (strict off), still edits.
	if got := editUnread(t, m.s, agentCtx("conv-a"), wsA); strings.Contains(got, strictRefusal) || strings.Contains(got, "ERROR") {
		t.Errorf("control: conv-a, on the connection's own project, was refused an edit its settings allow: %s", firstLine(got))
	}
}

func overwrite(t *testing.T, s *connSession, ctx context.Context, ws string) string {
	t.Helper()
	args := `{"file_path":` + quoteJSON(t, filepath.Join(ws, "x.txt")) + `,"content":"overwritten\n"}`
	out, err := registeredTool(t, s, "write_file").Execute(ctx, []byte(args))
	if err != nil {
		return out + " ERROR: " + err.Error()
	}
	return out
}

const dirtyRefusal = "dirty_ok"

func TestIsolationAudit_DirtyGuardOfTheConnectionsProjectGovernsAnotherProject(t *testing.T) {
	global := config.Defaults()
	global.Edits.BlockDirtyWrites = false
	wsA := committedRepo(t, "")
	wsB := committedRepo(t, "[edits]\nblock_dirty_writes = true\n")
	dirty := func(ws string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(ws, "x.txt"), []byte("uncommitted work\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	// Control: a connection opened on B honours B's own dirty guard.
	dirty(wsB)
	solo := newMultiAgentConnWith(t, global)
	if err := solo.sessionStart(t, map[string]any{"workspace": wsB}); err != nil {
		t.Fatalf("control setup: %v", err)
	}
	if got := overwrite(t, solo.s, context.Background(), wsB); !strings.Contains(got, dirtyRefusal) {
		t.Fatalf("control: project B's [edits] block_dirty_writes = true is not honoured on its own connection, so this test proves nothing: %s", got)
	}

	m := twoProjectConn(t, global, wsA, wsB)
	if got := overwrite(t, m.s, agentCtx("conv-b"), wsB); !strings.Contains(got, dirtyRefusal) {
		t.Errorf("an agent pinned to B overwrote uncommitted work there under project A's block_dirty_writes = false, though B's own config sets it true: %s", firstLine(got))
	}
	// Control: conv-a, on the connection's own project (guard off), still writes.
	dirty(wsA)
	if got := overwrite(t, m.s, agentCtx("conv-a"), wsA); strings.Contains(got, dirtyRefusal) || strings.Contains(got, "ERROR") {
		t.Errorf("control: conv-a, on the connection's own project, was refused a write its settings allow: %s", firstLine(got))
	}
}

// One write_file by an agent off the connection's root loads its project's
// config once, however many settings the write reads.
func TestIsolationAudit_AWriteLoadsTheCallersProjectConfigOnce(t *testing.T) {
	global := config.Defaults()
	global.Edits.BlockDirtyWrites = false
	wsA, wsB := committedRepo(t, ""), committedRepo(t, "[edits]\nstrict = true\n")
	m := twoProjectConn(t, global, wsA, wsB)
	loads := countProjectLoads(t)
	out := overwrite(t, m.s, mcp.WithCallID(agentCtx("conv-b"), "write-1"), wsB)
	if strings.Contains(out, "ERROR") {
		t.Fatalf("setup: conv-b's write failed: %s", firstLine(out))
	}
	if *loads != 1 {
		t.Errorf("one write_file loaded the caller's project config %d times, want once", *loads)
	}
}
