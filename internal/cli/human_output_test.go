package cli

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/plumbkit/plumb/internal/daemons"
	"github.com/plumbkit/plumb/internal/stats"
	"github.com/plumbkit/plumb/internal/termout"
	"github.com/plumbkit/plumb/internal/testkit"
	"github.com/plumbkit/plumb/internal/toolerror"
	"github.com/plumbkit/plumb/internal/tui"
)

// esc starts every escape sequence lipgloss writes.
const esc = "\x1b["

// A writer that is not a terminal gets no escapes at all: help, the logo and
// the error diagnostic, the three outputs an agent reads through a pipe.
func TestColourOut_PipedOutputHasNoEscapes(t *testing.T) {
	t.Setenv("CLICOLOR_FORCE", "")
	t.Setenv("TTY_FORCE", "")
	t.Setenv("NO_COLOR", "")
	// The help path applies the configured theme: keep it off the user's
	// config and put the package theme back for the tests after this one.
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	origTheme, origName := tui.ActiveTheme, tui.ActiveThemeName
	t.Cleanup(func() {
		tui.ActiveTheme, tui.ActiveThemeName = origTheme, origName
		tui.RebuildStyles()
	})

	var help bytes.Buffer
	restartCmd.SetOut(&help)
	t.Cleanup(func() { restartCmd.SetOut(nil) })
	rootCmd.HelpFunc()(restartCmd, nil)
	if !strings.Contains(help.String(), "Usage:") {
		t.Fatalf("help did not reach the command's writer: %q", help.String())
	}
	if strings.Contains(help.String(), esc) {
		t.Errorf("help to a non-terminal carries escapes: %q", help.String())
	}

	var logo bytes.Buffer
	termout.ResetLogo()
	termout.PrintLogoTo(&logo)
	if !strings.Contains(logo.String(), "╭") || strings.Contains(logo.String(), esc) {
		t.Errorf("logo to a buffer: want the banner without escapes, got %q", logo.String())
	}

	var diag bytes.Buffer
	printCLIDiagnostic(&diag, cliDiagnostic{Kind: "error", Title: "error", Body: "refused"})
	if !strings.Contains(diag.String(), "refused") || strings.Contains(diag.String(), esc) {
		t.Errorf("diagnostic to a buffer: want the text without escapes, got %q", diag.String())
	}
}

// TestOutPrint_HumanCommandsPrintPlainTextIntoAPipe covers this: the
// human-output commands print through termout.Print*, so an agent running one in
// its shell reads text, not 24-bit escapes. hooks status is the live case the
// card recorded ("\x1b[38;2;123;142;166m● Notes\x1b[m" into `| tail`). The
// forced-terminal half is the positive control: the same calls keep their
// escapes on a terminal, so the absence is termout.Writer's doing. testkit.CaptureStdout
// (stats_test.go) swaps os.Stdout for a pipe, which is not a terminal.
func TestOutPrint_HumanCommandsPrintPlainTextIntoAPipe(t *testing.T) {
	render := func() {
		r := newHookReport()
		r.unregistered(hooksTarget{name: "claude-code"}, "/tmp/settings.json")
		r.note("a note")
		r.render(nil, nil)
		termout.Print(tui.HintStyle.Render("p"))
		termout.Printf("%s\n", tui.MutedStyle.Render("f"))
	}

	t.Setenv("CLICOLOR_FORCE", "")
	t.Setenv("TTY_FORCE", "")
	t.Setenv("NO_COLOR", "")
	plain := testkit.CaptureStdout(t, render)
	if !strings.Contains(plain, "● Notes") || !strings.Contains(plain, "a note") {
		t.Fatalf("hooks status output did not reach stdout: %q", plain)
	}
	if strings.Contains(plain, esc) {
		t.Errorf("human output into a pipe carries escapes: %q", plain)
	}

	t.Setenv("TTY_FORCE", "1")
	t.Setenv("TERM", "xterm-256color")
	t.Setenv("COLORTERM", "truecolor")
	if styled := testkit.CaptureStdout(t, render); !strings.Contains(styled, "38;2;") {
		t.Errorf("on a terminal the same output must keep its colour: %q", styled)
	}
}

// The two writers that take an io.Writer rather than going through termout.Print
// must also strip styling when that writer is not a terminal: a bytes.Buffer is
// one. Without termout.Writer both emit lipgloss escapes.
func TestColourOut_WriterTakingPrintersArePlainIntoAPipe(t *testing.T) {
	t.Setenv("NO_COLOR", "")
	t.Setenv("CLICOLOR_FORCE", "")

	var census bytes.Buffer
	report := daemons.Report{
		Authority: "/data/plumb/daemon.authority.lock",
		Daemons: []daemons.Daemon{{
			PID: 4242, PPID: 1, Start: time.Date(2026, 10, 12, 13, 32, 10, 0, time.UTC),
			Executable: "/opt/homebrew/bin/plumb", Argv: "plumb daemon",
			Identity: daemons.IdentityAuthority, HoldsAuthority: true,
		}},
	}
	printDaemonCensus(&census, report, report.Verdict(), nil)
	if !strings.Contains(census.String(), "4242") || strings.ContainsRune(census.String(), '\x1b') {
		t.Errorf("census into a pipe must be plain text with the table:\n%q", census.String())
	}

	db := failuresDB(t, stats.Call{
		Tool: "git", ClientName: "claude-code", ClientVersion: "1.0",
		ErrorKind: toolerror.KindGitPolicy, RemediationClass: toolerror.ClassEnablePolicy,
	})
	var failures bytes.Buffer
	if err := printStatsFailures(&failures, db, stats.Filter{Workspace: "/w"}, statsView{workspace: "/w"}); err != nil {
		t.Fatal(err)
	}
	if failures.Len() == 0 || strings.ContainsRune(failures.String(), '\x1b') {
		t.Errorf("stats failures into a pipe must be plain text:\n%q", failures.String())
	}
}
