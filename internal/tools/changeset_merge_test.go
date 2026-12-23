package tools

// changeset_merge_test.go — a commit keeps a peer's change to a staged file, or refuses.
// It never overwrites one, and never combines two changes to one function.

import (
	"context"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/plumbkit/plumb/internal/toolerror"
)

// peerEdit changes the file on disk as an agent without a set would.
func (h *holdEnv) peerEdit(t *testing.T, oldS, newS string) {
	t.Helper()
	src := h.disk(t, "h/h.go")
	if strings.Count(src, oldS) != 1 {
		t.Fatalf("%q is not once in the file:\n%s", oldS, src)
	}
	writeTestFile(t, h.path("h/h.go"), strings.Replace(src, oldS, newS, 1))
}

// sources is listing without plumb's own directory, where the index is kept.
func (h *holdEnv) sources(t *testing.T) map[string]fileState {
	t.Helper()
	all := h.listing(t)
	maps.DeleteFunc(all, func(p string, _ fileState) bool { return PathWithinWorkspace(h.path(".plumb"), p) })
	return all
}

const bothChanged = `package a

import "strings"

func Held(s string) string {
	return strings.ToTitle(s)
}

func Free(s string) string {
	return strings.TrimSpace(s)
}
`

func TestChangeSetMerge_KeepsBothChanges(t *testing.T) {
	h := newHoldEnv(t)
	h.edit(t, "a/a.go", "return 1", "return 2")
	h.peerEdit(t, "ToLower", "TrimSpace")
	if out := h.mustSet(t, "status"); !strings.Contains(out, "check and commit combine the two changes") {
		t.Errorf("status must say what commit will do:\n%s", out)
	}
	out := h.mustSet(t, "commit")
	assertContainsAll(t, out, []string{"verdict PASS", "combined with what changed on disk since you staged them: h/h.go (Free)", "Read a file again"})
	if got := h.disk(t, "h/h.go"); got != bothChanged {
		t.Errorf("want both changes, got:\n%s", got)
	}
	if !strings.Contains(h.disk(t, "a/a.go"), "return 2") {
		t.Error("the other file of the set must land too")
	}
	// History and undo describe this agent's change alone.
	last := h.history[len(h.history)-2:]
	for _, c := range last {
		if c.Path == h.path("h/h.go") && (!strings.Contains(string(c.Before.Content), "TrimSpace") || !strings.Contains(string(c.After.Content), "ToTitle")) {
			t.Errorf("the recorded change must start from the peer's version: %q", c.Before.Content)
		}
	}
	if _, err := h.callAs(t, "ann", NewUndoEdit(h.deps), map[string]any{"file_path": "h/h.go"}); err != nil {
		t.Fatal(err)
	}
	if got := h.disk(t, "h/h.go"); got != strings.Replace(heldSrc, "ToLower", "TrimSpace", 1) {
		t.Errorf("undo must leave the peer's change:\n%s", got)
	}
}

// ann has never seen the peer's lines, so nothing may treat the file as read: not the
// combined draft, and not the file it lands as, whichever call combined the two.
func TestChangeSetMerge_IsNoReadOfThePeersLines(t *testing.T) {
	for _, tc := range []struct {
		name                       string
		peer, check, read, onDraft bool
		edit                       bool // ann edits a line of her own after the check
		refused                    bool
	}{
		{name: "nothing combined"},
		{name: "combined by commit", peer: true, refused: true},
		{name: "combined by check", peer: true, check: true, refused: true},
		{name: "combined by check and read", peer: true, check: true, read: true},
		{name: "the combined draft", peer: true, check: true, onDraft: true, refused: true},
		{name: "an edit is no read", peer: true, check: true, edit: true, refused: true},
		{name: "an edit is no read of the draft", peer: true, check: true, edit: true, onDraft: true, refused: true},
		{name: "read, then edited", peer: true, check: true, read: true, edit: true},
		{name: "edited, nothing combined", check: true, edit: true},
		{name: "the combined draft once read", peer: true, check: true, read: true, onDraft: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHoldEnv(t)
			if tc.peer {
				h.peerEdit(t, "ToLower", "TrimSpace")
			}
			if tc.check {
				h.mustSet(t, "check")
			}
			if tc.read {
				h.read(t, "ann", "h/h.go")
			}
			if tc.edit {
				h.edit(t, "h/h.go", "ToTitle(s)", "ToTitle(s + s)")
			}
			if !tc.onDraft {
				h.mustSet(t, "commit")
			}
			_, err := h.callAs(t, "ann", NewWriteFile(h.deps), map[string]any{"file_path": "h/h.go", "content": "package a\n", "dirty_ok": true})
			if (err != nil) != tc.refused {
				t.Errorf("a blind overwrite answered %v", err)
			}
		})
	}
}

func TestChangeSetMerge_Refuses(t *testing.T) {
	for _, tc := range []struct {
		name string
		peer func(t *testing.T, h *holdEnv)
		say  string
	}{
		{"the same line", func(t *testing.T, h *holdEnv) { t.Helper(); h.peerEdit(t, "ToUpper", "ToLowerSpecial") }, "the same lines changed, at line 8 of your draft"},
		// Not the same line, and it would compile.
		{"the same function", func(t *testing.T, h *holdEnv) {
			t.Helper()
			h.peerEdit(t, "TrimSpace(s)", "TrimSpace(s + s)")
		}, "you both changed Held"},
		{"a function renamed on one side", func(t *testing.T, h *holdEnv) {
			t.Helper()
			h.edit(t, "h/h.go", "ToTitle", "ToUpper")
			h.edit(t, "h/h.go", "func Held(", "func Renamed(")
			h.peerEdit(t, "strings.ToUpper(s)", "strings.ToUpper(s + s)")
		}, "you both changed Held"},
		{"a deleted file", func(t *testing.T, h *holdEnv) {
			t.Helper()
			if err := os.Remove(h.path("h/h.go")); err != nil {
				t.Fatal(err)
			}
		}, "it was deleted on disk"},
		{"a binary file", func(t *testing.T, h *holdEnv) { t.Helper(); h.peerEdit(t, "ToLower(s)", "ToLower(s) // \x00") }, "it is a binary file"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHoldEnv(t)
			h.mustSet(t, "discard")
			h.peerEdit(t, "\treturn strings.ToUpper", "\ts = strings.TrimSpace(s)\n\n\treturn strings.ToUpper") // a function with room for two changes
			h.mustSet(t, "begin")
			h.edit(t, "a/a.go", "return 1", "return 2")
			h.edit(t, "h/h.go", "ToUpper", "ToTitle")
			tc.peer(t, h)
			before, draft := h.sources(t), h.mustSet(t, "status", "path", "h/h.go")
			if out := h.mustSet(t, "status"); !strings.Contains(out, tc.say) {
				t.Errorf("status must say why:\n%s", out)
			}
			if out := h.mustSet(t, "check"); !strings.Contains(out, "commit would refuse") || !strings.Contains(out, tc.say) {
				t.Errorf("check must say that commit would refuse:\n%s", out)
			}
			for _, force := range []bool{false, true} {
				_, err := h.set(t, "commit", "force", force)
				if err == nil {
					t.Fatalf("force=%v: the commit went through", force)
				}
				assertContainsAll(t, err.Error(), []string{"h/h.go: " + tc.say, "nothing was written", "change_set discard with its path"})
				if toolerror.KindOf(err) != toolerror.KindUnreadOrStale {
					t.Errorf("classified as %q", toolerror.KindOf(err))
				}
			}
			if !sameListing(before, h.sources(t)) {
				t.Error("a refused commit changed the disk")
			}
			if out := h.mustSet(t, "status", "path", "h/h.go"); out != draft || !strings.Contains(out, "\n-") {
				t.Errorf("the draft must be as it was:\n%s", out)
			}
		})
	}
}

// Without symbols nothing says that two changes are in different functions of a Go file.
func TestChangeSetMerge_NeedsSymbolsForGo(t *testing.T) {
	h := newHoldEnv(t)
	h.edit(t, "h/notes.txt", "one", "ONE")
	writeTestFile(t, h.path("h/notes.txt"), "one\ntwo\nTHREE\n")
	h.peerEdit(t, "ToLower", "TrimSpace")
	h.deps.StaleSymbols.Index = nil
	_, err := h.set(t, "commit")
	if err == nil || !strings.Contains(err.Error(), "cannot tell which functions changed") || strings.Contains(err.Error(), "notes.txt") {
		t.Fatalf("want a refusal for the Go file only, got %v", err)
	}
	if out := h.mustSet(t, "status"); !strings.Contains(out, "notes.txt — lines changed: L1; also changed on disk") {
		t.Errorf("a conflict must leave every draft as it was, the ones without one too:\n%s", out)
	}
	h.mustSet(t, "discard", "path", "h/h.go")
	h.mustSet(t, "commit")
	if got := h.disk(t, "h/notes.txt"); got != "ONE\ntwo\nTHREE\n" {
		t.Errorf("a text file is combined by line, got %q", got)
	}
}

// Neither change breaks the build and together they do: what is compiled is the result.
func TestChangeSetMerge_CompilesTheCombination(t *testing.T) {
	h := newHoldEnv(t)
	h.edit(t, "h/h.go", "import \"strings\"\n", "import \"strings\"\n\nfunc New() {}\n")
	h.peerEdit(t, "return strings.ToLower(s)\n}\n", "return strings.ToLower(s)\n}\n\nfunc New() {}\n")
	_, err := h.set(t, "commit")
	if err == nil {
		t.Fatal("a file that declares New twice landed")
	}
	assertContainsAll(t, err.Error(), []string{"verdict FAIL", "New redeclared", "your drafts were combined with what changed on disk"})
	// The set now holds the combination, and can be repaired there.
	h.edit(t, "h/h.go", "import \"strings\"\n\nfunc New() {}\n", "import \"strings\"\n\nfunc Newer() {}\n")
	if out := h.mustSet(t, "status"); strings.Contains(strings.ToLower(out), "changed on disk") {
		t.Errorf("the draft is up to date with the disk now:\n%s", out)
	}
	h.mustSet(t, "commit")
	assertContainsAll(t, h.disk(t, "h/h.go"), []string{"func New() {}", "func Newer() {}", "ToTitle"})
}

func TestChangeSetMerge_CheckCombinesToo(t *testing.T) {
	h := newHoldEnv(t)
	h.peerEdit(t, "ToLower", "TrimSpace")
	before := h.sources(t)
	assertContainsAll(t, h.mustSet(t, "check"), []string{"verdict PASS", "combined with what changed on disk", "h/h.go (Free)", "nothing is on disk yet"})
	if !sameListing(before, h.sources(t)) {
		t.Error("check changed the disk")
	}
	if got := h.read(t, "ann", "h/h.go"); !strings.Contains(got, "TrimSpace") || !strings.Contains(got, "ToTitle") {
		t.Errorf("read_file must show the combined draft:\n%s", got)
	}
	// The draft that was read before is not the one there now.
	info, err := os.Stat(h.path("h/h.go"))
	if err != nil {
		t.Fatal(err)
	}
	args := stageArgs("h/h.go", "ToTitle", "ToUpper")
	args["expected_mtime"] = info.ModTime().Add(-time.Hour).Format(time.RFC3339Nano)
	if _, err := h.callAs(t, "ann", NewEditFile(h.deps), args); err == nil {
		t.Error("an old version guard passed against the combined draft")
	}
	h.mustSet(t, "discard")
	if left, _ := filepath.Glob(filepath.Join(changeSetsRoot(), "*", "*", "*")); len(left) > 0 {
		t.Errorf("discard left %v", left)
	}
}

// A file that changes while the set is compiled starts the commit over; one that never
// stops ends it. The boundary is asked for each file on every round, which is the hook.
func TestChangeSetMerge_AChangeWhileCompiling(t *testing.T) {
	for _, tc := range []struct {
		name   string
		rounds int
		lands  bool
	}{{"once", 1, true}, {"without end", 1000, false}} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHoldEnv(t)
			asked := 0
			h.deps.Boundary = func(_ context.Context, path string) error {
				// Every second question comes from under the locks, after the compile.
				if asked++; path == h.path("h/h.go") && asked%2 == 0 && asked/2 <= tc.rounds {
					h.peerEdit(t, "\nfunc Free(", "// again\nfunc Free(")
				}
				return nil
			}
			_, err := h.set(t, "commit")
			got := h.disk(t, "h/h.go")
			if (err == nil) != tc.lands || strings.Contains(got, "ToTitle") != tc.lands {
				t.Fatalf("lands=%v, got %v and\n%s", tc.lands, err, got)
			}
			if !tc.lands && !strings.Contains(err.Error(), "kept changing on disk") || !tc.lands && !strings.Contains(err.Error(), "your drafts were combined") {
				t.Errorf("the refusal must say why: %v", err)
			}
			if !strings.Contains(got, "// again") {
				t.Error("the peer's change is gone")
			}
		})
	}
}

// Switching to the combined drafts is one write: a failure leaves the set as it was.
func TestChangeSetMerge_AFailedSwitchKeepsTheDrafts(t *testing.T) {
	h := newHoldEnv(t)
	cs, err := findChangeSet(ChangeSetCaller{Workspace: h.root, Owners: []string{"ann"}})
	if err != nil || cs == nil {
		t.Fatal(cs, err)
	}
	was, before := *cs.Files[0], h.tree(t, cs.dir)
	h.peerEdit(t, "ToLower", "TrimSpace")
	manifest := filepath.Join(cs.dir, changeSetManifest)
	saved, err := os.ReadFile(manifest)
	if err != nil {
		t.Fatal(err)
	}
	// A directory in the manifest's place makes the one write fail.
	if err := errors.Join(os.Remove(manifest), os.MkdirAll(filepath.Join(manifest, "x"), 0o700)); err != nil {
		t.Fatal(err)
	}
	merged, conflicts, err := NewChangeSet(h.deps).catchUp(t.Context(), cs)
	if err == nil {
		t.Fatalf("the switch did not fail: %v %v", merged, conflicts)
	}
	if *cs.Files[0] != was {
		t.Errorf("the entry changed: %+v, was %+v", *cs.Files[0], was)
	}
	if err := errors.Join(os.RemoveAll(manifest), os.WriteFile(manifest, saved, 0o600)); err != nil {
		t.Fatal(err)
	}
	if after := h.tree(t, cs.dir); after != before {
		t.Errorf("copies left or lost:\n%s\nwas\n%s", after, before)
	}
	h.mustSet(t, "commit")
	if got := h.disk(t, "h/h.go"); got != bothChanged {
		t.Errorf("the commit after it: %s", got)
	}
}

func (h *holdEnv) tree(t *testing.T, dir string) string {
	t.Helper()
	var names []string
	if err := filepath.WalkDir(dir, func(p string, _ os.DirEntry, err error) error { names = append(names, p); return err }); err != nil {
		t.Fatal(err)
	}
	return strings.Join(names, "\n")
}

// A mutant on disk is not a peer's change.
func TestChangeSetMerge_NotDuringAMutationRun(t *testing.T) {
	h := newHoldEnv(t)
	h.peerEdit(t, "ToLower", "TrimSpace")
	release, err := mutationRun.acquire(t.Context(), mutationHolder{workspace: h.root})
	if err != nil {
		t.Fatal(err)
	}
	_, err = h.set(t, "commit", "force", true)
	release()
	if err == nil || !strings.Contains(err.Error(), "mutation_test run") {
		t.Fatalf("want a refusal over the mutation run, got %v", err)
	}
	h.mustSet(t, "commit")
}
