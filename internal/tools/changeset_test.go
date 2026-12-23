package tools

// changeset_test.go — a change set keeps an agent's work off the disk until all of it can
// land. Each promise is checked with a control in which the opposite happens.

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/plumbkit/plumb/internal/history"
	"github.com/plumbkit/plumb/internal/lsp"
	"github.com/plumbkit/plumb/internal/lsp/protocol"
	"github.com/plumbkit/plumb/internal/paths"
	"github.com/plumbkit/plumb/internal/toolerror"
)

type agentKey struct{}

// csEnv is a Go module that agents, told apart by a context value, draft changes in.
type csEnv struct {
	root    string
	deps    WriteDeps
	history []history.Change
	events  []protocol.FileEvent
}

type eventLSP struct {
	lsp.Client
	env *csEnv
}

func (l eventLSP) DidChangeWatchedFiles(_ context.Context, p protocol.DidChangeWatchedFilesParams) error {
	l.env.events = append(l.env.events, p.Changes...)
	return nil
}

func newCSEnv(t *testing.T, files map[string]string) *csEnv {
	t.Helper()
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	base := map[string]string{
		// use and one take whatever a.F returns; far and one need it to be a number.
		"use/use.go": "package use\n\nimport \"example.com/m/a\"\n\nvar U = a.F()\n",
		"one/one.go": "package one\n\nimport \"example.com/m/a\"\n\nvar O = a.F() + 1\n",
		"far/far.go": "package far\n\nimport \"example.com/m/use\"\n\nvar V int = use.U\n",
	}
	for k, v := range files {
		base[k] = v
	}
	root, deps := gateModule(t, base)
	if err := os.Mkdir(filepath.Join(root, ".plumb"), 0o700); err != nil {
		t.Fatal(err)
	}
	e := &csEnv{root: root}
	reads := map[string]*ReadTracker{}
	deps.ReadsFor = func(ctx context.Context) *ReadTracker {
		id := agentOf(ctx)
		if reads[id] == nil {
			reads[id] = NewReadTracker()
		}
		return reads[id]
	}
	deps.Undo = NewUndoStore()
	deps.Client = eventLSP{env: e}
	deps.HistoryFn = func(_ context.Context, c history.Change) { e.history = append(e.history, c) }
	deps.SettingsFor = func(context.Context) WriteSettings {
		return WriteSettings{PostWriteDiagWindow: -1, HistoryEnabled: true, ShowWriteDiff: true}
	}
	deps.ChangeSetFor = func(ctx context.Context) ChangeSetCaller {
		id := agentOf(ctx)
		return ChangeSetCaller{Workspace: root, Owners: []string{id}, Name: "name-" + id}
	}
	e.deps = deps
	return e
}

func agentOf(ctx context.Context) string {
	id, _ := ctx.Value(agentKey{}).(string)
	return id
}

func (e *csEnv) path(rel string) string { return filepath.Join(e.root, rel) }

func (e *csEnv) callAs(t *testing.T, agent string, tool toolExec, args map[string]any) (string, error) {
	t.Helper()
	raw, err := json.Marshal(args)
	if err != nil {
		t.Fatal(err)
	}
	return tool.Execute(context.WithValue(t.Context(), agentKey{}, agent), raw)
}

func (e *csEnv) set(t *testing.T, action string, extra ...any) (string, error) {
	t.Helper()
	args := map[string]any{"action": action}
	for i := 0; i < len(extra); i += 2 {
		args[extra[i].(string)] = extra[i+1]
	}
	return e.callAs(t, "ann", NewChangeSet(e.deps), args)
}

func (e *csEnv) mustSet(t *testing.T, action string, extra ...any) string {
	t.Helper()
	out, err := e.set(t, action, extra...)
	if err != nil {
		t.Fatalf("change_set %s: %v", action, err)
	}
	return out
}

func (e *csEnv) edit(t *testing.T, rel, oldS, newS string) string {
	t.Helper()
	out, err := e.callAs(t, "ann", NewEditFile(e.deps), stageArgs(rel, oldS, newS))
	if err != nil {
		t.Fatalf("edit_file %s: %v", rel, err)
	}
	return out
}

func stageArgs(rel, oldS, newS string) map[string]any {
	return map[string]any{"file_path": rel, "dirty_ok": true, "edits": []map[string]any{{"old_string": oldS, "new_string": newS}}}
}

func (e *csEnv) create(t *testing.T, rel, content string) {
	t.Helper()
	if _, err := e.callAs(t, "ann", NewWriteFile(e.deps), map[string]any{"file_path": rel, "content": content, "dirty_ok": true}); err != nil {
		t.Fatalf("write_file %s: %v", rel, err)
	}
}

func (e *csEnv) read(t *testing.T, agent, rel string) string {
	t.Helper()
	reader := NewReadFile(nil).WithOutsideLabel(func(_ context.Context, p string) string {
		if PathWithinWorkspace(e.root, p) {
			return ""
		}
		return "OUTSIDE"
	}).WithReadsFor(e.deps.ReadsFor).WithWorkspace(e.deps.WorkspaceFn).WithChangeSets(e.deps.ChangeSetFor)
	out, err := e.callAs(t, agent, reader, map[string]any{"file_path": rel})
	if err != nil {
		t.Fatalf("read_file %s: %v", rel, err)
	}
	return out
}

// listing is every file under the workspace with its size, mtime and content.
func (e *csEnv) listing(t *testing.T) map[string]fileState {
	t.Helper()
	out := map[string]fileState{}
	err := filepath.WalkDir(e.root, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			out[p] = fileState{}
			return err
		}
		out[p] = stateOf(t, p)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func sameListing(a, b map[string]fileState) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if w, ok := b[k]; !ok || w != v {
			return false
		}
	}
	return true
}

func TestChangeSet_StagesThenLandsTogether(t *testing.T) {
	e := newCSEnv(t, nil)
	before := e.listing(t)
	e.mustSet(t, "begin")
	out := e.edit(t, "a/a.go", "return 1", "return two()")
	if first, _, _ := strings.Cut(out, "\n"); !strings.HasPrefix(first, "STAGED in change set cs-") || !strings.Contains(first, "not on disk") {
		t.Errorf("the first line must say the change is not on disk, got %q", first)
	}
	if strings.Contains(out, "changesets") {
		t.Errorf("the draft's own path leaked:\n%s", out)
	}
	e.create(t, "a/two.go", "package a\n\nfunc two() int { return 2 }\n")
	if _, err := e.callAs(t, "ann", NewTransactionApply(e.deps), map[string]any{"operations": []map[string]any{
		{"file_path": "a/b.go", "edits": []map[string]any{{"old_string": "var B = F()", "new_string": "var B = F() + two()"}}},
	}}); err != nil {
		t.Fatalf("transaction_apply: %v", err)
	}
	if !sameListing(before, e.listing(t)) {
		t.Fatal("staging changed the workspace")
	}
	if len(e.history) != 0 || len(e.events) != 0 {
		t.Errorf("staging must not be announced as a write: history %v, language server %v", e.history, e.events)
	}
	if got := e.read(t, "ann", "a/a.go"); !strings.Contains(got, "two()") || !strings.Contains(got, "your draft in change set cs-") || strings.Contains(got, "OUTSIDE") {
		t.Errorf("the owner must read the draft and be told so:\n%s", got)
	}
	if got := e.read(t, "bob", "a/a.go"); strings.Contains(got, "two()") || strings.Contains(got, "draft") {
		t.Errorf("a peer must read the disk:\n%s", got)
	}

	out = e.mustSet(t, "commit")
	assertContainsAll(t, out, []string{"verdict PASS", "3 importing packages", "committed: 3 files updated"})
	assertNoOverlayPath(t, out)
	for rel, want := range map[string]string{"a/a.go": "return two()", "a/two.go": "func two()", "a/b.go": "F() + two()"} {
		if !strings.Contains(readFileT(t, e.path(rel)), want) {
			t.Errorf("%s did not land", rel)
		}
	}
	if len(e.history) != 3 || e.history[0].Tool != "change_set" {
		t.Errorf("each landed file must be recorded once, by change_set: %+v", e.history)
	}
	created := slices.ContainsFunc(e.events, func(f protocol.FileEvent) bool {
		return strings.HasSuffix(f.URI, "two.go") && f.Type == protocol.FileCreated
	})
	if !created || len(e.events) != 3 {
		t.Errorf("the language server must hear of three files, one of them new: %+v", e.events)
	}

	// Control: with the set gone the same tool writes straight to disk.
	if out := e.edit(t, "a/a.go", "two()", "3"); strings.Contains(out, "STAGED") {
		t.Errorf("no set is open, yet: %s", out)
	}
	if !strings.Contains(readFileT(t, e.path("a/a.go")), "return 3") {
		t.Error("a write outside a set must reach the disk")
	}
}

func TestChangeSet_ACreatedFileCanBeUndone(t *testing.T) {
	e := newCSEnv(t, nil)
	e.mustSet(t, "begin")
	e.create(t, "new/deep/n.go", "package deep\n")
	e.mustSet(t, "commit")
	if _, err := e.callAs(t, "ann", NewUndoEdit(e.deps), map[string]any{"file_path": "new/deep/n.go"}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(e.path("new/deep/n.go")); !os.IsNotExist(err) {
		t.Errorf("undoing a creation must remove the file: %v", err)
	}
}

func TestChangeSet_CommitRefusesWhatDoesNotCompile(t *testing.T) {
	for name, tc := range map[string]struct {
		rel, oldS, newS string
		want            []string
	}{
		"in the changed package": {"a/a.go", "return 1", "return missing", []string{"a/a.go:3", "undefined: missing"}},
		"in a direct importer":   {"a/a.go", "func F() int { return 1 }", "func F() string { return \"\" }", []string{"one/one.go:5"}},
		"only in an indirect importer": {
			"a/a.go", "func F() int { return 1 }", "func F() float64 { return 1 }", []string{"1 new error ", "far/far.go:5"},
		},
		"in the package's tests": {"a/a.go", "func F() int { return 1 }\n", "func F() int { return G() }\nfunc G(...int) int { return 1 }\nfunc TestF() {}\n", []string{"TestF redeclared"}},
	} {
		t.Run(name, func(t *testing.T) {
			e := newCSEnv(t, nil)
			before := e.listing(t)
			e.mustSet(t, "begin")
			e.edit(t, tc.rel, tc.oldS, tc.newS)
			_, err := e.set(t, "commit")
			if err == nil {
				t.Fatal("a set that breaks the build landed")
			}
			assertContainsAll(t, err.Error(), append(tc.want, "verdict FAIL", "nothing was written", "stays open"))
			assertNoOverlayPath(t, err.Error())
			if !sameListing(before, e.listing(t)) {
				t.Error("a refused commit changed the workspace")
			}
			if out := e.mustSet(t, "check"); !strings.Contains(out, "verdict FAIL") {
				t.Errorf("check must agree with commit:\n%s", out)
			}
			// Control: force lands exactly that set.
			if out := e.mustSet(t, "commit", "force", true); !strings.Contains(out, "FORCED") {
				t.Errorf("a forced commit must say so:\n%s", out)
			}
			if !strings.Contains(readFileT(t, e.path(tc.rel)), tc.newS) {
				t.Error("a forced commit must land")
			}
		})
	}
}

func TestChangeSet_ErrorsAlreadyInTheTreeDoNotBlock(t *testing.T) {
	e := newCSEnv(t, map[string]string{"use/use.go": "package use\n\nimport \"example.com/m/a\"\n\nvar U string = a.F()\n"})
	e.mustSet(t, "begin")
	e.edit(t, "a/a.go", "return 1", "return 2")
	assertContainsAll(t, e.mustSet(t, "commit"), []string{"verdict PASS", "already in the tree"})
}

func TestChangeSet_CommitChecksAgainstTheTreeAsItIsNow(t *testing.T) {
	e := newCSEnv(t, map[string]string{"dep/dep.go": "package dep\n\nconst N = 1\n"})
	e.mustSet(t, "begin")
	e.create(t, "a/n.go", "package a\n\nimport \"example.com/m/dep\"\n\nvar N int = dep.N\n")
	assertContainsAll(t, e.mustSet(t, "check"), []string{"verdict PASS"})
	writeTestFile(t, e.path("dep/dep.go"), "package dep\n\nconst M = 1\n")
	if _, err := e.set(t, "commit"); err == nil || !strings.Contains(err.Error(), "undefined: dep.N") {
		t.Fatalf("a peer broke what the set relies on after the check, got %v", err)
	}
	// Control: with the peer's change undone the same set lands.
	writeTestFile(t, e.path("dep/dep.go"), "package dep\n\nconst N = 1\n")
	e.mustSet(t, "commit")
}

func TestChangeSet_UncertaintyIsNotAPass(t *testing.T) {
	e := newCSEnv(t, nil)
	e.mustSet(t, "begin")
	e.create(t, "other/x_plan9.go", "package other\n")
	_, err := e.set(t, "commit")
	if err == nil || !strings.Contains(err.Error(), "verdict UNKNOWN") {
		t.Fatalf("a file this host never compiles was not checked, got %v", err)
	}
	if _, err := os.Stat(e.path("other")); !os.IsNotExist(err) {
		t.Error("an unchecked set landed")
	}
	// Control: a file that is not Go is reported, and does not need a verdict.
	e.mustSet(t, "discard")
	e.mustSet(t, "begin")
	e.create(t, "README.md", "hello\n")
	assertContainsAll(t, e.mustSet(t, "commit"), []string{"verdict PASS", "nothing to compile"})
}

func TestChangeSet_AConflictRefusesTheWholeCommit(t *testing.T) {
	e := newCSEnv(t, nil)
	e.mustSet(t, "begin")
	e.edit(t, "a/a.go", "return 1", "return 2")
	e.edit(t, "a/b.go", "var B = F()", "var B = F() + 1")
	e.create(t, "a/c.go", "package a\n\nvar C = 1\n")
	writeTestFile(t, e.path("a/b.go"), "package a\n\n// peer\nvar B = F()\n")
	writeTestFile(t, e.path("a/c.go"), "package a\n\nvar C = 7\n")
	for _, force := range []bool{false, true} {
		_, err := e.set(t, "commit", "force", force)
		if err == nil {
			t.Fatalf("force=%v: a commit overwrote a peer's change", force)
		}
		assertContainsAll(t, err.Error(), []string{"a/b.go", "a/c.go", "2 files changed on disk", "nothing was written"})
		if strings.Contains(err.Error(), "a/a.go\n") {
			t.Errorf("a/a.go did not conflict: %v", err)
		}
		if c, ok := toolerror.Classify(err); !ok || c.Kind != toolerror.KindUnreadOrStale {
			t.Errorf("a conflict is a stale read, classified as %+v", c)
		}
	}
	if strings.Contains(readFileT(t, e.path("a/a.go")), "return 2") {
		t.Fatal("part of a conflicting set landed")
	}
	if out := e.mustSet(t, "status"); strings.Count(out, "CHANGED ON DISK") != 2 {
		t.Errorf("status must mark both conflicts:\n%s", out)
	}
	// The way out the refusal names: drop those drafts, keep the rest.
	if out := e.mustSet(t, "discard", "path", "a/b.go"); !strings.Contains(out, "+var B = F() + 1") {
		t.Errorf("a dropped draft must be shown, to be applied again:\n%s", out)
	}
	e.mustSet(t, "discard", "path", "a/c.go")
	e.mustSet(t, "commit")
	if !strings.Contains(readFileT(t, e.path("a/a.go")), "return 2") || !strings.Contains(readFileT(t, e.path("a/b.go")), "// peer") {
		t.Error("the rest must land beside the peer's change")
	}
}

func TestChangeSet_APeersWriteElsewhereIsNoConflict(t *testing.T) {
	e := newCSEnv(t, nil)
	e.mustSet(t, "begin")
	e.edit(t, "a/a.go", "return 1", "return 2")
	writeTestFile(t, e.path("cmd/m/main.go"), "package main\n\nfunc main() { println() }\n")
	e.mustSet(t, "commit")
}

func TestChangeSet_DiscardLeavesNothingBehind(t *testing.T) {
	e := newCSEnv(t, nil)
	before := e.listing(t)
	e.mustSet(t, "begin")
	e.edit(t, "a/a.go", "return 1", "return 2")
	e.mustSet(t, "discard")
	if !sameListing(before, e.listing(t)) {
		t.Error("discard changed the workspace")
	}
	if left := changeSetsIn(e.root); len(left) != 0 {
		t.Errorf("sets left: %v", left)
	}
	if got := e.read(t, "ann", "a/a.go"); !strings.Contains(got, "return 1") {
		t.Errorf("after discard the owner must read the disk:\n%s", got)
	}
	if _, err := e.set(t, "commit"); err == nil {
		t.Error("nothing is left to commit")
	}
}

// Version guards an agent took from the file must hold for its first staged edit, and
// guards taken from the draft for the later ones.
func TestChangeSet_VersionGuardsCarryOver(t *testing.T) {
	e := newCSEnv(t, nil)
	strict := e.deps.SettingsFor
	e.deps.SettingsFor = func(ctx context.Context) WriteSettings {
		s := strict(ctx)
		s.Strict = true
		return s
	}
	edit := func(oldS, newS, header string) error {
		args := stageArgs("a/a.go", oldS, newS)
		if header != "" {
			for _, field := range strings.Fields(header) {
				if v, ok := strings.CutPrefix(field, "mtime="); ok {
					args["expected_mtime"] = v
				}
			}
		}
		_, err := e.callAs(t, "ann", NewEditFile(e.deps), args)
		return err
	}
	// A copy made now must not pass for the older file.
	old := time.Now().Add(-time.Hour)
	if err := os.Chtimes(e.path("a/a.go"), old, old); err != nil {
		t.Fatal(err)
	}
	header := func(out string) string { h, _, _ := strings.Cut(out, "\n"); return h }

	e.mustSet(t, "begin")
	if err := edit("return 1", "return 2", ""); err == nil {
		t.Fatal("strict mode must refuse a staged edit of a file never read")
	}
	disk := header(e.read(t, "ann", "a/a.go"))
	if err := edit("return 1", "return 2", disk); err != nil {
		t.Fatalf("the version read from the file must hold for its draft: %v", err)
	}
	if err := edit("return 2", "return 3", disk); err == nil {
		t.Fatal("the file's version is not the draft's any more")
	} else if strings.Contains(err.Error(), "changesets") {
		t.Errorf("the draft's own path leaked: %v", err)
	}
	if err := edit("return 2", "return 3", header(e.read(t, "ann", "a/a.go"))); err != nil {
		t.Fatalf("the draft's version must hold: %v", err)
	}
}

func TestChangeSet_AFailedOrEmptyEditStagesNothing(t *testing.T) {
	e := newCSEnv(t, nil)
	e.mustSet(t, "begin")
	if _, err := e.callAs(t, "ann", NewEditFile(e.deps), stageArgs("a/a.go", "no such text", "x")); err == nil {
		t.Fatal("want an error")
	} else if strings.Contains(err.Error(), "changesets") || !strings.Contains(err.Error(), "a/a.go") {
		t.Errorf("the error must name the file, not its draft: %v", err)
	}
	if out := e.mustSet(t, "status"); !strings.Contains(out, "0 staged files") {
		t.Errorf("a failed edit left a draft:\n%s", out)
	}
	if _, err := e.callAs(t, "ann", NewTransactionApply(e.deps), map[string]any{"operations": []map[string]any{
		{"file_path": "a/b.go", "edits": []map[string]any{{"old_string": "var B = F()", "new_string": "var B = 2"}}},
		{"file_path": "a/a.go", "edits": []map[string]any{{"old_string": "nope", "new_string": "x"}}},
	}}); err == nil {
		t.Fatal("want an error")
	}
	if out := e.mustSet(t, "status"); !strings.Contains(out, "0 staged files") {
		t.Errorf("a failed transaction left drafts:\n%s", out)
	}
	e.edit(t, "a/a.go", "return 1", "return 2")
	if out := e.mustSet(t, "status"); !strings.Contains(out, "1 staged file") || !strings.Contains(out, "a/a.go") {
		t.Errorf("control: a good edit is staged:\n%s", out)
	}
}

func TestChangeSet_BeginRefusesWhereItCannotHelp(t *testing.T) {
	e := newCSEnv(t, nil)
	begin := func(who ChangeSetCaller) error {
		d := e.deps
		d.ChangeSetFor = func(context.Context) ChangeSetCaller { return who }
		_, err := e.callAs(t, "", NewChangeSet(d), map[string]any{"action": "begin"})
		return err
	}
	bare, noJournal := t.TempDir(), t.TempDir()
	if err := os.Mkdir(filepath.Join(bare, ".plumb"), 0o700); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(noJournal, "go.mod"), "module x\n")
	for want, who := range map[string]ChangeSetCaller{
		"no Go module":        {Workspace: bare, Owners: []string{"x"}},
		"no .plumb directory": {Workspace: noJournal, Owners: []string{"x"}},
		"no agent identity":   {Workspace: e.root},
		"no workspace":        {Owners: []string{"x"}},
	} {
		if err := begin(who); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("want a refusal naming %q, got %v", want, err)
		}
	}
	if err := begin(ChangeSetCaller{Workspace: e.root, Owners: []string{"x"}}); err != nil {
		t.Errorf("control: %v", err)
	}
}

// The set outlives everything held in memory: the only state is on disk.
func TestChangeSet_IsFoundAfterARestartByItsOwnerOnly(t *testing.T) {
	e := newCSEnv(t, nil)
	e.mustSet(t, "begin")
	e.edit(t, "a/a.go", "return 1", "return 2")
	as := func(ids ...string) string {
		draft, _, err := StagedCopy(ChangeSetCaller{Workspace: e.root, Owners: ids}, e.path("a/a.go"))
		if err != nil {
			t.Fatal(err)
		}
		return draft
	}
	if as("late-identity", "ann") == "" {
		t.Error("a set opened under an earlier identity of the same agent must be found")
	}
	if as("bob") != "" {
		t.Error("a peer was given another agent's draft")
	}
	if _, err := e.callAs(t, "bob", NewEditFile(e.deps), stageArgs("a/b.go", "var B = F()", "var B = 4")); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(readFileT(t, e.path("a/b.go")), "var B = 4") {
		t.Error("a peer without a set must write to disk")
	}
	out, err := e.callAs(t, "bob", NewChangeSet(e.deps), map[string]any{})
	if err != nil {
		t.Fatal(err)
	}
	assertContainsAll(t, out, []string{"no change set is open", "name-ann is drafting a/a.go"})
}

// A damaged set must stop the agent's writes, not send them to disk.
func TestChangeSet_ADamagedSetIsNotNoSet(t *testing.T) {
	e := newCSEnv(t, nil)
	e.mustSet(t, "begin")
	writeTestFile(t, filepath.Join(changeSetDir(e.root, "ann"), changeSetManifest), "{")
	before := e.listing(t)
	if _, err := e.callAs(t, "ann", NewEditFile(e.deps), stageArgs("a/a.go", "return 1", "return 2")); err == nil || !strings.Contains(err.Error(), "damaged") {
		t.Errorf("want the damage named, got %v", err)
	}
	if !sameListing(before, e.listing(t)) {
		t.Error("the write reached the disk")
	}
}

// A commit that fails half-way puts back every file it wrote and keeps the drafts.
func TestChangeSet_AFailedCommitRestoresAndKeepsTheSet(t *testing.T) {
	e := newCSEnv(t, nil)
	prepared := make([]txPrepared, 0, 2)
	for rel, existed := range map[string]bool{"a/a.go": true, "a/new.go": false} {
		p := txPrepared{path: e.path(rel), target: paths.Canonical(e.path(rel)), after: "package a // new\n", perm: 0o644, existed: existed}
		if existed {
			info, err := os.Stat(p.path)
			if err != nil {
				t.Fatal(err)
			}
			p.before, p.preMtime = readFileT(t, p.path), info.ModTime()
		}
		prepared = append(prepared, p)
	}
	before := e.listing(t)
	n := 0
	engine := &TransactionApply{deps: e.deps, tool: changeSetToolName, write: func(path string, data []byte, perm os.FileMode, pub beforeFilePublish) (writeResult, error) {
		if n++; n == 2 {
			return writeResult{}, errors.New("disk full")
		}
		return safeWriteStaged(path, data, perm, pub)
	}}
	for _, order := range [][]txPrepared{prepared, {prepared[1], prepared[0]}} {
		n = 0
		_, err := engine.land(t.Context(), order)
		if err == nil || !strings.HasPrefix(err.Error(), "change_set: ") {
			t.Fatalf("want change_set's own failure, got %v", err)
		}
		for path, was := range before {
			if strings.Contains(path, ".plumb") || was.content == "" {
				continue
			}
			if got := readFileT(t, path); got != was.content {
				t.Errorf("%s was not put back", path)
			}
		}
		if _, err := os.Stat(e.path("a/new.go")); !os.IsNotExist(err) {
			t.Errorf("a file the failed commit created is still there: %v", err)
		}
	}
	if !slices.ContainsFunc(e.events, func(f protocol.FileEvent) bool {
		return strings.HasSuffix(f.URI, "new.go") && f.Type == protocol.FileDeleted
	}) {
		t.Errorf("the language server must hear that the new file is gone: %+v", e.events)
	}
}

// After a crash between "all files written" and "set removed", commit again finishes.
func TestChangeSet_CommitAfterItLandedOnlyCleansUp(t *testing.T) {
	e := newCSEnv(t, nil)
	e.mustSet(t, "begin")
	e.edit(t, "a/a.go", "return 1", "return 2")
	e.edit(t, "a/b.go", "var B = F()", "var B = 5")
	writeTestFile(t, e.path("a/a.go"), "package a\n\nfunc F() int { return 2 }\n")
	out := e.mustSet(t, "commit")
	assertContainsAll(t, out, []string{"1 file was already on disk", "1 files updated"})
	if !strings.Contains(readFileT(t, e.path("a/b.go")), "var B = 5") {
		t.Error("the other file must land")
	}
}

func TestChangeSetEffects_CoverEveryTool(t *testing.T) {
	for _, name := range StateChangingToolNames() {
		if changeSetEffects[name] == 0 {
			t.Errorf("%s changes state, and changeSetEffects does not say what an open change set does to it", name)
		}
	}
	for name := range changeSetEffects {
		if !slices.Contains(StateChangingToolNames(), name) {
			t.Errorf("%s is no state-changing tool", name)
		}
	}
	for name := range historyRecorded {
		if changeSetEffects[name] == setUnaffected && !slices.Contains([]string{"change_set", "git_init", "write_memory", "delete_memory", "agent_config"}, name) {
			t.Errorf("%s writes project files and would write beside an open set", name)
		}
	}
}

func TestChangeSet_OtherWritersAreRefusedWhileOpen(t *testing.T) {
	e := newCSEnv(t, nil)
	who := func() ChangeSetCaller { return ChangeSetCaller{Workspace: e.root, Owners: []string{"ann"}} }
	if err := ChangeSetRefusal(who, "delete_file"); err != nil {
		t.Fatalf("control: no set is open: %v", err)
	}
	e.mustSet(t, "begin")
	if err := ChangeSetRefusal(who, "delete_file"); err == nil || !strings.Contains(err.Error(), "change_set commit") {
		t.Errorf("want a refusal with the way out, got %v", err)
	}
	for _, name := range []string{"edit_file", "run_task", "read_file"} {
		if err := ChangeSetRefusal(who, name); err != nil {
			t.Errorf("%s must still be allowed: %v", name, err)
		}
	}
	if err := ChangeSetRefusal(func() ChangeSetCaller { return ChangeSetCaller{Workspace: e.root, Owners: []string{"bob"}} }, "delete_file"); err != nil {
		t.Errorf("a peer has no set open: %v", err)
	}
	ctx := context.WithValue(t.Context(), agentKey{}, "ann")
	if err := e.deps.changeSetRefusesGit(ctx, "switch", tierWrite); err == nil {
		t.Error("git switch rewrites files under the drafts")
	}
	if err := errors.Join(e.deps.changeSetRefusesGit(ctx, "commit", tierWrite), e.deps.changeSetRefusesGit(ctx, "stash", tierRead)); err != nil {
		t.Errorf("git calls that leave the files alone must pass: %v", err)
	}
}

func TestChangeSetNote(t *testing.T) {
	e := newCSEnv(t, nil)
	who := func() ChangeSetCaller { return ChangeSetCaller{Workspace: e.root, Owners: []string{"ann"}} }
	e.mustSet(t, "begin")
	if n := ChangeSetNote(who, "run_task"); n != "" {
		t.Errorf("an empty set hides nothing: %q", n)
	}
	if n := ChangeSetNote(who, "session_start"); !strings.Contains(n, "is open") {
		t.Errorf("an agent starting again must learn of its open set: %q", n)
	}
	e.edit(t, "a/a.go", "return 1", "return 2")
	if n := ChangeSetNote(who, "run_task"); !strings.Contains(n, "1 staged file that is NOT in this result") {
		t.Errorf("a build that misses the draft must say so: %q", n)
	}
	if n := ChangeSetNote(who, "read_file"); n != "" {
		t.Errorf("read_file shows the draft itself: %q", n)
	}
}

func TestPruneChangeSets(t *testing.T) {
	e := newCSEnv(t, nil)
	e.mustSet(t, "begin")
	PruneChangeSets(time.Now().Add(changeSetMaxAge - time.Hour))
	if len(changeSetsIn(e.root)) != 1 {
		t.Fatal("a set in use was removed")
	}
	PruneChangeSets(time.Now().Add(changeSetMaxAge + time.Hour))
	if len(changeSetsIn(e.root)) != 0 {
		t.Error("an abandoned set was kept")
	}
	e.mustSet(t, "begin")
	if err := os.RemoveAll(e.root); err != nil {
		t.Fatal(err)
	}
	PruneChangeSets(time.Now())
	if len(changeSetsIn(e.root)) != 0 {
		t.Error("a set whose workspace is gone was kept")
	}
}
