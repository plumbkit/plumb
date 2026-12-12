package cli

// Tests of what `plumb memory audit` refuses, tolerates and neutralises: a
// --since in the future, a memory file it cannot read, and a terminal escape in
// anything it prints.

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/plumbkit/plumb/internal/memory"
)

// runAuditAt is runAudit under a pinned clock.
func runAuditAt(t *testing.T, now time.Time, args ...string) (stdout, stderr string, err error) {
	t.Helper()
	cmd := newMemoryCmdWithClock(func() time.Time { return now })
	var out, errOut bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&errOut)
	cmd.SetArgs(append([]string{"audit"}, args...))
	err = cmd.Execute()
	return out.String(), errOut.String(), err
}

func TestMemoryAuditCmd_SinceInTheFutureIsRefused(t *testing.T) {
	ws := auditWorkspace(t)
	now := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)

	for _, since := range []string{"2099-01-01", "2026-06-02", "2026-06-01T00:00:01Z"} {
		out, _, err := runAuditAt(t, now, "--workspace", ws, "--since", since, "--json")
		if err == nil || !strings.Contains(err.Error(), "--since") || !strings.Contains(err.Error(), "in the future") {
			t.Errorf("--since %s is after now and must be refused with a clear error, got %v", since, err)
		}
		if strings.Contains(out, `"entries"`) || strings.Contains(out, "Memory audit of") {
			t.Errorf("a refused run prints no report, got %q", out)
		}
	}
	// Control: the same flag on the instant now, a past date and an age all run.
	for _, since := range []string{"2026-06-01", "2026-01-01", "30d"} {
		if _, _, err := runAuditAt(t, now, "--workspace", ws, "--since", since, "--json"); err != nil {
			t.Errorf("--since %s is not in the future and must run: %v", since, err)
		}
	}
}

func TestMemoryAuditCmd_AnUnreadableMemoryDoesNotFailTheRun(t *testing.T) {
	ws := auditWorkspace(t)
	dir := filepath.Join(ws, ".plumb", "memories")
	if err := os.Symlink(filepath.Join(ws, "gone.md"), filepath.Join(dir, "dangling.md")); err != nil {
		t.Skipf("cannot make a symlink here: %v", err)
	}
	for _, mode := range [][]string{{}, {"--json"}, {"--brief"}} {
		out, errOut, err := runAudit(t, append([]string{"--workspace", ws}, mode...)...)
		if err != nil {
			t.Fatalf("%v: one unreadable file must not fail the run: %v", mode, err)
		}
		if len(mode) == 0 && (!strings.Contains(out, "dangling.md (no such file or directory)") || !strings.Contains(out, "1 unreadable")) {
			t.Errorf("the text report must name the file and its cause:\n%s", out)
		}
		if len(mode) == 1 && mode[0] == "--json" {
			var rep memory.AuditReport
			if err := json.Unmarshal([]byte(out), &rep); err != nil {
				t.Fatal(err)
			}
			if rep.Counts[memory.VerdictSuspect] != 1 || rep.Sources[0].Unreadable != 1 {
				t.Errorf("the readable memories are still audited and the bad one counted: %v %+v", rep.Counts, rep.Sources[0])
			}
		}
		if len(mode) == 1 && mode[0] == "--brief" && strings.TrimSpace(out) != "stale" {
			t.Errorf("brief names the flagged memory only, got %q (stderr %q)", out, errOut)
		}
	}
}

// --brief prints names and nothing else on stdout, so what it leaves out has to
// go to stderr: a run over a directory of unreadable files must not look clean.
func TestMemoryAuditCmd_BriefSaysWhenFilesWereUnreadable(t *testing.T) {
	ws := auditWorkspace(t)
	dir := filepath.Join(ws, ".plumb", "memories")

	// Control, the other direction: nothing unreadable, nothing said about it.
	out, errOut, err := runAudit(t, "--workspace", ws, "--brief")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(errOut, "could not be read") {
		t.Errorf("no unreadable file, no note about one: %q", errOut)
	}
	if !strings.Contains(errOut, "1 memory is undetermined") {
		t.Errorf("the undetermined note stays: %q", errOut)
	}

	for i, want := range []string{
		"1 memory file could not be read and was left out (not listed; run without --brief for which)",
		"2 memory files could not be read and were left out (not listed; run without --brief for which)",
	} {
		if err := os.Symlink(filepath.Join(ws, "gone"), filepath.Join(dir, "dangling-"+strconv.Itoa(i)+".md")); err != nil {
			t.Skipf("cannot make a symlink here: %v", err)
		}
		out2, errOut2, err := runAudit(t, "--workspace", ws, "--brief")
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(errOut2, want+"\n") {
			t.Errorf("stderr must say what was left out (%q), got %q", want, errOut2)
		}
		if out2 != out {
			t.Errorf("stdout is names only, and an unreadable file adds none: %q vs %q", out2, out)
		}
	}
}

// hostileReport has a terminal escape in every string a report holds.
func hostileReport() memory.AuditReport {
	const (
		esc  = "\x1b[2J\x1b]52;c;QUJD\x07"
		cr   = "a\rb"
		nl   = "forged\nline"
		c1   = "x\u009b31my"
		bidi = "gpj.\u202eexe\u2066x"
		bad  = "bad\xffbyte"
		want = "clean"
	)
	last := &memory.CommitRef{Hash: "abc" + esc, Date: "2026-01-01" + esc, Subject: "fix " + esc}
	return memory.AuditReport{
		Workspace: "/ws" + esc, Git: "git said " + esc,
		Sources: []memory.AuditSource{{Label: "src" + esc, Dir: "/d" + esc, Memories: 1}},
		Counts:  map[memory.Verdict]int{memory.VerdictSuspect: 1, memory.VerdictUnresolved: 1},
		Limits:  []string{"limit " + esc},
		Entries: []memory.AuditEntry{
			{
				Name: "name" + esc, Source: "src" + esc, Verdict: memory.VerdictSuspect, Reason: "reason " + esc,
				Kind: memory.KindState, KindSource: "type", Role: memory.RoleSubject,
				Baseline: "2026-01-01T00:00:00Z", BaselineSource: "from " + esc,
				Anchors: []memory.AnchorResult{{
					Kind: memory.AnchorFile, Ref: "ref" + esc, Role: memory.RoleSubject, State: memory.StateChanged,
					Path: "path" + esc, Commits: 1, Last: last, Candidates: []string{"cand" + esc, cr, nl, c1, bad, bidi}, Note: "note " + esc,
				}},
				Routing: []memory.RoutingIssue{{Glob: "glob" + esc, Cause: memory.CauseWrongRoot, Suggest: "sug" + esc}},
			},
			{Name: "unresolved:" + nl, Source: "s", Verdict: memory.VerdictUnresolved, Kind: memory.KindState, Role: memory.RoleSubject, Baseline: "2026-01-01T00:00:00Z"},
			{Name: "photo" + bidi, Source: "s", Verdict: memory.VerdictUnresolved, Kind: memory.KindState, Role: memory.RoleSubject, Baseline: "2026-01-01T00:00:00Z"},
			{Name: want, Source: "s", Verdict: memory.VerdictOK, Kind: memory.KindState, Role: memory.RoleSubject, Baseline: "2026-01-01T00:00:00Z"},
		},
	}
}

// unsafeForTerminal reports why s must not reach a terminal, or "".
func unsafeForTerminal(s string) string {
	for _, r := range s {
		switch {
		case r == '\x1b', r == '\x07', r == '\r', r == 0x7f, r >= 0x80 && r <= 0x9f:
			return "control character " + strconv.QuoteRune(r)
		case r >= 0x202a && r <= 0x202e, r >= 0x2066 && r <= 0x2069:
			return "bidirectional control " + strconv.QuoteRune(r)
		}
	}
	return ""
}

func TestMemoryAuditRender_TerminalEscapesAreShownNotRun(t *testing.T) {
	rep := hostileReport()

	var text, brief, briefErr bytes.Buffer
	if err := renderMemoryAuditText(&text, rep); err != nil {
		t.Fatal(err)
	}
	if err := renderMemoryAuditBrief(&brief, &briefErr, rep); err != nil {
		t.Fatal(err)
	}
	for name, out := range map[string]string{"text": text.String(), "brief": brief.String(), "brief stderr": briefErr.String()} {
		if why := unsafeForTerminal(out); why != "" {
			t.Errorf("%s output carries a %s that a terminal would act on:\n%q", name, why, out)
		}
	}
	if !strings.Contains(text.String(), "name^[[2J^[]52;c;QUJD^G") {
		t.Errorf("an escape is shown in caret notation, not dropped: %q", text.String())
	}
	if !strings.Contains(text.String(), "unresolved:forged^Jline") || strings.Contains(text.String(), "\nline") {
		t.Errorf("a newline in a name must not start a line of its own: %q", text.String())
	}
	if lines := strings.Split(strings.TrimSpace(brief.String()), "\n"); len(lines) != 3 {
		t.Errorf("brief is one line per flagged memory (three), got %d: %q", len(lines), brief.String())
	}
	// A bidirectional override in a name would show it reordered ("photo" + "gpj.exe"
	// can read "photoexe.jpg"); it is replaced, as the C1 controls are.
	if want := "photogpj.\ufffdexe\ufffdx"; !strings.Contains(text.String(), want) || !strings.Contains(brief.String(), want) {
		t.Errorf("a bidi override in a name is replaced, not shown: %q", text.String())
	}

	// Controls: a clean name is printed as it is, the report passed in is not
	// altered, and JSON keeps the real bytes (encoding/json escapes them itself).
	if !strings.Contains(text.String(), "  clean\n") {
		t.Errorf("a name with nothing to neutralise is unchanged: %q", text.String())
	}
	if !strings.Contains(rep.Entries[0].Name, "\x1b") {
		t.Errorf("rendering must not edit the caller's report")
	}
	var js bytes.Buffer
	if err := writeMemoryAudit(&js, &bytes.Buffer{}, rep, memoryAuditOptions{asJSON: true}); err != nil {
		t.Fatal(err)
	}
	if strings.ContainsRune(js.String(), '\x1b') {
		t.Errorf("JSON must escape control characters itself")
	}
	var back memory.AuditReport
	if err := json.Unmarshal(js.Bytes(), &back); err != nil || back.Entries[0].Name != rep.Entries[0].Name {
		t.Errorf("JSON keeps the real name: %v %q", err, back.Entries[0].Name)
	}
}

func TestMemoryAuditCmd_AMemoryNamedWithAnEscapeIsNotRunByThePrinter(t *testing.T) {
	ws := auditWorkspace(t)
	name := "x\x1b[2Jy"
	hdr := "---\nmetadata:\n  type: project\n  modified: 2026-02-01T00:00:00Z\n---\n\n`src/app.go` holds the app.\n"
	if err := os.WriteFile(filepath.Join(ws, ".plumb", "memories", name+".md"), []byte(hdr), 0o644); err != nil {
		t.Skipf("this file system will not hold that name: %v", err)
	}
	for _, mode := range []string{"--brief", ""} {
		args := []string{"--workspace", ws}
		if mode != "" {
			args = append(args, mode)
		}
		out, _, err := runAudit(t, args...)
		if err != nil {
			t.Fatal(err)
		}
		if why := unsafeForTerminal(out); why != "" {
			t.Errorf("%q: a file name with an escape reached the terminal (%s): %q", mode, why, out)
		}
		if !strings.Contains(out, "x^[[2Jy") {
			t.Errorf("%q: the name is shown in caret notation: %q", mode, out)
		}
	}
}
