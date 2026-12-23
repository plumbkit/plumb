package tools

// changeset_hold_test.go — a peer's write to a function that an open set is changing is
// refused, and nothing else is. Every refusal here has a control that goes through.

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/plumbkit/plumb/internal/lsp"
	"github.com/plumbkit/plumb/internal/lsp/protocol"
	"github.com/plumbkit/plumb/internal/toolerror"
	"github.com/plumbkit/plumb/internal/topology"
)

const heldSrc = `package a

import "strings"

func Held(s string) string {
	return strings.ToUpper(s)
}

func Free(s string) string {
	return strings.ToLower(s)
}
`

type sentNote struct{ from, to, body string }

// holdEnv is a csEnv in which ann holds Held in h/h.go.
type holdEnv struct {
	*csEnv
	window time.Duration
	gone   []string // agents that have disconnected
	mute   bool     // the mailbox is off
	notes  []sentNote
}

func newHoldEnv(t *testing.T) *holdEnv {
	t.Helper()
	h := &holdEnv{csEnv: newCSEnv(t, map[string]string{"h/h.go": heldSrc, "h/notes.txt": "one\ntwo\nthree\n"}), window: 10 * time.Minute}
	store := openGoTopology(t, h.root)
	h.deps.StaleSymbols.Index = func(context.Context) *topology.Store { return store }
	h.deps.Holds = HoldHooks{
		Window: func(context.Context) time.Duration { return h.window },
		Name:   func(ctx context.Context) string { return "name-" + agentOf(ctx) },
		Live:   func(name string) bool { return !slices.Contains(h.gone, name) },
		Note: func(ctx context.Context, to, body string) bool {
			if h.mute {
				return false
			}
			h.notes = append(h.notes, sentNote{from: "name-" + agentOf(ctx), to: to, body: body})
			return true
		},
	}
	h.mustSet(t, "begin")
	h.edit(t, "h/h.go", "ToUpper", "ToTitle")
	return h
}

func (h *holdEnv) editAs(t *testing.T, agent, oldS, newS string) error {
	t.Helper()
	_, err := h.callAs(t, agent, NewEditFile(h.deps), stageArgs("h/h.go", oldS, newS))
	return err
}

func (h *holdEnv) disk(t *testing.T, rel string) string {
	t.Helper()
	b, err := os.ReadFile(h.path(rel))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func wantHeld(t *testing.T, err error) {
	t.Helper()
	if kind := toolerror.KindOf(err); kind != toolerror.KindHeldByPeer {
		t.Fatalf("want a held_by_peer refusal, got %q: %v", kind, err)
	}
}

func TestHold_RefusesTheFunctionAndNotTheFile(t *testing.T) {
	h := newHoldEnv(t)
	err := h.editAs(t, "bob", "strings.ToUpper(s)", "s")
	wantHeld(t, err)
	for _, want := range []string{"Held in h/h.go", "name-ann", "Nothing was written", "change_set override", "name-ann has been told"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the refusal does not say %q:\n%v", want, err)
		}
	}
	if h.disk(t, "h/h.go") != heldSrc {
		t.Error("a refused write changed the file")
	}
	// The other function, and the imports even though both agents may touch them.
	if err := h.editAs(t, "bob", "strings.ToLower(s)", "s"); err != nil {
		t.Errorf("a write to another function of the file was refused: %v", err)
	}
	if err := h.editAs(t, "bob", `import "strings"`, "import \"strings\" // x"); err != nil {
		t.Errorf("a write to the imports was refused: %v", err)
	}
	// The disk now differs from what ann started from, and Held is still held.
	wantHeld(t, h.editAs(t, "bob", "strings.ToUpper(s)", "s"))
	if err := h.editAs(t, "ann", "ToTitle", "ToUpper"); err != nil {
		t.Errorf("the holder was refused its own function: %v", err)
	}
}

func TestHold_TellsTheHolderOnce(t *testing.T) {
	h := newHoldEnv(t)
	for range 3 {
		wantHeld(t, h.editAs(t, "bob", "ToUpper", "ToLower"))
	}
	if len(h.notes) != 1 {
		t.Fatalf("one waiting agent sent %d notes: %v", len(h.notes), h.notes)
	}
	n := h.notes[0]
	if n.from != "name-bob" || n.to != "name-ann" || !strings.Contains(n.body, "Held in h/h.go") {
		t.Errorf("wrong note: %+v", n)
	}
	wantHeld(t, h.editAs(t, "cat", "ToUpper", "ToLower"))
	if len(h.notes) != 2 {
		t.Errorf("a second waiting agent must be announced too: %v", h.notes)
	}
	if out := h.mustSet(t, "status"); !strings.Contains(out, "name-bob for Held") || !strings.Contains(out, "name-cat for Held") {
		t.Errorf("status does not say who waits:\n%s", out)
	}
}

func TestHold_DoesNotClaimAnUnsentNote(t *testing.T) {
	h := newHoldEnv(t)
	h.mute = true
	err := h.editAs(t, "bob", "ToUpper", "ToLower")
	wantHeld(t, err)
	if strings.Contains(err.Error(), "has been told") || !strings.Contains(err.Error(), "could not be told") {
		t.Errorf("the refusal misreports a note that was not sent:\n%v", err)
	}
}

// idle makes ann's set look untouched for that much longer.
func idle(by time.Duration) func(*testing.T, *holdEnv) {
	return func(t *testing.T, h *holdEnv) {
		t.Helper()
		cs := changeSetsIn(h.root)[0]
		cs.Touched = cs.Touched.Add(-by)
		data, err := json.Marshal(cs)
		if err != nil {
			t.Fatal(err)
		}
		writeTestFile(t, filepath.Join(cs.dir, changeSetManifest), string(data))
	}
}

func TestHold_Ends(t *testing.T) {
	for name, tc := range map[string]struct {
		end  func(*testing.T, *holdEnv)
		held bool
		// what ann's set says to bob, who was refused before
		freed string
	}{
		"control: nothing happened": {end: func(*testing.T, *holdEnv) {}, held: true},
		"idle, but not for long":    {end: idle(9 * time.Minute), held: true},
		"idle, then checked": {end: func(t *testing.T, h *holdEnv) {
			t.Helper()
			idle(9*time.Minute)(t, h)
			h.mustSet(t, "check")
			idle(9*time.Minute)(t, h)
		}, held: true},
		"idle past the window": {end: idle(10 * time.Minute)},
		"holder disconnected":  {end: func(_ *testing.T, h *holdEnv) { h.gone = []string{"name-ann"} }},
		"switched off":         {end: func(_ *testing.T, h *holdEnv) { h.window = 0 }},
		"discarded": {end: func(t *testing.T, h *holdEnv) {
			t.Helper()
			h.mustSet(t, "discard")
		}, freed: "I discarded change set"},
		"file dropped": {end: func(t *testing.T, h *holdEnv) {
			t.Helper()
			h.mustSet(t, "discard", "path", "h/h.go")
		}, freed: "I dropped it from change set"},
		"function put back": {end: func(t *testing.T, h *holdEnv) {
			t.Helper()
			h.edit(t, "h/h.go", "ToTitle", "ToUpper")
		}},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHoldEnv(t)
			wantHeld(t, h.editAs(t, "bob", "ToUpper", "ToLower"))
			h.notes = nil
			tc.end(t, h)
			err := h.editAs(t, "bob", "ToUpper", "ToLower")
			if tc.held {
				wantHeld(t, err)
			} else if err != nil {
				t.Errorf("the hold ended and the write is still refused: %v", err)
			}
			if tc.freed == "" {
				if len(h.notes) != 0 {
					t.Errorf("unexpected notes: %v", h.notes)
				}
				return
			}
			if len(h.notes) != 1 || h.notes[0].to != "name-bob" || !strings.Contains(h.notes[0].body, tc.freed) {
				t.Errorf("bob was not told %q: %v", tc.freed, h.notes)
			}
			if _, err := h.set(t, "discard"); err == nil && len(h.notes) != 1 {
				t.Errorf("bob was told again when the rest of the set went: %v", h.notes)
			}
		})
	}
}

func TestHold_CommitTellsTheWaiting(t *testing.T) {
	h := newHoldEnv(t)
	wantHeld(t, h.editAs(t, "bob", "ToUpper", "ToLower"))
	h.notes = nil
	h.mustSet(t, "commit")
	if len(h.notes) != 1 || h.notes[0].to != "name-bob" || !strings.Contains(h.notes[0].body, "I committed change set") {
		t.Errorf("bob was not told of the commit: %v", h.notes)
	}
	if err := h.editAs(t, "bob", "ToTitle", "ToLower"); err != nil {
		t.Errorf("the set landed and the function is still held: %v", err)
	}
}

func TestHold_Override(t *testing.T) {
	h := newHoldEnv(t)
	override := func(agent string) error {
		_, err := h.callAs(t, agent, NewChangeSet(h.deps), map[string]any{"action": "override", "path": "h/h.go"})
		return err
	}
	if err := override("bob"); err == nil {
		t.Error("an override must follow a refusal, which is what shows the agent what it overrides")
	}
	wantHeld(t, h.editAs(t, "bob", "ToUpper", "ToLower"))
	h.notes = nil
	if err := override("bob"); err != nil {
		t.Fatal(err)
	}
	if len(h.notes) != 1 || h.notes[0].to != "name-ann" || !strings.Contains(h.notes[0].body, "going ahead") {
		t.Errorf("the holder was not told of the override: %v", h.notes)
	}
	wantHeld(t, h.editAs(t, "cat", "ToUpper", "ToLower")) // the override is bob's alone
	if err := h.editAs(t, "bob", "ToUpper", "ToLower"); err != nil {
		t.Fatalf("bob overrode the hold and is still refused: %v", err)
	}
	h.notes = nil
	if _, err := h.set(t, "commit"); toolerror.KindOf(err) != toolerror.KindUnreadOrStale {
		t.Errorf("ann's commit must be refused over bob's change, got %v", err)
	}
	if !strings.Contains(h.disk(t, "h/h.go"), "ToLower") {
		t.Error("bob's change was lost")
	}
	h.mustSet(t, "discard")
	if len(h.notes) != 1 || h.notes[0].to != "name-cat" {
		t.Errorf("only cat still waits, so only cat is told: %v", h.notes)
	}
}

// Between two drafts the same rule applies when the second one is written, and not again
// once both hold the function.
func TestHold_BetweenTwoSets(t *testing.T) {
	h := newHoldEnv(t)
	bob := func(action string, extra map[string]any) error {
		args := map[string]any{"action": action}
		for k, v := range extra {
			args[k] = v
		}
		_, err := h.callAs(t, "bob", NewChangeSet(h.deps), args)
		return err
	}
	if err := bob("begin", nil); err != nil {
		t.Fatal(err)
	}
	if err := h.editAs(t, "bob", "ToLower", "ToTitle"); err != nil {
		t.Fatalf("a draft of another function was refused: %v", err)
	}
	err := h.editAs(t, "bob", "ToUpper", "ToLower")
	wantHeld(t, err)
	if !strings.Contains(err.Error(), "h/h.go") || strings.Contains(err.Error(), changeSetDirName) {
		t.Errorf("the refusal must name the file and not the draft:\n%v", err)
	}
	if got := h.read(t, "bob", "h/h.go"); !strings.Contains(got, "ToUpper") {
		t.Errorf("a refused draft was staged:\n%s", got)
	}
	if err := bob("override", map[string]any{"path": "h/h.go"}); err != nil {
		t.Fatal(err)
	}
	if err := h.editAs(t, "bob", "ToUpper", "ToLower"); err != nil {
		t.Fatalf("still refused after the override: %v", err)
	}
	if err := h.editAs(t, "ann", "ToTitle(s)", "ToTitle(s + s)"); err != nil {
		t.Errorf("ann held the function first and is now refused by bob's override: %v", err)
	}
}

func TestHold_FilesWithoutFunctions(t *testing.T) {
	h := newHoldEnv(t)
	h.edit(t, "h/notes.txt", "two", "2")
	h.create(t, "h/new.go", "package a\n")
	edit := func(oldS, newS string) error {
		_, err := h.callAs(t, "bob", NewEditFile(h.deps), stageArgs("h/notes.txt", oldS, newS))
		return err
	}
	wantHeld(t, edit("two", "II"))
	if err := edit("one", "I"); err != nil {
		t.Errorf("a line the draft does not touch was refused: %v", err)
	}
	_, err := h.callAs(t, "bob", NewWriteFile(h.deps), map[string]any{"file_path": "h/new.go", "content": "package a\n\nvar X int\n"})
	wantHeld(t, err)
	if !strings.Contains(err.Error(), "the new file") {
		t.Errorf("the refusal does not say what is held: %v", err)
	}
	if _, err := h.callAs(t, "bob", NewWriteFile(h.deps), map[string]any{"file_path": "h/other.go", "content": "package a\n"}); err != nil {
		t.Errorf("another new file was refused: %v", err)
	}
}

type renameLSP struct {
	eventLSP
	uri string
}

func (l renameLSP) Rename(context.Context, protocol.RenameParams) (*protocol.WorkspaceEdit, error) {
	rng := protocol.Range{Start: protocol.Position{Line: 4, Character: 5}, End: protocol.Position{Line: 4, Character: 9}}
	return &protocol.WorkspaceEdit{Changes: map[string][]protocol.TextEdit{l.uri: {{Range: rng, NewText: "Kept"}}}}, nil
}

// noSymbolsLSP makes the symbol tools fall back to the parsed file.
type noSymbolsLSP struct{ lsp.Client }

func (noSymbolsLSP) DocumentSymbols(context.Context, protocol.DocumentSymbolParams) ([]protocol.DocumentSymbol, error) {
	return nil, errors.New("no language server")
}

func (noSymbolsLSP) DidChangeWatchedFiles(context.Context, protocol.DidChangeWatchedFilesParams) error {
	return nil
}

// Every tool that rewrites, moves or removes a file asks. The control runs the same call
// with holds off, so that a refusal for some other reason cannot pass for a hold.
func TestHold_EveryWriteTool(t *testing.T) {
	type call struct {
		tool func(*holdEnv) toolExec
		args map[string]any
	}
	with := func(build func(WriteDeps) toolExec) func(*holdEnv) toolExec {
		return func(h *holdEnv) toolExec { return build(h.deps) }
	}
	calls := map[string]call{
		"edit_file": {with(func(d WriteDeps) toolExec { return NewEditFile(d) }), stageArgs("h/h.go", "ToUpper", "ToLower")},
		"write_file": {
			with(func(d WriteDeps) toolExec { return NewWriteFile(d) }),
			map[string]any{"file_path": "h/h.go", "content": "package a\n", "overwrite": true, "dirty_ok": true},
		},
		"transaction_apply": {
			with(func(d WriteDeps) toolExec { return NewTransactionApply(d) }),
			map[string]any{"operations": []map[string]any{stageArgs("h/h.go", "ToUpper", "ToLower")}},
		},
		"find_replace": {
			with(func(d WriteDeps) toolExec { return NewFindReplace(d) }),
			map[string]any{"path": "h", "pattern": "ToUpper", "replacement": "ToLower", "dry_run": false, "dirty_ok": true},
		},
		"delete_file": {with(func(d WriteDeps) toolExec { return NewDeleteFile(d) }), map[string]any{"file_path": "h/h.go", "dirty_ok": true}},
		"rename_file": {
			with(func(d WriteDeps) toolExec { return NewRenameFile(d) }),
			map[string]any{"from": "h/h.go", "to": "h/i.go", "dirty_ok": true},
		},
		"copy_file": {
			with(func(d WriteDeps) toolExec { return NewCopyFile(d) }),
			map[string]any{"from": "a/a.go", "to": "h/h.go", "overwrite": true, "dirty_ok": true},
		},
		"replace_symbol_body": {func(h *holdEnv) toolExec {
			return NewReplaceSymbolBody(noSymbolsLSP{}, time.Second).WithTopologyFallback(h.deps.StaleSymbols.Index).WithWorkspace(h.deps.WorkspaceFn).WithWriteDeps(h.deps)
		}, map[string]any{"uri": "h/h.go", "name_path": "Held", "new_body": "func Held(s string) string {\n\treturn s\n}", "dry_run": false, "dirty_ok": true}},
		"move_symbol": {func(h *holdEnv) toolExec {
			return NewMoveSymbol(noSymbolsLSP{}, time.Second).WithTopologyFallback(h.deps.StaleSymbols.Index).WithWorkspace(h.deps.WorkspaceFn).WithWriteDeps(h.deps)
		}, map[string]any{"source_uri": "h/h.go", "destination_uri": "h/j.go", "name_path": "Held", "create_destination": true, "dry_run": false, "dirty_ok": true}},
		"rename_symbol": {func(h *holdEnv) toolExec {
			client := renameLSP{eventLSP: eventLSP{env: h.csEnv}, uri: protocol.FileURI(h.path("h/h.go"))}
			return NewRenameSymbol(client, time.Second).WithWorkspace(h.deps.WorkspaceFn).WithWriteDeps(h.deps)
		}, map[string]any{"uri": "h/h.go", "line": 5, "character": 6, "new_name": "Kept", "dry_run": false, "dirty_ok": true}},
	}
	for name, c := range calls {
		t.Run(name, func(t *testing.T) {
			h := newHoldEnv(t)
			out, err := h.callAs(t, "bob", c.tool(h), c.args)
			if err == nil {
				t.Fatalf("the call was not refused:\n%s", out)
			}
			wantHeld(t, err)
			if got := h.disk(t, "h/h.go"); got != heldSrc {
				t.Errorf("a refused write changed the file:\n%s", got)
			}
			h.window = 0
			if out, err := h.callAs(t, "bob", c.tool(h), c.args); err != nil {
				t.Fatalf("control: the same call fails with holds off: %v", err)
			} else if b, _ := os.ReadFile(h.path("h/h.go")); string(b) == heldSrc {
				t.Errorf("control: the same call changed nothing with holds off:\n%s", out)
			}
		})
	}
	t.Run("undo_edit", func(t *testing.T) {
		h := newHoldEnv(t)
		h.window = 0
		if err := h.editAs(t, "bob", "strings.ToUpper(s)", "s"); err != nil {
			t.Fatal(err)
		}
		h.window = time.Hour
		_, err := h.callAs(t, "bob", NewUndoEdit(h.deps), map[string]any{"file_path": "h/h.go"})
		wantHeld(t, err)
		h.window = 0
		if _, err := h.callAs(t, "bob", NewUndoEdit(h.deps), map[string]any{"file_path": "h/h.go"}); err != nil {
			t.Errorf("control: undo fails with holds off: %v", err)
		}
	})
	t.Run("edit_file apply_partial", func(t *testing.T) {
		h := newHoldEnv(t)
		args := stageArgs("h/h.go", "ToUpper", "ToLower")
		args["apply_partial"] = true
		out, _ := h.callAs(t, "bob", NewEditFile(h.deps), args)
		if !strings.Contains(out, "is held by name-ann") || h.disk(t, "h/h.go") != heldSrc {
			t.Errorf("a partial apply ignored the hold:\n%s", out)
		}
	})
}
