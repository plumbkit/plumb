package cli

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/plumbkit/plumb/internal/memory"
)

// auditWorkspace is a git repository whose src/app.go changed on 2026-03-01,
// with one memory dated before that (stale), one dated after (fresh) and one
// that names nothing (vague). Its git environment is isolated from the
// developer's: every inherited GIT_* variable is cleared, signing is off and the
// global configuration is /dev/null.
func auditWorkspace(t *testing.T) string {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not on PATH")
	}
	for _, kv := range os.Environ() {
		if name, _, ok := strings.Cut(kv, "="); ok && strings.HasPrefix(name, "GIT_") {
			t.Setenv(name, "")
			if err := os.Unsetenv(name); err != nil {
				t.Fatal(err)
			}
		}
	}
	for k, v := range map[string]string{
		"GIT_CONFIG_GLOBAL": os.DevNull, "GIT_CONFIG_NOSYSTEM": "1",
		"GIT_AUTHOR_NAME": "Fixture", "GIT_AUTHOR_EMAIL": "f@example.com",
		"GIT_COMMITTER_NAME": "Fixture", "GIT_COMMITTER_EMAIL": "f@example.com",
	} {
		t.Setenv(k, v)
	}
	ws := filepath.Join(t.TempDir(), "ws")
	run := func(date string, args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-c", "commit.gpgsign=false"}, args...)...)
		cmd.Dir = ws
		cmd.Env = append(os.Environ(), "GIT_AUTHOR_DATE="+date, "GIT_COMMITTER_DATE="+date)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	put := func(rel, content string) {
		t.Helper()
		full := filepath.Join(ws, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	put("src/app.go", "package src\n")
	run("2026-01-10T12:00:00Z", "init", "-q", "-b", "main")
	run("2026-01-10T12:00:00Z", "add", "src")
	run("2026-01-10T12:00:00Z", "commit", "-q", "-m", "add app")
	put("src/app.go", "package src\n\nfunc App() {}\n")
	run("2026-03-01T12:00:00Z", "add", "src")
	run("2026-03-01T12:00:00Z", "commit", "-q", "-m", "change app")
	hdr := func(modified string) string {
		return "---\nmetadata:\n  type: project\n  modified: " + modified + "\n---\n\n"
	}
	put(".plumb/memories/stale.md", hdr("2026-02-01T00:00:00Z")+"`src/app.go` holds the app.\n")
	put(".plumb/memories/fresh.md", hdr("2026-04-01T00:00:00Z")+"`src/app.go` holds the app.\n")
	put(".plumb/memories/vague.md", hdr("2026-04-01T00:00:00Z")+"Nothing code-like in here.\n")
	return ws
}

// runAudit runs `plumb memory audit` with args and returns stdout and stderr.
func runAudit(t *testing.T, args ...string) (stdout, stderr string, err error) {
	t.Helper()
	cmd := newMemoryCmd()
	var out, errOut bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&errOut)
	cmd.SetArgs(append([]string{"audit"}, args...))
	err = cmd.Execute()
	return out.String(), errOut.String(), err
}

func TestMemoryAuditCmd_JSONShape(t *testing.T) {
	ws := auditWorkspace(t)
	out, _, err := runAudit(t, "--workspace", ws, "--json")
	if err != nil {
		t.Fatal(err)
	}
	var rep map[string]any
	if err := json.Unmarshal([]byte(out), &rep); err != nil {
		t.Fatalf("--json must print one JSON document: %v\n%s", err, out)
	}
	for _, k := range []string{"workspace", "git", "sources", "counts", "entries", "limits"} {
		if _, ok := rep[k]; !ok {
			t.Errorf("report lacks %q", k)
		}
	}
	counts := rep["counts"].(map[string]any)
	for _, v := range memory.Verdicts {
		if _, ok := counts[string(v)]; !ok {
			t.Errorf("counts lacks %q: %v", v, counts)
		}
	}
	if counts["suspect"] != 1.0 || counts["ok"] != 1.0 || counts["undetermined"] != 1.0 {
		t.Errorf("counts = %v, want one suspect, one ok, one undetermined", counts)
	}
	entries := rep["entries"].([]any)
	order := make([]string, 0, len(entries))
	for _, e := range entries {
		m := e.(map[string]any)
		order = append(order, m["verdict"].(string)+":"+m["name"].(string))
		for _, k := range []string{"name", "source", "verdict", "kind", "kind_source", "role", "baseline", "baseline_source", "anchors"} {
			if _, ok := m[k]; !ok {
				t.Errorf("entry %v lacks %q", m["name"], k)
			}
		}
	}
	if strings.Join(order, ",") != "suspect:stale,undetermined:vague,ok:fresh" {
		t.Errorf("entries must be worst first, then by name: %v", order)
	}
	stale := entries[0].(map[string]any)["anchors"].([]any)[0].(map[string]any)
	if stale["state"] != "changed" || stale["commits"] != 1.0 || stale["last"].(map[string]any)["subject"] != "change app" {
		t.Errorf("anchor = %v", stale)
	}
	if rep["git"] != "ok" || rep["limits"] == nil {
		t.Errorf("git = %v, limits = %v", rep["git"], rep["limits"])
	}
}

func TestMemoryAuditCmd_SameBytesEveryRun(t *testing.T) {
	ws := auditWorkspace(t)
	for _, flags := range [][]string{{"--json"}, {"--brief"}, {}} {
		first, _, err := runAudit(t, append([]string{"--workspace", ws}, flags...)...)
		if err != nil {
			t.Fatal(err)
		}
		second, _, err := runAudit(t, append([]string{"--workspace", ws}, flags...)...)
		if err != nil {
			t.Fatal(err)
		}
		if first != second || first == "" {
			t.Errorf("flags %v: two runs must print the same non-empty bytes:\n%s\n----\n%s", flags, first, second)
		}
	}
}

func TestMemoryAuditCmd_BriefIsNamesOnly(t *testing.T) {
	ws := auditWorkspace(t)
	out, errOut, err := runAudit(t, "--workspace", ws, "--brief")
	if err != nil {
		t.Fatal(err)
	}
	if out != "stale\n" {
		t.Errorf("--brief prints one name per flagged memory and nothing else, got %q", out)
	}
	if !strings.Contains(errOut, "1 memory is undetermined") {
		t.Errorf("what --brief leaves out must be said on stderr, got %q", errOut)
	}
	// Control: nothing flagged and nothing undetermined prints nothing at all.
	if err := os.Remove(filepath.Join(ws, ".plumb/memories/stale.md")); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(ws, ".plumb/memories/vague.md")); err != nil {
		t.Fatal(err)
	}
	out, errOut, err = runAudit(t, "--workspace", ws, "--brief")
	if err != nil || out != "" || errOut != "" {
		t.Errorf("a clean audit is silent: out %q err %q (%v)", out, errOut, err)
	}
}

func TestMemoryAuditCmd_TextReport(t *testing.T) {
	ws := auditWorkspace(t)
	out, _, err := runAudit(t, "--workspace", ws)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"1 suspect, 0 unresolved, 0 ambiguous, 1 undetermined, 1 ok",
		"SUSPECT (1)", "UNDETERMINED (1)", "OK (1)",
		"changed      file src/app.go: 1 commit since",
		"no anchors found in the text",
		"What this could not determine:",
		"History: ok",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("text report lacks %q:\n%s", want, out)
		}
	}
	if strings.Index(out, "SUSPECT") > strings.Index(out, "UNDETERMINED") || strings.Index(out, "UNDETERMINED") > strings.Index(out, "OK (1)") {
		t.Errorf("verdict groups must run suspect, undetermined, ok:\n%s", out)
	}
}

func TestMemoryAuditCmd_JSONAndBriefExclude(t *testing.T) {
	ws := auditWorkspace(t)
	if _, _, err := runAudit(t, "--workspace", ws, "--json", "--brief"); err == nil {
		t.Error("--json and --brief cannot be combined")
	}
}

func TestMemoryAuditCmd_ClientClaudeCodeAddsItsDirectory(t *testing.T) {
	ws := auditWorkspace(t)
	cfg := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", cfg)
	dir := filepath.Join(cfg, "projects", memory.ClaudeProjectSlug(cliPath(ws)), "memory")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	body := "---\nmetadata:\n  type: project\n  modified: 2026-02-01T00:00:00Z\n---\n`src/app.go`\n"
	if err := os.WriteFile(filepath.Join(dir, "from-claude.md"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}

	out, _, err := runAudit(t, "--workspace", ws, "--client", "claude-code", "--json")
	if err != nil {
		t.Fatal(err)
	}
	var rep memory.AuditReport
	if err := json.Unmarshal([]byte(out), &rep); err != nil {
		t.Fatal(err)
	}
	if len(rep.Sources) != 2 || rep.Sources[1].Label != "claude-code" || rep.Sources[1].Dir != dir || rep.Sources[1].Memories != 1 {
		t.Errorf("--client claude-code adds the project's Claude Code directory beside the workspace's: %+v", rep.Sources)
	}
	var found bool
	for _, e := range rep.Entries {
		if e.Name == "from-claude" && e.Source == "claude-code" && e.Verdict == memory.VerdictSuspect {
			found = true
		}
	}
	if !found {
		t.Errorf("the Claude Code memory must be audited against the workspace's history: %+v", rep.Entries)
	}

	// Control: without --client the directory is not read.
	out, _, err = runAudit(t, "--workspace", ws, "--json")
	if err != nil || strings.Contains(out, "from-claude") {
		t.Errorf("without --client the Claude directory is left alone (%v)", err)
	}
}

func TestMemoryAuditCmd_DirAndFlagErrors(t *testing.T) {
	ws := auditWorkspace(t)
	other := t.TempDir()
	body := "---\nmetadata:\n  modified: 2026-02-01T00:00:00Z\n---\n`src/app.go`\n"
	if err := os.WriteFile(filepath.Join(other, "elsewhere.md"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	out, _, err := runAudit(t, "--workspace", ws, "--dir", other, "--brief")
	if err != nil || out != "elsewhere\n" {
		t.Errorf("--dir replaces the default directory: %q (%v)", out, err)
	}
	for _, args := range [][]string{
		{"--dir", filepath.Join(other, "nope")},
		{"--client", "no-such-client"},
		{"--since", "yesterday-ish"},
	} {
		if _, _, err := runAudit(t, append([]string{"--workspace", ws}, args...)...); err == nil {
			t.Errorf("%v must be refused", args)
		}
	}
	if _, _, err := runAudit(t, "--workspace", ws, "--since", "2026-03-10", "--brief"); err != nil {
		t.Errorf("a date is a valid --since: %v", err)
	}
	// --since is a floor: stale's only change is on 2026-03-01, before it.
	if out, _, _ := runAudit(t, "--workspace", ws, "--since", "2026-03-10", "--brief"); strings.Contains(out, "stale") {
		t.Errorf("--since after the change leaves nothing to flag: %q", out)
	}
	if out, _, _ := runAudit(t, "--workspace", ws, "--since", "2026-02-15", "--brief"); !strings.Contains(out, "stale") {
		t.Errorf("control: --since before the change still flags it: %q", out)
	}
}

func TestClaudeCodeMemoryDir(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	got, err := claudeCodeMemoryDir("/Users/x/proj")
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(home, ".claude", "projects", "-Users-x-proj", "memory"); got != want {
		t.Errorf("claudeCodeMemoryDir = %q, want %q", got, want)
	}
	t.Setenv("CLAUDE_CONFIG_DIR", "/cfg")
	if got, _ := claudeCodeMemoryDir("/Users/x/proj"); got != filepath.Join("/cfg", "projects", "-Users-x-proj", "memory") {
		t.Errorf("CLAUDE_CONFIG_DIR must relocate it: %q", got)
	}
}
