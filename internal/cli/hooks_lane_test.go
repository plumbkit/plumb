package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// laneProject makes a project directory (it holds a .git entry) with a sub
// directory, and returns its scope.
func laneProject(t *testing.T) laneScope {
	t.Helper()
	root := t.TempDir()
	for _, d := range []string{".git", "sub"} {
		if err := os.Mkdir(filepath.Join(root, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	s, ok := newLaneScope(root)
	if !ok || s.root != root {
		t.Fatalf("newLaneScope(%s) = %+v, %v; want the project itself", root, s, ok)
	}
	return s
}

func TestClassifyLane_CoversOnlyWhatPlumbDoes(t *testing.T) {
	s := laneProject(t)
	in := func(p string) string { return filepath.Join(s.root, p) }
	covered := []struct {
		name, tool string
		input      map[string]any
		wantPlumb  string // a substring of the suggested plumb call
	}{
		{"Read in the project", "Read", map[string]any{"file_path": in("a.go"), "offset": float64(10), "limit": float64(5)}, `read_file {file_path: "` + in("a.go") + `", start_line: 10, limit: 5}`},
		{"Edit in the project", "Edit", map[string]any{"file_path": in("a.go")}, "edit_file"},
		{"Write in the project", "Write", map[string]any{"file_path": in("new.go")}, "write_file"},
		{"Grep without a path searches the cwd", "Grep", map[string]any{"pattern": "foo"}, `search_in_files {pattern: "foo", use_regex: true, path: "` + s.root + `"}`},
		{"Glob", "Glob", map[string]any{"pattern": "**/*.go"}, "find_files"},
		{"cat", "Bash", map[string]any{"command": "cat a.go"}, `read_file {file_path: "` + in("a.go") + `"}`},
		{"cat of two files", "Bash", map[string]any{"command": "cat a.go sub/b.go"}, "read_multiple_files"},
		{"head -n", "Bash", map[string]any{"command": "head -n 5 a.go"}, "limit: 5"},
		{"sed -n range", "Bash", map[string]any{"command": "sed -n '10,20p' a.go"}, "start_line: 10, end_line: 20"},
		{"sed -i", "Bash", map[string]any{"command": "sed -i '' 's/a/b/' a.go"}, "edit_file"},
		{"grep -rn with a dir", "Bash", map[string]any{"command": `grep -rn "foo bar" sub`}, `search_in_files {pattern: "foo bar", path: "` + in("sub") + `"}`},
		{"grep with --include", "Bash", map[string]any{"command": "grep -rn foo --include='*.go' ."}, `glob: "*.go"`},
		{"find -name", "Bash", map[string]any{"command": "find sub -name '*.go' -type f"}, `find_files {path: "` + in("sub") + `", pattern: "*.go"}`},
		{"go test one package", "Bash", map[string]any{"command": "go test -run TestX ./internal/cli/"}, `run_task {slot: "test", run: "TestX", target: "./internal/cli/"}`},
		{"go build ./... takes no target", "Bash", map[string]any{"command": "go build ./..."}, `run_task {slot: "build"}`},
		{"cd then git log", "Bash", map[string]any{"command": "cd sub && git log --oneline -3"}, `git {subcommand: "log", args: ["--oneline","-3"], repo: "` + in("sub") + `"}`},
		{"git -C status", "Bash", map[string]any{"command": "git -C sub status --short"}, `subcommand: "status"`},
	}
	for _, tc := range covered {
		t.Run("covered/"+tc.name, func(t *testing.T) {
			m, ok := classifyLane(tc.tool, tc.input, s)
			if !ok {
				t.Fatalf("%s %v not covered; want %q", tc.tool, tc.input, tc.wantPlumb)
			}
			if !strings.Contains(m.plumb, tc.wantPlumb) {
				t.Fatalf("plumb call = %q, want it to contain %q", m.plumb, tc.wantPlumb)
			}
		})
	}

	notCovered := []struct {
		name, tool string
		input      map[string]any
	}{
		{"Read outside the project", "Read", map[string]any{"file_path": "/etc/hosts"}},
		{"Read an image", "Read", map[string]any{"file_path": in("shot.png")}},
		{"Edit inside .git", "Edit", map[string]any{"file_path": in(".git/config")}},
		{"Grep outside", "Grep", map[string]any{"pattern": "x", "path": "/usr/include"}},
		{"pipe", "Bash", map[string]any{"command": "cat a.go | head"}},
		{"redirection", "Bash", map[string]any{"command": "cat > notes.txt"}},
		{"heredoc", "Bash", map[string]any{"command": "cat <<EOF\nx\nEOF"}},
		{"expansion", "Bash", map[string]any{"command": "cat $HOME/a.go"}},
		{"glob", "Bash", map[string]any{"command": "cat *.go"}},
		{"command list", "Bash", map[string]any{"command": "cat a.go; ls"}},
		{"and-list beyond cd", "Bash", map[string]any{"command": "git status && git log"}},
		{"escape marker", "Bash", map[string]any{"command": "cat a.go # plumb-lane: read_file refused it"}},
		{"grep flag search_in_files lacks", "Bash", map[string]any{"command": "grep -P 'a+' a.go"}},
		{"grep over two paths", "Bash", map[string]any{"command": "grep -rn foo a.go sub"}},
		{"go test two packages", "Bash", map[string]any{"command": "go test ./a/ ./b/"}},
		{"go test -race", "Bash", map[string]any{"command": "go test -race ./a/"}},
		{"go vet", "Bash", map[string]any{"command": "go vet ./..."}},
		{"git write", "Bash", map[string]any{"command": "git commit -m x"}},
		{"find -exec", "Bash", map[string]any{"command": "find . -name x -exec rm {} ;"}},
		{"cd outside", "Bash", map[string]any{"command": "cd /tmp && cat a.go"}},
		{"cat outside", "Bash", map[string]any{"command": "cat /etc/hosts"}},
		{"gh", "Bash", map[string]any{"command": "gh pr list"}},
		{"ls", "Bash", map[string]any{"command": "ls sub"}},
		{"unknown tool", "WebFetch", map[string]any{"url": "https://example.com"}},
		// Found in review: each would be hinted at a call that refuses or
		// does something else.
		{"go build one package (build has no target)", "Bash", map[string]any{"command": "go build ./cmd/plumb"}},
		{"go test -count (run_task cannot pass it)", "Bash", map[string]any{"command": "go test -count=1 ./a/"}},
		{"env assignment before go", "Bash", map[string]any{"command": "GOOS=linux go build ./..."}},
		{"env assignment before git", "Bash", map[string]any{"command": "GIT_DIR=/x git log"}},
		{"git log --output (git tool refuses)", "Bash", map[string]any{"command": "git log --output=/tmp/x"}},
		{"git diff --no-index (git tool refuses)", "Bash", map[string]any{"command": "git diff --no-index a.go sub/b.go"}},
		{"grep -w", "Bash", map[string]any{"command": "grep -w foo a.go"}},
		{"grep -l", "Bash", map[string]any{"command": "grep -l foo a.go"}},
		{"rg -rn is replace-with-n, not recursion", "Bash", map[string]any{"command": "rg -rn foo sub"}},
		{"Grep with context", "Grep", map[string]any{"pattern": "x", "-A": float64(3)}},
		{"Grep multiline", "Grep", map[string]any{"pattern": "x", "multiline": true}},
		{"Grep output_mode", "Grep", map[string]any{"pattern": "x", "output_mode": "count"}},
	}
	for _, tc := range notCovered {
		t.Run("not covered/"+tc.name, func(t *testing.T) {
			if m, ok := classifyLane(tc.tool, tc.input, s); ok {
				t.Fatalf("%s %v classified as covered (%q); the hook would refuse work plumb may not do", tc.tool, tc.input, m.plumb)
			}
		})
	}
}

func TestNewLaneScope_NoProjectNoScope(t *testing.T) {
	if _, ok := newLaneScope(""); ok {
		t.Fatal("an empty cwd has a scope")
	}
	if _, ok := newLaneScope("relative/dir"); ok {
		t.Fatal("a relative cwd has a scope")
	}
}

func laneInput(s laneScope, tool, input string) claudeHookInput {
	return claudeHookInput{
		Event: "PreToolUse", SessionID: "sess-1", CWD: s.cwd,
		ToolName: tool, ToolInput: json.RawMessage(input),
	}
}

func laneOutcome(t *testing.T, out map[string]any) string {
	t.Helper()
	if out == nil {
		return "allow"
	}
	h, _ := out["hookSpecificOutput"].(map[string]any)
	if h["hookEventName"] != "PreToolUse" {
		t.Fatalf("hookEventName = %v", h["hookEventName"])
	}
	if h["permissionDecision"] == "deny" {
		if r, _ := h["permissionDecisionReason"].(string); !strings.Contains(r, "plumb lane: use ") {
			t.Fatalf("deny reason %q names no plumb call", r)
		}
		return "deny"
	}
	if c, _ := h["additionalContext"].(string); strings.Contains(c, "plumb lane:") {
		if _, set := h["permissionDecision"]; set {
			t.Fatal("a nudge must not set permissionDecision: allow would skip the user's permission prompt")
		}
		return "nudge"
	}
	t.Fatalf("unrecognised hook output %v", out)
	return ""
}

// The session's first covered call is nudged, later ones refused; a refused
// call retried unchanged goes through; uncovered calls are never touched.
func TestLaneHook_NudgeThenDenyWithRetryEscape(t *testing.T) {
	s := laneProject(t)
	dir := t.TempDir()
	noEnv := func(string) string { return "" }
	step := func(tool, input string) string {
		return laneOutcome(t, laneHookDecision(laneInput(s, tool, input), noEnv, dir))
	}
	want := []struct{ tool, input, outcome string }{
		{"Bash", `{"command":"gh pr list"}`, "allow"},
		{"Bash", `{"command":"cat a.go"}`, "nudge"},
		{"Bash", `{"command":"grep -rn foo ."}`, "deny"},
		{"Bash", `{"command":"grep -rn foo ."}`, "allow"}, // the identical retry
		{"Bash", `{"command":"grep -rn foo ."}`, "deny"},  // the escape is spent
		{"Read", `{"file_path":"/etc/hosts"}`, "allow"},
		{"Read", `{"file_path":"` + filepath.Join(s.root, "a.go") + `"}`, "deny"},
	}
	for i, w := range want {
		if got := step(w.tool, w.input); got != w.outcome {
			t.Fatalf("step %d (%s %s) = %s, want %s", i, w.tool, w.input, got, w.outcome)
		}
	}

	// A subagent has its own state: its first covered call is a nudge.
	sub := laneInput(s, "Bash", `{"command":"cat a.go"}`)
	sub.AgentID = "agent-7"
	if got := laneOutcome(t, laneHookDecision(sub, noEnv, dir)); got != "nudge" {
		t.Fatalf("a subagent's first covered call = %s, want nudge", got)
	}
}

// Two refused calls retried in turn (or in parallel) each get through on
// their one retry: the refusals are remembered as a set, not one slot that
// the other call overwrote (found in review: A,B,A,B was denied forever).
func TestLaneHook_InterleavedRetriesEachGetThrough(t *testing.T) {
	s := laneProject(t)
	dir := t.TempDir()
	noEnv := func(string) string { return "" }
	step := func(input string) string {
		return laneOutcome(t, laneHookDecision(laneInput(s, "Bash", input), noEnv, dir))
	}
	a, b := `{"command":"cat a.go"}`, `{"command":"grep -rn foo ."}`
	for i, w := range []struct{ input, outcome string }{
		{a, "nudge"}, {a, "deny"}, {b, "deny"}, {a, "allow"}, {b, "allow"},
	} {
		if got := step(w.input); got != w.outcome {
			t.Fatalf("step %d (%s) = %s, want %s", i, w.input, got, w.outcome)
		}
	}

	// The set is bounded: the oldest refusal falls out first.
	for i := range laneDeniedKeep + 1 {
		step(fmt.Sprintf(`{"command":"cat f%d.go"}`, i))
	}
	if got := step(`{"command":"cat f0.go"}`); got != "deny" {
		t.Fatalf("the oldest of %d refusals was still remembered: %s", laneDeniedKeep+1, got)
	}
	if got := step(fmt.Sprintf(`{"command":"cat f%d.go"}`, laneDeniedKeep)); got != "allow" {
		t.Fatalf("the newest refusal was forgotten: %s", got)
	}
}

func TestLaneHook_FailsOpen(t *testing.T) {
	s := laneProject(t)
	dir := t.TempDir()
	off := func(k string) string {
		if k == laneKillSwitch {
			return "off"
		}
		return ""
	}
	cat := laneInput(s, "Bash", `{"command":"cat a.go"}`)
	if out := laneHookDecision(cat, off, dir); out != nil {
		t.Fatalf("%s=off still answered: %v", laneKillSwitch, out)
	}
	noEnv := func(string) string { return "" }
	bad := laneInput(s, "Bash", `[1]`)
	if out := laneHookDecision(bad, noEnv, dir); out != nil {
		t.Fatalf("a non-object tool_input got an answer: %v", out)
	}
	other := cat
	other.Event = "PostToolUse"
	if out := laneHookDecision(other, noEnv, dir); out != nil {
		t.Fatalf("a PostToolUse event got an answer: %v", out)
	}
	// Without state (no cache dir) the hook can only nudge, never refuse.
	for range 3 {
		if got := laneOutcome(t, laneHookDecision(cat, noEnv, "")); got != "nudge" {
			t.Fatalf("stateless outcome = %s, want nudge", got)
		}
	}
}

func TestRunLaneHook_WritesOneJSONDocumentOrNothing(t *testing.T) {
	s := laneProject(t)
	noEnv := func(string) string { return "" }
	var out bytes.Buffer
	runLaneHook(laneInput(s, "Bash", `{"command":"gh pr list"}`), noEnv, t.TempDir(), &out)
	if out.Len() != 0 {
		t.Fatalf("an uncovered call wrote %q", out.String())
	}
	runLaneHook(laneInput(s, "Bash", `{"command":"cat a.go"}`), noEnv, t.TempDir(), &out)
	var doc map[string]any
	if err := json.Unmarshal(out.Bytes(), &doc); err != nil {
		t.Fatalf("stdout is not one JSON document: %q", out.String())
	}
}

// panicWriter panics on every write: a stand-in for any bug inside the hook.
type panicWriter struct{}

func (panicWriter) Write([]byte) (int, error) { panic("boom") }

// A panic inside the hook is swallowed, so it fails open instead of exiting 2,
// which Claude Code would read as a block (found in review).
func TestRunLaneHook_PanicFailsOpen(t *testing.T) {
	s := laneProject(t)
	defer func() {
		if r := recover(); r != nil {
			t.Fatalf("the hook let a panic out: %v", r)
		}
	}()
	runLaneHook(laneInput(s, "Bash", `{"command":"cat a.go"}`), func(string) string { return "" }, t.TempDir(), panicWriter{})
}
