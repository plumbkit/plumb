package tools

// overlay_gate_test.go — a Go change that does not compile is refused before it is
// written. The promise is about the disk, so every refusal is checked against the
// bytes and the mtime, and every refusal has a control that lands.

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/plumbkit/plumb/internal/lsp/protocol"
)

// gateModule is a small module with the gate switched on, and the deps that see it.
func gateModule(t *testing.T, files map[string]string) (root string, deps WriteDeps) {
	t.Helper()
	// The test's own checkout may sit under a go.work that knows nothing of this module.
	t.Setenv("GOWORK", "off")
	root = t.TempDir()
	base := map[string]string{
		"go.mod":        "module example.com/m\n\ngo 1.27\n",
		"a/a.go":        "package a\n\nfunc F() int { return 1 }\n",
		"a/b.go":        "package a\n\nvar B = F()\n",
		"a/a_test.go":   "package a\n\nimport \"testing\"\n\nfunc TestF(t *testing.T) { _ = F() }\n",
		"cmd/m/main.go": "package main\n\nfunc main() {}\n",
	}
	for name, content := range files {
		base[name] = content
	}
	for name, content := range base {
		writeTestFile(t, filepath.Join(root, name), content)
	}
	return root, WriteDeps{
		WorkspaceFn: func(context.Context) string { return root },
		SettingsFor: func(context.Context) WriteSettings {
			return WriteSettings{CompileGate: true, PostWriteDiagWindow: -1}
		},
	}
}

func writeTestFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

type toolExec interface {
	Execute(ctx context.Context, raw json.RawMessage) (string, error)
}

func execJSON(t *testing.T, tool toolExec, args map[string]any) (string, error) {
	t.Helper()
	raw, err := json.Marshal(args)
	if err != nil {
		t.Fatal(err)
	}
	return tool.Execute(t.Context(), raw)
}

// gatedEdit replaces oldS with newS in root/rel under fail_on_new_errors.
func gatedEdit(t *testing.T, deps WriteDeps, path, oldS, newS string) (string, error) {
	t.Helper()
	return execJSON(t, NewEditFile(deps), map[string]any{
		"file_path": path, "fail_on_new_errors": true, "dirty_ok": true,
		"edits": []map[string]any{{"old_string": oldS, "new_string": newS}},
	})
}

type fileState struct {
	content string
	mtime   time.Time
}

func stateOf(t *testing.T, path string) fileState {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return fileState{readFileT(t, path), info.ModTime()}
}

func readFileT(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestCompileGate_EditFile(t *testing.T) {
	const old = "return 1"
	tests := []struct {
		name  string
		files map[string]string
		path  string
		oldS  string
		newS  string
		// wantErr are parts of the refusal; none means the edit must land.
		wantErr []string
		wantOut []string
	}{
		{name: "a good edit lands", path: "a/a.go", oldS: old, newS: "return 2", wantOut: []string{"compile check: pass (go, 1 package"}},
		{name: "a type error is refused", path: "a/a.go", oldS: old, newS: "return nope", wantErr: []string{"nothing was written", "1 new error", "a/a.go:3:23: undefined: nope"}},
		{name: "a syntax error is refused", path: "a/a.go", oldS: old, newS: "return (", wantErr: []string{"nothing was written", "a/a.go:3:", "syntax error"}},
		{name: "a missing import is refused", path: "a/b.go", oldS: "var B", newS: "import _ \"nosuch.example/x\"\n\nvar B", wantErr: []string{"a/b.go:3:8: no required module provides package nosuch.example/x"}},
		{name: "a main package is checked too", path: "cmd/m/main.go", oldS: "{}", newS: "{ nope() }", wantErr: []string{"cmd/m/main.go:3:15: undefined: nope"}},
		{name: "a test file's type error is refused", path: "a/a_test.go", oldS: "_ = F()", newS: "F(1)", wantErr: []string{"a/a_test.go:5:", "too many arguments in call to F"}},
		{name: "a test file's good edit lands", path: "a/a_test.go", oldS: "_ = F()", newS: "_ = F() + 1", wantOut: []string{"compile check: pass"}},
		{
			name: "an error already there does not block", files: map[string]string{"a/a.go": "package a\n\nfunc F() int { return 1 }\n\nvar x = broken\n"},
			path: "a/a.go", oldS: old, newS: "return 2", wantOut: []string{"compile check: pass"},
		},
		{
			name: "a second error beside an old one blocks", files: map[string]string{"a/a.go": "package a\n\nfunc F() int { return 1 }\n\nvar x = broken\n"},
			path: "a/a.go", oldS: old, newS: "return nope", wantErr: []string{"1 new error", "undefined: nope"},
		},
		{
			name: "a second copy of an old error blocks", files: map[string]string{"a/a.go": "package a\n\nfunc F() int { return 1 }\n\nvar x = broken\n"},
			path: "a/a.go", oldS: old, newS: "return broken", wantErr: []string{"1 new error", "undefined: broken"},
		},
		{
			name: "a new error in another file is reported and does not block",
			path: "a/a.go", oldS: "func F() int { return 1 }", newS: "func F(n int) int { return n }",
			wantOut: []string{"compile check: pass", "1 error outside the files written, not blocking", "a/b.go:3:"},
		},
		{
			name: "repairing a syntax error is not refused for what it uncovers", files: map[string]string{"a/a.go": "package a\n\nfunc F() int { return 1 \n\nvar x = broken\n"},
			path: "a/a.go", oldS: "return 1 \n", newS: "return 1 }\n", wantOut: []string{"compile check: not made", "was not type-checked"},
		},
		{
			name: "a file this host does not compile", files: map[string]string{"a/other.go": "//go:build nosuchtag\n\npackage a\n\nvar O = 1\n"},
			path: "a/other.go", oldS: "= 1", newS: "= nope", wantOut: []string{"compile check: not made (other.go is not compiled on this host)"},
		},
		{
			name: "a broken dependency says nothing about the file", files: map[string]string{
				"dep/dep.go": "package dep\n\nvar D = broken\n",
				"use/use.go": "package use\n\nimport \"example.com/m/dep\"\n\nvar U = dep.D\n",
			},
			path: "use/use.go", oldS: "= dep.D", newS: "= dep.D + nope", wantOut: []string{"compile check: not made", "was not type-checked"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root, deps := gateModule(t, tt.files)
			path := filepath.Join(root, tt.path)
			before := stateOf(t, path)
			out, err := gatedEdit(t, deps, path, tt.oldS, tt.newS)
			if len(tt.wantErr) > 0 {
				if err == nil {
					t.Fatalf("the edit landed:\n%s", out)
				}
				if got := stateOf(t, path); got != before {
					t.Errorf("a refused edit touched the file: %+v, was %+v", got, before)
				}
				assertContainsAll(t, err.Error(), tt.wantErr)
				assertNoOverlayPath(t, err.Error())
				return
			}
			if err != nil {
				t.Fatalf("the edit was refused: %v", err)
			}
			if !strings.Contains(readFileT(t, path), tt.newS) {
				t.Error("the edit is not on disk")
			}
			assertContainsAll(t, out, tt.wantOut)
			assertNoOverlayPath(t, out)
		})
	}
}

func assertContainsAll(t *testing.T, got string, want []string) {
	t.Helper()
	for _, w := range want {
		if !strings.Contains(got, w) {
			t.Errorf("missing %q in:\n%s", w, got)
		}
	}
}

// assertNoOverlayPath: an answer names the files the caller knows, never plumb's staged
// copies, and the staged copies are gone when the call returns.
func assertNoOverlayPath(t *testing.T, got string) {
	t.Helper()
	if strings.Contains(got, goOverlayDirName+string(filepath.Separator)) {
		t.Errorf("the answer names a staged copy:\n%s", got)
	}
	left, _ := filepath.Glob(filepath.Join(os.Getenv("XDG_STATE_HOME"), "*", goOverlayDirName, "*"))
	if len(left) > 0 {
		t.Errorf("staged copies left behind: %v", left)
	}
}

func TestCompileGate_WriteFile(t *testing.T) {
	root, deps := gateModule(t, nil)
	write := func(rel, content string) (string, error) {
		return execJSON(t, NewWriteFile(deps), map[string]any{
			"file_path": filepath.Join(root, rel), "content": content, "fail_on_new_errors": true, "dirty_ok": true,
		})
	}
	// A new package in a new directory: nothing of it may appear on disk.
	if out, err := write("n/n.go", "package n\n\nvar N = nope\n"); err == nil {
		t.Fatalf("a new file that does not compile landed:\n%s", out)
	}
	if _, err := os.Stat(filepath.Join(root, "n")); !os.IsNotExist(err) {
		t.Errorf("a refused creation left its directory behind (stat: %v)", err)
	}
	out, err := write("n/n.go", "package n\n\nvar N = 1\n")
	if err != nil {
		t.Fatalf("a new file that compiles was refused: %v", err)
	}
	assertContainsAll(t, out, []string{"created", "compile check: pass"})

	before := stateOf(t, filepath.Join(root, "a/a.go"))
	if _, err := write("a/a.go", "package a\n\nfunc F() string { return 1 }\n"); err == nil {
		t.Error("an overwrite that does not compile landed")
	}
	if got := stateOf(t, filepath.Join(root, "a/a.go")); got != before {
		t.Error("a refused overwrite touched the file")
	}
}

func TestCompileGate_Transaction(t *testing.T) {
	root, deps := gateModule(t, nil)
	if err := os.MkdirAll(filepath.Join(root, ".plumb"), 0o755); err != nil {
		t.Fatal(err)
	}
	apply := func(newF, newB string) (string, error) {
		return execJSON(t, NewTransactionApply(deps), map[string]any{
			"fail_on_new_errors": true, "dirty_ok": true,
			"operations": []map[string]any{
				{"file_path": filepath.Join(root, "a/a.go"), "edits": []map[string]any{{"old_string": "func F() int { return 1 }", "new_string": newF}}},
				{"file_path": filepath.Join(root, "a/b.go"), "edits": []map[string]any{{"old_string": "F()", "new_string": newB}}},
			},
		})
	}
	a, b := stateOf(t, filepath.Join(root, "a/a.go")), stateOf(t, filepath.Join(root, "a/b.go"))
	if _, err := apply("func F(n int) int { return n }", "F(\"x\")"); err == nil {
		t.Fatal("a transaction that does not compile landed")
	}
	if stateOf(t, filepath.Join(root, "a/a.go")) != a || stateOf(t, filepath.Join(root, "a/b.go")) != b {
		t.Error("a refused transaction touched a file")
	}
	if _, err := os.Stat(filepath.Join(root, ".plumb", "tx-log")); !os.IsNotExist(err) {
		t.Errorf("a refused transaction opened a journal (stat: %v)", err)
	}
	// The two halves of one signature change only compile together. This is also the
	// journal's control.
	out, err := apply("func F(n int) int { return n }", "F(2)")
	if err != nil {
		t.Fatalf("a transaction that compiles was refused: %v", err)
	}
	assertContainsAll(t, out, []string{"2 files updated", "compile check: pass"})
	if _, err := os.Stat(filepath.Join(root, ".plumb", "tx-log")); err != nil {
		t.Errorf("control: the transaction that landed kept no journal: %v", err)
	}
}

// windowDiag records how long the post-write pass was willing to wait.
type windowDiag struct{ window time.Duration }

func (*windowDiag) Diagnostics(string) []protocol.Diagnostic { return nil }

func (d *windowDiag) WaitNextDiagnostics(ctx context.Context, _ string) ([]protocol.Diagnostic, error) {
	if dl, ok := ctx.Deadline(); ok {
		d.window = max(d.window, time.Until(dl))
	}
	return nil, context.DeadlineExceeded
}

func TestCompileGate_APassDoesNotWaitForTheLanguageServer(t *testing.T) {
	const good = "package a\n\nfunc F() int { return 2 }\n"
	calls := map[string]func(WriteDeps, string) (toolExec, map[string]any){
		"edit_file": func(d WriteDeps, path string) (toolExec, map[string]any) {
			return NewEditFile(d), map[string]any{"file_path": path, "edits": []map[string]any{{"old_string": "return 1", "new_string": "return 2"}}}
		},
		"write_file": func(d WriteDeps, path string) (toolExec, map[string]any) {
			return NewWriteFile(d), map[string]any{"file_path": path, "content": good}
		},
		"transaction_apply": func(d WriteDeps, path string) (toolExec, map[string]any) {
			return NewTransactionApply(d), map[string]any{"allow_nondurable": true, "operations": []map[string]any{
				{"file_path": path, "edits": []map[string]any{{"old_string": "return 1", "new_string": "return 2"}}},
			}}
		},
	}
	for name, call := range calls {
		for _, on := range []bool{true, false} {
			root, deps := gateModule(t, nil)
			diag := &windowDiag{}
			deps.Diag = diag
			deps.SettingsFor = func(context.Context) WriteSettings {
				return WriteSettings{CompileGate: on, PostWriteDiagWindow: 10 * time.Millisecond}
			}
			tool, args := call(deps, filepath.Join(root, "a/a.go"))
			args["fail_on_new_errors"], args["dirty_ok"] = true, true
			if _, err := execJSON(t, tool, args); err != nil {
				t.Fatalf("%s: %v", name, err)
			}
			if waitsLong := diag.window > time.Second; waitsLong == on {
				t.Errorf("%s, compile_gate = %v: the post-write pass was given %s", name, on, diag.window)
			}
		}
	}
}

// TestCompileGate_DoesNotApply: outside its scope the gate starts no go process and
// says nothing. PATH holds only a go that leaves a mark; the last case is the control.
func TestCompileGate_DoesNotApply(t *testing.T) {
	root, deps := gateModule(t, map[string]string{"notes.txt": "one\n"})
	loose := t.TempDir()
	writeTestFile(t, filepath.Join(loose, "x.go"), "package x\n\nvar X = 1\n")
	bin := t.TempDir()
	mark := filepath.Join(bin, "ran")
	if err := os.WriteFile(filepath.Join(bin, "go"), []byte("#!/bin/sh\n: > '"+mark+"'\nexit 3\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
	off := deps
	off.SettingsFor = func(context.Context) WriteSettings { return WriteSettings{} }
	noModule := deps
	noModule.WorkspaceFn = func(context.Context) string { return loose }
	gate := func(d WriteDeps, path string) (string, bool) {
		_ = os.Remove(mark)
		res, err := d.compileGate(t.Context(), "edit_file", []overlayFile{{path: path, content: []byte("package a\n")}})
		if err != nil || res.passed {
			t.Errorf("%s: passed=%v err=%v, want no verdict", path, res.passed, err)
		}
		_, statErr := os.Stat(mark)
		return res.note, statErr == nil
	}
	for name, c := range map[string]struct {
		deps WriteDeps
		path string
	}{
		"not Go":       {deps, filepath.Join(root, "notes.txt")},
		"switched off": {off, filepath.Join(root, "a/a.go")},
		"no module":    {noModule, filepath.Join(loose, "x.go")},
		"no workspace": {WriteDeps{}, filepath.Join(root, "a/a.go")},
	} {
		if note, ran := gate(c.deps, c.path); note != "" || ran {
			t.Errorf("%s: note=%q, go ran=%v; want neither", name, note, ran)
		}
	}
	note, ran := gate(deps, filepath.Join(root, "a/a.go"))
	if !ran || !strings.Contains(note, "not made (go list failed") {
		t.Errorf("control: note=%q, go ran=%v; want the failing go reported", note, ran)
	}
}

func TestCompileGate_AMutationRunLeavesNoVerdict(t *testing.T) {
	root, deps := gateModule(t, nil)
	check := func() compileGateResult {
		t.Helper()
		res, err := deps.compileGate(t.Context(), "edit_file", []overlayFile{{
			path: filepath.Join(root, "a/a.go"), content: []byte("package a\n\nfunc F() int { return 2 }\n"),
		}})
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	if res := check(); !res.passed {
		t.Fatalf("control: no run, and no verdict: %s", res.note)
	}
	release, err := mutationRun.acquire(t.Context(), mutationHolder{workspace: filepath.Join(root, "a")})
	if err != nil {
		t.Fatal(err)
	}
	res := check()
	release()
	if res.passed || !strings.Contains(res.note, "mutation_test run is changing files here") {
		t.Errorf("with a run in the module: passed=%v note=%q", res.passed, res.note)
	}
	release, err = mutationRun.acquire(t.Context(), mutationHolder{workspace: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	res = check()
	release()
	if !res.passed {
		t.Errorf("a run in an unrelated workspace took the verdict away: %s", res.note)
	}
}

// TestCompileGate_AWriteDuringTheCheckIsNotDiscarded: write_file replaces the whole
// file, so a change that lands while the compiler runs must stop it. The go on PATH
// makes that change, then runs the real one.
func TestCompileGate_AWriteDuringTheCheckIsNotDiscarded(t *testing.T) {
	root, deps := gateModule(t, nil)
	path := filepath.Join(root, "a/a.go")
	realGo := goOnPath(t)
	bin := t.TempDir()
	script := "#!/bin/sh\nprintf '// peer\\n' >> '" + path + "'\nexec '" + realGo + "' \"$@\"\n"
	if err := os.WriteFile(filepath.Join(bin, "go"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	args := map[string]any{"file_path": path, "content": "package a\n\nfunc F() int { return 2 }\n", "fail_on_new_errors": true, "dirty_ok": true}
	t.Run("peer writes", func(t *testing.T) {
		t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
		_, err := execJSON(t, NewWriteFile(deps), args)
		if err == nil || !strings.Contains(err.Error(), "changed on disk while its new content was being compiled") {
			t.Fatalf("err = %v, want the change reported", err)
		}
		if !strings.Contains(readFileT(t, path), "// peer") {
			t.Error("the peer's change was discarded")
		}
	})
	if _, err := execJSON(t, NewWriteFile(deps), args); err != nil {
		t.Errorf("control: with no peer the same write was refused: %v", err)
	}
}

func goOnPath(t *testing.T) string {
	t.Helper()
	for _, dir := range filepath.SplitList(os.Getenv("PATH")) {
		if p := filepath.Join(dir, "go"); filepath.IsAbs(p) {
			if info, err := os.Stat(p); err == nil && !info.IsDir() {
				return p
			}
		}
	}
	t.Fatal("no go on PATH")
	return ""
}

func TestNewGoErrors(t *testing.T) {
	e := func(path string, line int, msg string) goCompileError {
		return goCompileError{path: path, line: line, msg: msg}
	}
	before := []goCompileError{e("a", 1, "x"), e("a", 2, "y")}
	after := []goCompileError{e("a", 9, "x"), e("a", 12, "x"), e("b", 1, "y")}
	got := newGoErrors(before, after)
	want := []goCompileError{e("a", 12, "x"), e("b", 1, "y")}
	if len(got) != 2 || got[0] != want[0] || got[1] != want[1] {
		t.Errorf("got %v, want %v", got, want)
	}
}

func TestParseGoError_NamesTheRealFile(t *testing.T) {
	o := &goOverlay{dir: "/state/overlay/123", real: map[string]string{"/state/overlay/123/0/a.go": "/ws/a/a.go"}}
	for in, want := range map[string]goCompileError{
		"../state/overlay/123/0/a.go:3:2: boom":      {"/ws/a/a.go", 3, 2, "boom"},
		"/private/state/overlay/123/0/a.go:3: boom":  {"/ws/a/a.go", 3, 0, "boom"},
		"a/a.go:3:8: no required module provides it": {"/ws/a/a.go", 3, 8, "no required module provides it"},
	} {
		if got, ok := parseGoError(in, "/ws", o); !ok || got != want {
			t.Errorf("%q: got %+v (%v), want %+v", in, got, ok, want)
		}
	}
	if _, ok := parseGoError("# example.com/m/a", "/ws", o); ok {
		t.Error("a package header was read as an error")
	}
}

// TestCompileGate_AMutationRunThatCameAndWentLeavesNoVerdict: a run that starts after
// the check began and ends before it does is no longer held at the end, and may still
// have had a mutant on disk while the compiler read the tree. The go on PATH pauses
// until the test has let such a run come and go.
func TestCompileGate_AMutationRunThatCameAndWentLeavesNoVerdict(t *testing.T) {
	root, deps := gateModule(t, nil)
	during := duringGoRun(t)
	check := func(meanwhile func()) (res compileGateResult) {
		t.Helper()
		during(meanwhile, func() {
			var err error
			res, err = deps.compileGate(t.Context(), "edit_file", []overlayFile{{
				path: filepath.Join(root, "a/a.go"), content: []byte("package a\n\nfunc F() int { return 2 }\n"),
			}})
			if err != nil {
				t.Fatal(err)
			}
		})
		return res
	}
	if res := check(func() {}); !res.passed {
		t.Fatalf("control: no run, and no verdict: %s", res.note)
	}
	res := check(func() {
		release, err := mutationRun.acquire(context.Background(), mutationHolder{workspace: root})
		if err != nil {
			t.Error(err)
			return
		}
		release()
	})
	if res.passed || !strings.Contains(res.note, "changed files here meanwhile") {
		t.Errorf("passed=%v note=%q, want no verdict", res.passed, res.note)
	}
}

// duringGoRun puts a go on PATH that waits, and returns a runner: it runs check, and runs
// meanwhile while the first go command of check is waiting.
func duringGoRun(t *testing.T) func(meanwhile, check func()) {
	t.Helper()
	bin := t.TempDir()
	started, resume := filepath.Join(bin, "started"), filepath.Join(bin, "resume")
	script := "#!/bin/sh\n: > '" + started + "'\nwhile [ ! -e '" + resume + "' ]; do sleep 0.01; done\nexec '" + goOnPath(t) + "' \"$@\"\n"
	if err := os.WriteFile(filepath.Join(bin, "go"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	return func(meanwhile, check func()) {
		_ = os.Remove(started)
		_ = os.Remove(resume)
		done := make(chan struct{})
		go func() {
			defer close(done)
			for t.Context().Err() == nil {
				if _, err := os.Stat(started); err == nil {
					meanwhile()
					_ = os.WriteFile(resume, nil, 0o600)
					return
				}
				time.Sleep(time.Millisecond)
			}
		}()
		check()
		<-done
	}
}

// A daemon killed during a check leaves its overlay: the project's source in a directory
// nobody looks at. One in use stays.
func TestPruneGoOverlays(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	PruneGoOverlays(time.Now()) // nothing there yet
	o, err := newGoOverlay([]overlayFile{{path: "/w/a.go", content: []byte("package a\n")}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(o.Close)
	PruneGoOverlays(time.Now().Add(goOverlayMaxAge - time.Minute))
	if _, err := os.Stat(o.json); err != nil {
		t.Errorf("an overlay in use was removed: %v", err)
	}
	PruneGoOverlays(time.Now().Add(goOverlayMaxAge + time.Minute))
	if _, err := os.Stat(o.dir); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("an abandoned overlay was kept: %v", err)
	}
}

// The project's .git/config can name a program for git to run. The compile check must not
// start git there: for a main package the go command does, unless it is told not to.
func TestCompileGo_RunsNoGitInTheProject(t *testing.T) {
	root := initGitRepo(t)
	t.Setenv("GOWORK", "off")
	ran := filepath.Join(t.TempDir(), "ran")
	script := filepath.Join(t.TempDir(), "monitor")
	if err := errors.Join(
		os.WriteFile(script, []byte("#!/bin/sh\necho x >> '"+ran+"'\n"), 0o700), //nolint:gosec // G306: a script has to be executable
		os.WriteFile(filepath.Join(root, "go.mod"), []byte("module example.com/m\n\ngo 1.27\n"), 0o600),
		os.WriteFile(filepath.Join(root, "main.go"), []byte("package main\n\nfunc main() {}\n"), 0o600),
	); err != nil {
		t.Fatal(err)
	}
	gitExec(t, root, "config", "core.fsmonitor", script)
	gitExec(t, root, "status")
	if _, err := os.Stat(ran); err != nil {
		t.Fatalf("git does not run the script, so this test proves nothing: %v", err)
	}
	if err := os.Remove(ran); err != nil {
		t.Fatal(err)
	}
	res, err := compileGo(t.Context(), root, []string{root}, true, nil, time.Minute)
	if err != nil || len(res.pkgs) == 0 || res.pkgs[0].Export == "" {
		t.Fatalf("the package was not compiled: %+v, %v", res, err)
	}
	if _, err := os.Stat(ran); err == nil {
		t.Error("the compile check ran the program the project's .git/config names")
	}
}
