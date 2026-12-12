package tools

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/plumbkit/plumb/internal/memory"
)

// namesRepo has declarations, a flag registration, a makefile and a reference to
// a library name that no file declares.
func namesRepo(t *testing.T) *auditFixture {
	t.Helper()
	f := newGitFixture(t)
	f.write("src/decl.go", `package src

type Server struct{}

func (s *Server) Start() {}

func Used() {}

const (
	ModeA = 1
	ModeB = 2
)

var (
	Counter int
)
`)
	f.write("src/ref.go", "package src\n\nfunc caller() { lib.LibCall() }\n")
	f.write("cmd/root.go", "package cmd\n\nfunc init() {\n\trootCmd.Flags().StringVar(&w, \"workspace\", \"\", \"workspace path\")\n}\n")
	f.write("Makefile", ".PHONY: build\nbuild:\n\techo build\n\nVAR := 1\n")
	f.write("scripts/run.sh", "#!/bin/sh\nexec tool --scripted-flag\n")
	f.write("docs/guide.md", "Pass `--docs-only-flag` to it.\n")
	f.commit("2026-01-10T12:00:00Z", "add")
	return f
}

func TestMemoryAudit_SymbolFlagAndMakeChecks(t *testing.T) {
	f := namesRepo(t)
	f.memory("names", "project", "2026-02-01T00:00:00Z", strings.Join([]string{
		"Symbols: `Used` `Server.Start` `ModeB` `Counter` `Missing` `LibCall` `src/decl.go#Used` `src/ref.go#Used`.",
		"Flags: `plumb stats --workspace` `plumb stats --gone-flag` `plumb x --scripted-flag` `plumb x --docs-only-flag`, and --prose-flag.",
		"Targets: `make build` and `make nope`.",
	}, "\n"))
	e := entryOf(t, f.audit(), "names")

	tests := []struct {
		kind  memory.AnchorKind
		ref   string
		file  string // for a symbol tied to a file, the anchor is found by this ref only once
		state memory.AnchorState
		path  string
	}{
		{memory.AnchorSymbol, "Used", "", memory.StateResolved, "src/decl.go"},
		{memory.AnchorSymbol, "Server.Start", "", memory.StateResolved, "src/decl.go"},
		{memory.AnchorSymbol, "ModeB", "", memory.StateResolved, "src/decl.go"},
		{memory.AnchorSymbol, "Counter", "", memory.StateResolved, "src/decl.go"},
		{memory.AnchorSymbol, "Missing", "", memory.StateUnresolved, ""},
		{memory.AnchorSymbol, "LibCall", "", memory.StateUndetermined, ""},
		{memory.AnchorFlag, "--workspace", "", memory.StateResolved, ""},
		{memory.AnchorFlag, "--gone-flag", "", memory.StateUnresolved, ""},
		{memory.AnchorFlag, "--scripted-flag", "", memory.StateResolved, ""},
		{memory.AnchorFlag, "--docs-only-flag", "", memory.StateUnresolved, ""},
		{memory.AnchorFlag, "--prose-flag", "", memory.StateUndetermined, ""},
		{memory.AnchorMake, "build", "", memory.StateResolved, ""},
		{memory.AnchorMake, "nope", "", memory.StateUnresolved, ""},
	}
	for _, tc := range tests {
		a := anchorOf(t, e, tc.kind, tc.ref)
		if a.State != tc.state || a.Path != tc.path {
			t.Errorf("%s %s: state %s path %q; want %s %q (%s)", tc.kind, tc.ref, a.State, a.Path, tc.state, tc.path, a.Note)
		}
	}
	// The same name tied to a file it is declared in, and to one it is not.
	var inDecl, inRef memory.AnchorResult
	for _, a := range e.Anchors {
		if a.Kind == memory.AnchorSymbol && a.Ref == "Used" && a.Path == "src/decl.go" {
			inDecl = a
		}
		if a.Kind == memory.AnchorSymbol && a.Ref == "Used" && a.State == memory.StateUnresolved {
			inRef = a
		}
	}
	if inDecl.State != memory.StateResolved || inRef.State != memory.StateUnresolved || !strings.Contains(inRef.Note, "not declared in src/ref.go") {
		t.Errorf("path#Symbol must check that file only: declared-in %+v, not-declared-in %+v", inDecl, inRef)
	}
	if e.Verdict != memory.VerdictUnresolved {
		t.Errorf("a memory naming things that are gone is unresolved, got %s (%s)", e.Verdict, e.Reason)
	}
	if a := anchorOf(t, e, memory.AnchorSymbol, "Missing"); !strings.Contains(a.Note, "approximate, Go declarations") {
		t.Errorf("symbol checks are labelled approximate: %q", a.Note)
	}
}

func TestMemoryAudit_SymbolsAloneCannotMakeAMemoryOK(t *testing.T) {
	f := namesRepo(t)
	f.memory("symbols-only", "project", "2026-02-01T00:00:00Z", "`Used` and `Server.Start` do it")
	f.memory("with-file", "project", "2026-02-01T00:00:00Z", "`Used` in `src/decl.go`")
	rep := f.audit()
	if e := entryOf(t, rep, "symbols-only"); e.Verdict != memory.VerdictUndetermined || !strings.Contains(e.Reason, "no file or directory anchor") {
		t.Errorf("names checked by name only cannot show a memory is current: %s (%s)", e.Verdict, e.Reason)
	}
	if e := entryOf(t, rep, "with-file"); e.Verdict != memory.VerdictOK {
		t.Errorf("control: with a file that did not change it is ok: %s (%s)", e.Verdict, e.Reason)
	}
	if e := entryOf(t, rep, "symbols-only"); !limitMentions(rep, "approximate, Go declarations") || e.Role != memory.RoleSubject {
		t.Errorf("limits %v", rep.Limits)
	}
}

func TestMemoryAudit_NoGoFilesLeavesSymbolsUndetermined(t *testing.T) {
	f := newGitFixture(t)
	f.write("notes/readme.txt", "x\n")
	f.write("lib/mod.py", "def thing(): pass\n")
	f.commit("2026-01-10T12:00:00Z", "add")
	f.memory("py", "project", "2026-02-01T00:00:00Z", "`Thing` lives in `lib/mod.py`")
	a := anchorOf(t, entryOf(t, f.audit(), "py"), memory.AnchorSymbol, "Thing")
	if a.State != memory.StateUndetermined || !strings.Contains(a.Note, "no Go files") {
		t.Errorf("with no Go files the screen cannot judge a symbol: %+v", a)
	}
}

func TestMemoryAudit_PathResolution(t *testing.T) {
	f := newGitFixture(t)
	f.write("README.md", "root\n")
	f.write("pkg/README.md", "pkg\n")
	f.write("a/store.go", "package a\n")
	f.write("b/store.go", "package b\n")
	f.write("deep/inner/only.go", "package inner\n")
	f.write("build/out.txt", "ignored\n")
	if err := os.WriteFile(filepath.Join(f.root, ".gitignore"), []byte("build/\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	f.commit("2026-01-10T12:00:00Z", "add")
	f.memory("paths", "project", "2026-02-01T00:00:00Z", strings.Join([]string{
		"`README.md` `pkg/README.md` `store.go` `a/store.go` `inner/only.go` `inner/` `deep/inner/` `owner/repo` `missing/dir/` `build/`",
		"[sibling](other.md) and `other.md`.",
	}, "\n"))
	f.memory("other", "project", "2026-02-01T00:00:00Z", "`README.md`")
	rep := f.audit()
	e := entryOf(t, rep, "paths")

	tests := []struct {
		kind  memory.AnchorKind
		ref   string
		state memory.AnchorState
		path  string
	}{
		{memory.AnchorFile, "README.md", memory.StateUnchanged, "README.md"},
		{memory.AnchorFile, "pkg/README.md", memory.StateUnchanged, "pkg/README.md"},
		{memory.AnchorFile, "store.go", memory.StateAmbiguous, ""},
		{memory.AnchorFile, "a/store.go", memory.StateUnchanged, "a/store.go"},
		{memory.AnchorFile, "inner/only.go", memory.StateUnchanged, "deep/inner/only.go"},
		{memory.AnchorDir, "inner", memory.StateUnchanged, "deep/inner"},
		{memory.AnchorDir, "deep/inner", memory.StateUnchanged, "deep/inner"},
		{memory.AnchorFile, "owner/repo", memory.StateUndetermined, ""},
		{memory.AnchorFile, "missing/dir", memory.StateUnresolved, ""},
		{memory.AnchorFile, "build", memory.StateUndetermined, ""},
	}
	for _, tc := range tests {
		a := anchorOf(t, e, tc.kind, tc.ref)
		if a.State != tc.state || a.Path != tc.path {
			t.Errorf("%s %s: state %s path %q; want %s %q (%s)", tc.kind, tc.ref, a.State, a.Path, tc.state, tc.path, a.Note)
		}
	}
	if a := anchorOf(t, e, memory.AnchorFile, "build"); !strings.Contains(a.Note, "does not track") {
		t.Errorf("an existing but untracked path has no history, which is not the same as gone: %q", a.Note)
	}
	for _, a := range e.Anchors {
		if a.Ref == "other.md" {
			t.Errorf("a link to a sibling memory is a memory, not a code anchor: %+v", a)
		}
	}
	if !limitMentions(rep, "may be words") {
		t.Errorf("weak tokens that matched nothing must be named in the limits: %v", rep.Limits)
	}
	if e.Verdict != memory.VerdictUnresolved {
		t.Errorf("one ambiguous basename and one missing directory: unresolved outranks ambiguous, got %s (%s)", e.Verdict, e.Reason)
	}
}

// countingRunner counts the git commands of a run by subcommand and shape.
type countingRunner struct {
	mu    sync.Mutex
	calls []string
}

func (c *countingRunner) run(ctx context.Context, dir string, args ...string) ([]byte, error) {
	c.mu.Lock()
	c.calls = append(c.calls, strings.Join(args, " "))
	c.mu.Unlock()
	return runAuditGit(ctx, dir, args...)
}

func (c *countingRunner) count(sub, flag string) int {
	n := 0
	for _, call := range c.calls {
		if strings.HasPrefix(call, sub+" ") && strings.Contains(call, flag) {
			n++
		}
	}
	return n
}

func TestMemoryAudit_OneHistoryPassForAllMemories(t *testing.T) {
	f := changedRepo(t)
	for _, n := range []string{"m1", "m2", "m3", "m4", "m5", "m6"} {
		f.memory(n, "project", "2026-02-01T00:00:00Z", "`src/app.go` and `src/other.go` and `src/`")
	}
	f.rawMemory("undated-1", "---\nname: u1\n---\n`src/app.go`\n")
	f.rawMemory("undated-2", "---\nname: u2\n---\n`src/app.go`\n")
	f.commitMemories("2026-04-10T12:00:00Z", "add undated")

	var counter countingRunner
	rep, err := runMemoryAudit(context.Background(), f.request(), counter.run)
	if err != nil {
		t.Fatal(err)
	}
	if got := counter.count("log", "--name-only") - counter.count("log", "--diff-filter=A"); got != 1 {
		t.Errorf("one `git log --name-only` pass must serve every memory, saw %d: %v", got, counter.calls)
	}
	if got := counter.count("log", "--diff-filter=A"); got != 1 {
		t.Errorf("one first-commit pass must serve every undated memory, saw %d: %v", got, counter.calls)
	}
	// And the single pass sees everything: every memory counts both later commits.
	for _, n := range []string{"m1", "m6"} {
		if a := anchorOf(t, entryOf(t, rep, n), memory.AnchorFile, "src/app.go"); a.Commits != 2 {
			t.Errorf("%s: the single pass must count both later commits, got %d", n, a.Commits)
		}
	}
	// Undated memories take the first commit that added them as their baseline (after the changes).
	if a := anchorOf(t, entryOf(t, rep, "undated-1"), memory.AnchorFile, "src/app.go"); a.State != memory.StateUnchanged {
		t.Errorf("undated-1 was added after every change: %+v", a)
	}
}

func TestMemoryAudit_NoHistoryPassWhenNothingAsksForIt(t *testing.T) {
	f := changedRepo(t)
	f.memory("prose-only", "project", "2026-02-01T00:00:00Z", "nothing code-like here")
	var counter countingRunner
	rep, err := runMemoryAudit(context.Background(), f.request(), counter.run)
	if err != nil {
		t.Fatal(err)
	}
	if n := counter.count("log", ""); n != 0 {
		t.Errorf("no anchor, no history read: %v", counter.calls)
	}
	if e := entryOf(t, rep, "prose-only"); e.Verdict != memory.VerdictUndetermined || e.Reason != "no anchors found in the text" {
		t.Errorf("%s (%s)", e.Verdict, e.Reason)
	}
}
