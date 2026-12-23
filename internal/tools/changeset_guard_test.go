package tools

// changeset_guard_test.go — a draft is no way around a guard that a direct write meets.

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestChangeSet_AnUncommittedFileNeedsDirtyOK(t *testing.T) {
	e := newCSEnv(t, nil)
	block := e.deps.SettingsFor
	e.deps.SettingsFor = func(ctx context.Context) WriteSettings {
		s := block(ctx)
		s.BlockDirty = true
		return s
	}
	for _, args := range [][]string{
		{"init"},
		{"config", "user.email", "test@plumb.test"},
		{"config", "user.name", "Plumb Test"},
		{"add", "a"},
		{"commit", "-m", "a"},
	} {
		gitExec(t, e.root, args...)
	}
	writeTestFile(t, e.path("a/a.go"), "package a\n\nfunc F() int { return 7 }\n") // somebody's unsaved work
	e.mustSet(t, "begin")
	args := stageArgs("a/a.go", "return 7", "return 8")
	args["dirty_ok"] = false
	if _, err := e.callAs(t, "ann", NewEditFile(e.deps), args); err == nil || !strings.Contains(err.Error(), "uncommitted") {
		t.Fatalf("staging over uncommitted work must be refused, got %v", err)
	}
	args["dirty_ok"] = true
	if _, err := e.callAs(t, "ann", NewEditFile(e.deps), args); err != nil {
		t.Fatalf("control: %v", err)
	}
	args = stageArgs("a/b.go", "var B = F()", "var B = 1")
	args["dirty_ok"] = false
	if _, err := e.callAs(t, "ann", NewEditFile(e.deps), args); err != nil {
		t.Fatalf("control: a clean file: %v", err)
	}
}

func TestChangeSet_OnlyTakesFilesOfItsWorkspace(t *testing.T) {
	e := newCSEnv(t, nil)
	outside := filepath.Join(t.TempDir(), "o.go")
	writeTestFile(t, outside, "package o\n")
	e.mustSet(t, "begin")
	if _, err := e.callAs(t, "ann", NewEditFile(e.deps), stageArgs(outside, "package o", "package p")); err == nil || !strings.Contains(err.Error(), "outside") {
		t.Errorf("want a refusal, got %v", err)
	}
	if got := readFileT(t, outside); got != "package o\n" {
		t.Errorf("the refused write reached the disk: %q", got)
	}
}

func TestChangeSet_CommitAsksTheBoundaryAgain(t *testing.T) {
	e := newCSEnv(t, nil)
	e.mustSet(t, "begin")
	e.edit(t, "a/a.go", "return 1", "return 2")
	e.deps.Boundary = func(context.Context, string) error { return errors.New("no longer allowed") }
	if _, err := e.set(t, "commit"); err == nil || !strings.Contains(err.Error(), "no longer allowed") {
		t.Errorf("want the boundary's refusal, got %v", err)
	}
	if !strings.Contains(readFileT(t, e.path("a/a.go")), "return 1") {
		t.Error("the set landed")
	}
}

// What a failed call copied in would otherwise be taken for the file by a later one.
func TestChangeSet_AFailedCallLeavesNoCopies(t *testing.T) {
	e := newCSEnv(t, nil)
	e.mustSet(t, "begin")
	copies := func() (n int) {
		err := filepath.WalkDir(filepath.Join(changeSetDir(e.root, "ann"), "draft"), func(_ string, d fs.DirEntry, err error) error {
			if err == nil && !d.IsDir() {
				n++
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		return n
	}
	if _, err := e.callAs(t, "ann", NewEditFile(e.deps), stageArgs("a/a.go", "no such text", "x")); err == nil {
		t.Fatal("want an error")
	}
	if n := copies(); n != 0 {
		t.Errorf("%d copies left", n)
	}
	e.edit(t, "a/a.go", "return 1", "return 2")
	if n := copies(); n != 1 {
		t.Errorf("control: %d copies of one staged file", n)
	}
}

func TestChangeSet_AModuleChangeChecksEveryPackage(t *testing.T) {
	e := newCSEnv(t, map[string]string{"gen/gen.go": "package gen\n\nfunc Id[T any](v T) T { return v }\n"})
	e.mustSet(t, "begin")
	e.edit(t, "go.mod", "go 1.27", "go 1.17")
	if _, err := e.set(t, "commit"); err == nil || !strings.Contains(err.Error(), "gen/gen.go:3") {
		t.Errorf("an older language version breaks a package the set does not touch, got %v", err)
	}
}

func TestChangeSet_AMutationRunLeavesNoVerdict(t *testing.T) {
	e := newCSEnv(t, nil)
	e.mustSet(t, "begin")
	e.edit(t, "a/a.go", "return 1", "return 2")
	hold := func() (release func()) {
		release, err := mutationRun.acquire(context.Background(), mutationHolder{workspace: e.root})
		if err != nil {
			t.Error(err)
			return func() {}
		}
		return release
	}
	release := hold()
	if out := e.mustSet(t, "check"); !strings.Contains(out, "verdict UNKNOWN") {
		t.Errorf("a tree under mutation proves nothing:\n%s", out)
	}
	release()
	during := duringGoRun(t)
	for want, meanwhile := range map[string]func(){
		"verdict UNKNOWN": func() { hold()() }, // came and went while the compiler read the tree
		"verdict PASS":    func() {},
	} {
		during(meanwhile, func() {
			if out := e.mustSet(t, "check"); !strings.Contains(out, want) {
				t.Errorf("want %s:\n%s", want, out)
			}
		})
	}
}

// A version the agent got from elsewhere than read_file is checked by its time alone.
func TestChangeSet_AFilesOwnTimeHoldsForItsDraft(t *testing.T) {
	e := newCSEnv(t, nil)
	old := time.Now().Add(-time.Hour)
	if err := os.Chtimes(e.path("a/a.go"), old, old); err != nil {
		t.Fatal(err)
	}
	e.mustSet(t, "begin")
	args := stageArgs("a/a.go", "return 1", "return 2")
	args["expected_mtime"] = time.Now().Format(time.RFC3339Nano)
	if _, err := e.callAs(t, "ann", NewEditFile(e.deps), args); err == nil {
		t.Fatal("control: a wrong time must be refused")
	}
	args["expected_mtime"] = stateOf(t, e.path("a/a.go")).mtime.Format(time.RFC3339Nano)
	if _, err := e.callAs(t, "ann", NewEditFile(e.deps), args); err != nil {
		t.Errorf("the file's own time must hold: %v", err)
	}
}
