//go:build integration

package cli

// landing_settings_integration_test.go — strict and the dirty guard are the
// STRICTER of the caller's project's and the project the file lands in. Both
// keys can only tighten, so a project's own strict = true must hold for every
// write into it, whoever's project the writer works in.

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/plumbkit/plumb/internal/config"
)

// nestedProjectRepo is a committed repository B (with B's config) holding a
// nested project C at sub/ (with C's config) and the files x.txt and sub/y.txt.
func nestedProjectRepo(t *testing.T, cfgB, cfgC string) (wsB, wsC string) {
	t.Helper()
	wsB = committedRepo(t, cfgB)
	wsC = filepath.Join(wsB, "sub")
	if err := os.MkdirAll(filepath.Join(wsC, ".plumb"), 0o755); err != nil {
		t.Fatal(err)
	}
	if cfgC != "" {
		if err := os.WriteFile(filepath.Join(wsC, ".plumb", "config.toml"), []byte(cfgC), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(wsC, "y.txt"), []byte("original\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"add", "-A"}, {"commit", "-q", "-m", "nested"}} {
		cmd := exec.Command("git", append([]string{"-C", wsB}, args...)...)
		cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
	}
	return wsB, wsC
}

func soloOn(t *testing.T, global config.Config, ws string) *multiAgentConn {
	t.Helper()
	m := newMultiAgentConnWith(t, global)
	if err := m.sessionStart(t, map[string]any{"workspace": ws}); err != nil {
		t.Fatalf("setup: %v", err)
	}
	return m
}

func callTool(t *testing.T, s *connSession, tool, args string) string {
	t.Helper()
	out, err := registeredTool(t, s, tool).Execute(context.Background(), []byte(args))
	if err != nil {
		return out + " ERROR: " + err.Error()
	}
	return out
}

func editUnreadFile(t *testing.T, s *connSession, path string) string {
	t.Helper()
	return callTool(t, s, "edit_file", `{"file_path":`+quoteJSON(t, path)+`,"edits":[{"old_string":"original","new_string":"edited"}]}`)
}

func overwriteFile(t *testing.T, s *connSession, path string) string {
	t.Helper()
	return callTool(t, s, "write_file", `{"file_path":`+quoteJSON(t, path)+`,"content":"overwritten\n"}`)
}

func TestIsolationAudit_StrictIsTheStricterOfCallerAndLandingProject(t *testing.T) {
	global := config.Defaults()
	global.Edits.BlockDirtyWrites = false

	// The landing project is stricter: B (the caller's) is not strict, C is.
	wsB, wsC := nestedProjectRepo(t, "", "[edits]\nstrict = true\n")
	m := soloOn(t, global, wsB)
	if got := editUnreadFile(t, m.s, filepath.Join(wsC, "y.txt")); !strings.Contains(got, strictRefusal) {
		t.Errorf("a write from B into C edited a file it never read, though C sets strict = true: %s", firstLine(got))
	}
	// Control: B's own file, under B's non-strict settings, is still edited.
	if got := editUnreadFile(t, m.s, filepath.Join(wsB, "x.txt")); strings.Contains(got, strictRefusal) || strings.Contains(got, "ERROR") {
		t.Errorf("control: B's own file was refused under B's non-strict settings: %s", firstLine(got))
	}

	// The caller is stricter: B is strict, C is not. C's laxer config must not
	// relax B's strict for a write into it.
	wsB2, wsC2 := nestedProjectRepo(t, "[edits]\nstrict = true\n", "[edits]\nshow_write_diff = false\n")
	m2 := soloOn(t, global, wsB2)
	if got := editUnreadFile(t, m2.s, filepath.Join(wsC2, "y.txt")); !strings.Contains(got, strictRefusal) {
		t.Errorf("a write from strict B into non-strict C dropped B's strict: %s", firstLine(got))
	}
}

func TestIsolationAudit_DirtyGuardIsTheStricterOfCallerAndLandingProject(t *testing.T) {
	global := config.Defaults()
	global.Edits.BlockDirtyWrites = false
	dirty := func(t *testing.T, path string) {
		t.Helper()
		if err := os.WriteFile(path, []byte("uncommitted work\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	wsB, wsC := nestedProjectRepo(t, "", "[edits]\nblock_dirty_writes = true\n")
	m := soloOn(t, global, wsB)
	dirty(t, filepath.Join(wsC, "y.txt"))
	if got := overwriteFile(t, m.s, filepath.Join(wsC, "y.txt")); !strings.Contains(got, dirtyRefusal) {
		t.Errorf("a write from B overwrote uncommitted work in C, though C sets block_dirty_writes = true: %s", firstLine(got))
	}
	// Control: B's own dirty file, under B's guard (off), is overwritten.
	dirty(t, filepath.Join(wsB, "x.txt"))
	if got := overwriteFile(t, m.s, filepath.Join(wsB, "x.txt")); strings.Contains(got, dirtyRefusal) || strings.Contains(got, "ERROR") {
		t.Errorf("control: B's own dirty file was refused under B's disabled guard: %s", firstLine(got))
	}

	wsB2, wsC2 := nestedProjectRepo(t, "[edits]\nblock_dirty_writes = true\n", "[edits]\nshow_write_diff = false\n")
	m2 := soloOn(t, global, wsB2)
	dirty(t, filepath.Join(wsC2, "y.txt"))
	if got := overwriteFile(t, m2.s, filepath.Join(wsC2, "y.txt")); !strings.Contains(got, dirtyRefusal) {
		t.Errorf("a write from guarded B into unguarded C dropped B's dirty guard: %s", firstLine(got))
	}
}

// transaction_apply checks the dirty guard per path: a batch from B (guard off)
// touching a dirty file in C (guard on) is refused for that file.
func TestIsolationAudit_TransactionDirtyGuardIsTheLandingProjects(t *testing.T) {
	global := config.Defaults()
	global.Edits.BlockDirtyWrites = false
	wsB, wsC := nestedProjectRepo(t, "", "[edits]\nblock_dirty_writes = true\n")
	m := soloOn(t, global, wsB)
	y := filepath.Join(wsC, "y.txt")
	if err := os.WriteFile(y, []byte("original uncommitted\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	tx := func(path string) string {
		return callTool(t, m.s, "transaction_apply", `{"operations":[{"file_path":`+quoteJSON(t, path)+
			`,"edits":[{"old_string":"original","new_string":"edited"}]}],"allow_nondurable":true}`)
	}
	if got := tx(y); !strings.Contains(got, dirtyRefusal) {
		t.Errorf("a transaction from B edited uncommitted work in C, though C sets block_dirty_writes = true: %s", firstLine(got))
	}
	// Control: B's own dirty file, under B's guard (off), is edited.
	x := filepath.Join(wsB, "x.txt")
	if err := os.WriteFile(x, []byte("original uncommitted\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := tx(x); strings.Contains(got, dirtyRefusal) || strings.Contains(got, "ERROR") {
		t.Errorf("control: a transaction on B's own dirty file was refused under B's disabled guard: %s", firstLine(got))
	}
}
