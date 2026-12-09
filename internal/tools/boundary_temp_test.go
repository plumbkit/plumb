package tools

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/plumbkit/plumb/internal/toolerror"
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

	// The structured remediation agrees with the prose: fix the call, never
	// re-pin (the review of #754 found _meta still naming session_start).
	scratch := filepath.Join(link, "s", "f.txt")
	var te *toolerror.Error
	if !errors.As(NewWorkspaceBoundaryError("/w", scratch), &te) {
		t.Fatal("the scratch refusal carries no classification")
	}
	if te.Kind != toolerror.KindWorkspaceBoundary || te.Remediation.Class != toolerror.ClassFixArguments || te.Remediation.Tool != "" {
		t.Errorf("scratch remediation = %+v (kind %s), want fix_arguments with no tool", te.Remediation, te.Kind)
	}
	if !errors.As(NewWorkspaceBoundaryError("/w", "/other/f.go"), &te) || te.Remediation.Class != toolerror.ClassRepinWorkspace {
		t.Errorf("an ordinary refusal lost its re-pin remediation: %+v", te.Remediation)
	}

	// A path inside the project this connection was pinned to before a forced
	// re-pin is the displacement case: it keeps the ordinary refusal, provenance
	// and all, even when that project sits in a temp directory.
	prev := filepath.Join(link, "old-project")
	displaced := WorkspaceBoundaryError{
		Workspace:  "/w",
		Path:       filepath.Join(prev, "f.go"),
		Provenance: PinProvenance{Previous: prev, Forced: true},
	}
	if msg := displaced.Error(); strings.Contains(msg, "temporary directory") {
		t.Errorf("a displaced project in temp got the scratch advice:\n%s", msg)
	}

	// An unforced re-pin away from a temp directory displaced nothing: a later
	// scratch write there still gets the scratch advice (found in review).
	moved := WorkspaceBoundaryError{
		Workspace:  "/w",
		Path:       scratch,
		Provenance: PinProvenance{Previous: link},
	}
	if moved.scratchRoot() == "" {
		t.Errorf("an unforced earlier pin on the temp dir suppressed the scratch advice: %s", moved.Error())
	}

	// A write refused under a read-only root keeps that refusal's own advice
	// and classification even when the root sits in a temp directory.
	ro := WorkspaceBoundaryError{Workspace: "/w", Path: scratch, ReadOnlyRoot: link}
	if ro.scratchRoot() != "" || strings.Contains(ro.Error(), "temporary directory") {
		t.Errorf("a read-only-root refusal was treated as scratch space: %s", ro.Error())
	}

	// A TMPDIR of "/" must not make every path temporary.
	tempDirRoots = func() []string { return []string{"/"} }
	if got := tempDirOf("/Users/x/project/f.go"); got != "" {
		t.Errorf("with a root of /, tempDirOf = %q, want none", got)
	}
}
