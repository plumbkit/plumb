package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

// readPreToolUse returns every handler command on PreToolUse, group by group.
func readPreToolUse(t *testing.T, path string) [][]string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var cfg struct {
		Hooks map[string][]struct {
			Matcher string           `json:"matcher"`
			Hooks   []map[string]any `json:"hooks"`
		} `json:"hooks"`
	}
	if err := json.Unmarshal(data, &cfg); err != nil {
		t.Fatal(err)
	}
	out := make([][]string, 0, len(cfg.Hooks["PreToolUse"]))
	for _, g := range cfg.Hooks["PreToolUse"] {
		var cmds []string
		for _, h := range g.Hooks {
			c, _ := h["command"].(string)
			cmds = append(cmds, g.Matcher+" :: "+c)
		}
		out = append(out, cmds)
	}
	return out
}

func laneTestSettings(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "settings.json")
	user := `{"hooks":{"PreToolUse":[{"matcher":"Bash","hooks":[{"type":"command","command":"my-guard.sh"}]}]}}`
	if err := os.WriteFile(path, []byte(user), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func claudeEntriesWithLane(bin string) []hookEntry {
	return append(claudeHookEntries(bin), claudeLaneHookEntries(bin)...)
}

// The lane guard and the identity stamp share PreToolUse. Installing both must
// leave both (upsertHook deletes a second plumb handler on an event as a
// duplicate, so each entry has to recognise only its own), the user's own hook
// must survive, and a re-run must be a no-op (PLAN-603).
func TestLaneInstall_CoexistsWithIdentityAndUserHooks(t *testing.T) {
	path := laneTestSettings(t)
	if _, err := installHooksAt(path, claudeEntriesWithLane("/opt/plumb"), claudeHookOwned); err != nil {
		t.Fatal(err)
	}
	got := readPreToolUse(t, path)
	want := [][]string{
		{"Bash :: my-guard.sh"},
		{claudeIdentityMatcher + ` :: "/opt/plumb" hooks run-claude`},
		{laneHookMatcher + ` :: "/opt/plumb" hooks run-lane`},
	}
	if !equalGroups(got, want) {
		t.Fatalf("PreToolUse = %q\nwant %q", got, want)
	}
	changed, err := installHooksAt(path, claudeEntriesWithLane("/opt/plumb"), claudeHookOwned)
	if err != nil || changed {
		t.Fatalf("re-install changed=%v err=%v, want a no-op", changed, err)
	}

	// A moved binary refreshes both in place, one handler each.
	if _, err := installHooksAt(path, claudeEntriesWithLane("/new/plumb"), claudeHookOwned); err != nil {
		t.Fatal(err)
	}
	want[1][0] = claudeIdentityMatcher + ` :: "/new/plumb" hooks run-claude`
	want[2][0] = laneHookMatcher + ` :: "/new/plumb" hooks run-lane`
	if got := readPreToolUse(t, path); !equalGroups(got, want) {
		t.Fatalf("after refresh PreToolUse = %q\nwant %q", got, want)
	}

	states, err := hookStatesAt(path, claudeEntriesWithLane("/new/plumb"), claudeHookOwned)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range states {
		if s.state != hookStateInstalled {
			t.Errorf("%s (%s) = %s, want installed", s.entry.label, s.entry.event, s.state)
		}
	}
}

// Each predicate is blind to the other's handler, so neither status row can
// be satisfied by its neighbour.
func TestLaneInstall_StatusDoesNotConfuseTheTwoHandlers(t *testing.T) {
	path := laneTestSettings(t)
	if _, err := installHooksAt(path, claudeLaneHookEntries("/opt/plumb"), claudeHookOwned); err != nil {
		t.Fatal(err)
	}
	states, err := hookStatesAt(path, claudeEntriesWithLane("/opt/plumb"), claudeHookOwned)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range states {
		want := hookStateMissing
		if s.entry.label == "lane guard" {
			want = hookStateInstalled
		}
		if s.state != want {
			t.Errorf("%s = %s, want %s", s.entry.label, s.state, want)
		}
	}
}

// --only lane removes the lane guard and its group, nothing else; a full
// uninstall removes it too.
func TestLaneUninstall_OnlyLaneAndFull(t *testing.T) {
	path := laneTestSettings(t)
	if _, err := installHooksAt(path, claudeEntriesWithLane("/opt/plumb"), claudeHookOwned); err != nil {
		t.Fatal(err)
	}
	scope, err := hooksUninstallScope("lane")
	if err != nil {
		t.Fatal(err)
	}
	removed, err := claudeCodeHooksTarget.removeAt(path, scope, "/opt/plumb")
	if err != nil || removed != 1 {
		t.Fatalf("--only lane removed %d (err %v), want 1", removed, err)
	}
	want := [][]string{
		{"Bash :: my-guard.sh"},
		{claudeIdentityMatcher + ` :: "/opt/plumb" hooks run-claude`},
	}
	if got := readPreToolUse(t, path); !equalGroups(got, want) {
		t.Fatalf("after --only lane PreToolUse = %q\nwant %q", got, want)
	}

	if _, err := installHooksAt(path, claudeLaneHookEntries("/opt/plumb"), claudeHookOwned); err != nil {
		t.Fatal(err)
	}
	if _, err := claudeCodeHooksTarget.removeAt(path, uninstallScope{}, "/opt/plumb"); err != nil {
		t.Fatal(err)
	}
	if got := readPreToolUse(t, path); !equalGroups(got, [][]string{{"Bash :: my-guard.sh"}}) {
		t.Fatalf("after a full uninstall PreToolUse = %q, want only the user's hook", got)
	}
}

// The lane predicate is scoped to its event: a user's own command that happens
// to run the same verb on another event is not plumb's to delete, and --only
// lane reports only the lane row, never the identity stamp beside it.
func TestLaneScope_EventAndRows(t *testing.T) {
	h := map[string]any{"command": `"/opt/plumb" hooks run-lane`}
	if !laneHookOwned("PreToolUse", h) {
		t.Fatal("the lane handler on PreToolUse is not recognised")
	}
	if laneHookOwned("Stop", h) {
		t.Error("a run-lane command on Stop counts as plumb's lane guard")
	}

	scope, err := hooksUninstallScope("lane")
	if err != nil {
		t.Fatal(err)
	}
	entries := claudeEntriesWithLane("/opt/plumb")
	rows := make([]hookState, 0, len(entries))
	for _, e := range entries {
		rows = append(rows, hookState{entry: e, state: hookStateInstalled})
	}
	got := scope.states(rows)
	if len(got) != 1 || got[0].entry.label != "lane guard" {
		labels := make([]string, 0, len(got))
		for _, s := range got {
			labels = append(labels, s.entry.label)
		}
		t.Errorf("--only lane reports %q, want only the lane guard", labels)
	}
}

// The plan carries the lane entry only when asked for or already present, so a
// plain install never adds it and a plain re-run keeps an installed one fresh.
func TestHookPlanWith_LaneIsOptIn(t *testing.T) {
	path := laneTestSettings(t)
	target := claudeCodeHooksTarget
	target.pathFn = func() (string, error) { return path, nil }

	hasLane := func(entries []hookEntry) bool {
		for _, e := range entries {
			if e.label == "lane guard" {
				return true
			}
		}
		return false
	}
	_, plain, _, err := hookPlanWith(target, "/opt/plumb", false, false)
	if err != nil || hasLane(plain) {
		t.Fatalf("a plain plan carries the lane guard (err %v)", err)
	}
	_, opted, _, _ := hookPlanWith(target, "/opt/plumb", false, true)
	if !hasLane(opted) {
		t.Fatal("--lane did not add the lane guard to the plan")
	}
	if _, err := installHooksAt(path, opted, target.ours); err != nil {
		t.Fatal(err)
	}
	if _, again, _, _ := hookPlan(target, "/moved/plumb", false); !hasLane(again) {
		t.Fatal("an installed lane guard dropped out of a plain plan, so a re-run would not refresh it")
	}
}

func equalGroups(a, b [][]string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if len(a[i]) != len(b[i]) {
			return false
		}
		for j := range a[i] {
			if a[i][j] != b[i][j] {
				return false
			}
		}
	}
	return true
}
