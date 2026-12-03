package cli

// hooks_turn_kind_test.go — PLAN-563 slice 1: a user turn that carries only
// harness text (a background task's notification, a system reminder) is not a
// prompt, and a SessionStart outside anything plumb serves gets no linkage.

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/plumbkit/plumb/internal/contexthints"
)

const notificationTurn = "<task-notification>\n<task-id>a1</task-id>\n<status>completed</status>\n" +
	"<result>Checked `(*EditFile).Execute` and internal/tools/edit_file.go</result>\n</task-notification>"

func TestPromptTurn(t *testing.T) {
	for _, tc := range []struct {
		name, prompt string
		sels         []string
		kind         string
	}{
		{"human", "look at `Cart.Total`", []string{"Cart.Total"}, ""},
		{"notification only", notificationTurn, nil, turnKindNonHuman},
		{"notification and reminder", notificationTurn + "\n<system-reminder>see `Other.Thing`</system-reminder>\n", nil, turnKindNonHuman},
		{"unterminated tag is the user's text", "<task-notification><result>`A.B`", []string{"A.B"}, ""},
		{"inline tag is quoted, not a wrapper", "why does <task-notification> show up near `Foo.Bar`?", []string{"Foo.Bar"}, ""},
		{"inline closed block is quoted too", "the hook mishandles <system-reminder>`Foo.Bar`</system-reminder> blocks", []string{"Foo.Bar"}, ""},
		{"indented wrapper still strips", "  <system-reminder>`Noise.Sym`</system-reminder>", nil, turnKindNonHuman},
		{"human text beside a reminder", "<system-reminder>`Noise.Sym`</system-reminder>\nfix `Cart.Total`", []string{"Cart.Total"}, ""},
		{"human text after a notification", notificationTurn + "\nnow fix `Cart.Total`", []string{"Cart.Total"}, ""},
		{"empty", "", nil, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sels, kind := promptTurn(tc.prompt)
			if !reflect.DeepEqual(sels, tc.sels) || kind != tc.kind {
				t.Errorf("promptTurn = %q, %q; want %q, %q", sels, kind, tc.sels, tc.kind)
			}
		})
	}
}

// Both adapters send a notification turn as non-human with no selectors, so the
// subagent's vocabulary never becomes a hint for the parent.
func TestHookAdapters_SendNotificationTurnsAsNonHuman(t *testing.T) {
	_, sub := hintWorkspace(t)
	var asked []contextHintRequest
	ask := func(r contextHintRequest) string { asked = append(asked, r); return "" }

	claudeContextHintOutput(claudeHookInput{Event: "UserPromptSubmit", CWD: sub, SessionID: "c", Prompt: notificationTurn}, ask)
	codexContextHintText(codexHookInput{Event: "UserPromptSubmit", CWD: sub, SessionID: "t", TurnID: "1", Prompt: notificationTurn}, ask)
	ompContextHintText(ompHookInput{Event: "UserPromptSubmit", CWD: sub, Prompt: notificationTurn}, "o", ask)
	claudeContextHintOutput(claudeHookInput{Event: "UserPromptSubmit", CWD: sub, SessionID: "c", Prompt: "fix `Cart.Total`"}, ask)

	if len(asked) != 4 {
		t.Fatalf("asked %d times, want 4 (a non-human turn is still recorded)", len(asked))
	}
	for _, r := range asked[:3] {
		if r.TurnKind != turnKindNonHuman || len(r.Selectors) != 0 {
			t.Errorf("%s request = %+v, want turn_kind %q and no selectors", r.Host, r, turnKindNonHuman)
		}
	}
	if r := asked[3]; r.TurnKind != "" || !reflect.DeepEqual(r.Selectors, []string{"Cart.Total"}) {
		t.Errorf("human request = %+v, want no turn kind and its selector", r)
	}
}

// The daemon hints nothing for a non-human turn, never asks the collector, and
// records the turn in the ledger as noop:non-human-turn.
func TestContextHint_NonHumanTurnIsRecordedNotHinted(t *testing.T) {
	f := newHintFixture(t)
	root := hintRepo(t, "internal/cart/cart.go")
	f.roots["conv-1"] = root

	req := prompt("conv-1", "internal/cart/cart.go")
	req.TurnKind = turnKindNonHuman
	if r := f.svc.serve(context.Background(), req); r.Outcome != contexthints.OutcomeNoop || r.Text != "" {
		t.Fatalf("reply = %+v, want a silent noop", r)
	}
	if len(f.hinter.calls) != 0 {
		t.Errorf("collector asked %d times for a non-human turn", len(f.hinter.calls))
	}
	rows, err := f.ledger.Since(time.Time{})
	if err != nil || len(rows) != 1 {
		t.Fatalf("ledger rows = %v, %v", rows, err)
	}
	if rows[0].Outcome != contexthints.OutcomeNoop || rows[0].Detail != "non-human-turn" || rows[0].Workspace != root {
		t.Errorf("row = %+v, want noop non-human-turn in %s", rows[0], root)
	}

	// Positive control: the same request from a person is hinted.
	req.TurnKind = ""
	if r := f.svc.serve(context.Background(), req); r.Outcome != contexthints.OutcomeEmitted {
		t.Errorf("human turn reply = %+v, want emitted", r)
	}
}

// outsideEverything is a directory with neither a .plumb nor a .git at or above
// it. A t.TempDir() is not one: under make test it sits inside the checkout.
func outsideEverything(t *testing.T) string {
	t.Helper()
	dir := string(filepath.Separator)
	for _, m := range []string{".plumb", ".git"} {
		if _, err := os.Lstat(filepath.Join(dir, m)); err == nil {
			t.Fatalf("%s holds %s: this machine has no directory outside every repository", dir, m)
		}
	}
	return dir
}

func TestSessionMayUsePlumb(t *testing.T) {
	repo := t.TempDir()
	if err := os.WriteFile(filepath.Join(repo, ".git"), []byte("gitdir: elsewhere\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	deep := filepath.Join(repo, "a", "b")
	if err := os.MkdirAll(deep, 0o755); err != nil {
		t.Fatal(err)
	}
	marked, _ := hintWorkspace(t)
	// A language-only root (a go.mod, no .plumb, no .git) is somewhere plumb
	// attaches. It must sit outside every repository, which a t.TempDir() under
	// make test does not, so the control asserts that before the marker exists.
	langRoot, err := os.MkdirTemp("/tmp", "plumb-langroot") //nolint:usetesting // must be outside the checkout; t.TempDir() is not under make test
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(langRoot) })
	langDeep := filepath.Join(langRoot, "cmd", "x")
	if err := os.MkdirAll(langDeep, 0o755); err != nil {
		t.Fatal(err)
	}
	if sessionMayUsePlumb(langDeep) {
		t.Fatalf("control: %s already looks like a project before any marker exists", langDeep)
	}
	if err := os.WriteFile(filepath.Join(langRoot, "go.mod"), []byte("module x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	xcode, err := os.MkdirTemp("/tmp", "plumb-xcroot") //nolint:usetesting // as above
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(xcode) })
	if err := os.MkdirAll(filepath.Join(xcode, "App.xcodeproj"), 0o755); err != nil {
		t.Fatal(err)
	}
	weak, err := os.MkdirTemp("/tmp", "plumb-weakroot") //nolint:usetesting // as above
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(weak) })
	if err := os.WriteFile(filepath.Join(weak, "package.json"), []byte("{}"), 0o644); err != nil {
		t.Fatal(err)
	}
	for dir, want := range map[string]bool{
		"":                         true, // unknown is not outside
		deep:                       true, // under a worktree's .git file
		marked:                     true,
		langDeep:                   true,  // under a go.mod
		xcode:                      true,  // a glob marker
		weak:                       false, // a weak marker alone is not a project
		outsideEverything(t):       false,
		" " + outsideEverything(t): false,
	} {
		if got := sessionMayUsePlumb(dir); got != want {
			t.Errorf("sessionMayUsePlumb(%q) = %v, want %v", dir, got, want)
		}
	}
}

// Outside everything plumb serves, SessionStart prints no linkage on either
// host; inside a repository it still does.
func TestSessionStartHook_NoLinkageOutsideARepository(t *testing.T) {
	outside := outsideEverything(t)
	var out bytes.Buffer
	runClaudeSessionStart(claudeHookInput{SessionID: "conv-1", Source: "startup", CWD: outside}, nil, &out)
	if out.Len() != 0 {
		t.Errorf("Claude SessionStart outside printed %q", out.String())
	}
	if got := codexHookResult(codexHookInput{Event: "SessionStart", SessionID: "thr-1", CWD: outside}, nil, nil); got != nil {
		t.Errorf("Codex SessionStart outside = %v, want nothing", got)
	}
	if got := ompHookResult(ompHookInput{Event: "UserPromptSubmit", SessionID: "o-1", CWD: outside, Link: true}, nil, nil); got != nil {
		t.Errorf("omp linkage outside = %+v, want nothing", got)
	}

	_, inside := hintWorkspace(t)
	out.Reset()
	runClaudeSessionStart(claudeHookInput{SessionID: "conv-1", Source: "startup", CWD: inside}, nil, &out)
	if want := sessionLinkageSentence("conv-1", "conversation") + "\n"; out.String() != want {
		t.Errorf("Claude SessionStart inside printed %q, want the linkage sentence", out.String())
	}
	got := codexHookResult(codexHookInput{Event: "SessionStart", SessionID: "thr-1", CWD: inside}, nil, nil)
	if b, _ := json.Marshal(got); !strings.Contains(string(b), "thr-1") {
		t.Errorf("Codex SessionStart inside = %s, want the linkage sentence", b)
	}
	if got := ompHookResult(ompHookInput{Event: "UserPromptSubmit", SessionID: "o-1", CWD: inside, Link: true}, nil, nil); got == nil || !strings.Contains(got.Context, "o-1") {
		t.Errorf("omp linkage inside = %+v, want the linkage sentence", got)
	}
}

// The rule a starting subagent gets presumes nothing about what it will do: a
// read-only explorer is told how to get context, not that it is about to edit.
func TestSubagentRuleIsNeutral(t *testing.T) {
	if strings.Contains(subagentRule, "changing code") || !strings.Contains(subagentRule, "context_for_task") {
		t.Errorf("subagentRule = %q", subagentRule)
	}
}
