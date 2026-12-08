package tools

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A path in a client's scratch directory is refused with advice that keeps the
// agent in plumb, never with "re-pin there" (PLAN-604).
func TestWorkspaceBoundaryError_TempDirectoryIsNotAProject(t *testing.T) {
	root := t.TempDir()
	link := filepath.Join(t.TempDir(), "tmp-link")
	if err := os.Symlink(root, link); err != nil {
		t.Fatal(err)
	}
	orig := tempDirRoots
	tempDirRoots = func() []string { return []string{"", link} }
	t.Cleanup(func() { tempDirRoots = orig })

	resolved, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{filepath.Join(link, "s", "f.txt"), filepath.Join(resolved, "f.txt")} {
		msg := WorkspaceBoundaryError{Workspace: "/w", Path: p}.Error()
		for _, want := range []string{"workspace boundary violation", "temporary directory", "extra_roots", "--allow-dir", "do not re-pin"} {
			if !strings.Contains(msg, want) {
				t.Errorf("path %s: message lacks %q:\n%s", p, want, msg)
			}
		}
		if strings.Contains(msg, "call session_start") {
			t.Errorf("path %s: message still sends the agent to re-pin:\n%s", p, msg)
		}
	}

	// Positive control: a sibling whose name merely starts with the root's is
	// not under it, and gets the ordinary different-project refusal.
	msg := WorkspaceBoundaryError{Workspace: "/w", Path: link + "-other/f.txt"}.Error()
	if strings.Contains(msg, "temporary directory") || !strings.Contains(msg, "call session_start") {
		t.Errorf("a path beside the temp root was treated as inside it:\n%s", msg)
	}

	// A workspace that is itself in the temp directory has real sibling
	// projects there: they keep the different-project refusal.
	msg = WorkspaceBoundaryError{Workspace: filepath.Join(link, "repo"), Path: filepath.Join(link, "other", "f.go")}.Error()
	if strings.Contains(msg, "temporary directory") || !strings.Contains(msg, "call session_start") {
		t.Errorf("a sibling project of a temp-dir workspace got the scratch advice:\n%s", msg)
	}

	// A TMPDIR of "/" must not make every path temporary.
	tempDirRoots = func() []string { return []string{"/"} }
	if got := tempDirOf("/Users/x/project/f.go"); got != "" {
		t.Errorf("with a root of /, tempDirOf = %q, want none", got)
	}
}
