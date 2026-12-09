package cli

import (
	"bytes"
	"fmt"
	"os"
	"strings"
	"testing"

	"charm.land/lipgloss/v2"

	"github.com/plumbkit/plumb/internal/tui"
)

const esc = "\x1b["

// The positive control for every absence check below: forced colour keeps the
// escapes through colourOut, so "no escapes" means colourOut stripped them,
// not that nothing was styled.
func TestColourOut_ForcedColourKeepsEscapes(t *testing.T) {
	// TTY_FORCE is colorprofile's stand-in for a terminal, so this walks the
	// path a real terminal takes, NO_COLOR included.
	t.Setenv("NO_COLOR", "")
	t.Setenv("CLICOLOR_FORCE", "")
	t.Setenv("TTY_FORCE", "1")
	t.Setenv("TERM", "xterm-256color")
	t.Setenv("COLORTERM", "truecolor")
	styled := lipgloss.NewStyle().Foreground(lipgloss.Color("#7B8EA6")).Bold(true).Render("x")
	var buf bytes.Buffer
	fmt.Fprint(colourOut(&buf), styled)
	if !strings.Contains(buf.String(), "38;2;") {
		t.Fatalf("forced colour lost its escapes: %q", buf.String())
	}

	// NO_COLOR drops the colour even when forced; text attributes may stay.
	// Any non-empty value counts (no-color.org), not only a boolean.
	for _, v := range []string{"1", "yes", "anything"} {
		t.Setenv("NO_COLOR", v)
		buf.Reset()
		fmt.Fprint(colourOut(&buf), styled)
		if strings.Contains(buf.String(), "38;") {
			t.Errorf("NO_COLOR=%s kept a colour escape: %q", v, buf.String())
		}
	}
}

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
	printLogo(&logo)
	if !strings.Contains(logo.String(), "╭") || strings.Contains(logo.String(), esc) {
		t.Errorf("logo to a buffer: want the banner without escapes, got %q", logo.String())
	}

	var diag bytes.Buffer
	printCLIDiagnostic(&diag, cliDiagnostic{Kind: "error", Title: "error", Body: "refused"})
	if !strings.Contains(diag.String(), "refused") || strings.Contains(diag.String(), esc) {
		t.Errorf("diagnostic to a buffer: want the text without escapes, got %q", diag.String())
	}
}

// TestOutPrint_HumanCommandsPrintPlainTextIntoAPipe covers PLAN-607: the
// human-output commands print through outPrint*, so an agent running one in
// its shell reads text, not 24-bit escapes. hooks status is the live case the
// card recorded ("\x1b[38;2;123;142;166m● Notes\x1b[m" into `| tail`). The
// forced-terminal half is the positive control: the same calls keep their
// escapes on a terminal, so the absence is colourOut's doing. captureStdout
// (stats_test.go) swaps os.Stdout for a pipe, which is not a terminal.
func TestOutPrint_HumanCommandsPrintPlainTextIntoAPipe(t *testing.T) {
	render := func() {
		r := newHookReport()
		r.unregistered(hooksTarget{name: "claude-code"}, "/tmp/settings.json")
		r.note("a note")
		r.render(nil, nil)
		outPrint(tui.HintStyle.Render("p"))
		outPrintf("%s\n", tui.MutedStyle.Render("f"))
	}

	t.Setenv("CLICOLOR_FORCE", "")
	t.Setenv("TTY_FORCE", "")
	t.Setenv("NO_COLOR", "")
	plain := captureStdout(t, render)
	if !strings.Contains(plain, "● Notes") || !strings.Contains(plain, "a note") {
		t.Fatalf("hooks status output did not reach stdout: %q", plain)
	}
	if strings.Contains(plain, esc) {
		t.Errorf("human output into a pipe carries escapes: %q", plain)
	}

	t.Setenv("TTY_FORCE", "1")
	t.Setenv("TERM", "xterm-256color")
	t.Setenv("COLORTERM", "truecolor")
	if styled := captureStdout(t, render); !strings.Contains(styled, "38;2;") {
		t.Errorf("on a terminal the same output must keep its colour: %q", styled)
	}
}

// No banner into a pipe; any other writer still gets it.
func TestPrintLogoIfNeeded_SkipsPipes(t *testing.T) {
	t.Setenv("CLICOLOR_FORCE", "")
	t.Setenv("TTY_FORCE", "")
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if !isPipedFile(w) || isPipedFile(&bytes.Buffer{}) {
		t.Fatalf("isPipedFile: pipe %v, buffer %v", isPipedFile(w), isPipedFile(&bytes.Buffer{}))
	}

	saved := logoPrinted
	t.Cleanup(func() { logoPrinted = saved })
	logoPrinted = false
	printLogoIfNeeded(w)
	_ = w.Close()
	var got bytes.Buffer
	if _, err := got.ReadFrom(r); err != nil {
		t.Fatal(err)
	}
	if got.Len() != 0 {
		t.Errorf("banner written into a pipe: %q", got.String())
	}
	if !logoPrinted {
		t.Error("a skipped banner must count as printed, or a later call to another writer repeats the decision")
	}

	logoPrinted = false
	var buf bytes.Buffer
	printLogoIfNeeded(&buf)
	if buf.Len() == 0 {
		t.Error("no banner to a non-file writer")
	}

	// A forced terminal is not a pipe: the banner and the escapes agree.
	// TERM too: with none set (a launchd daemon), colorprofile counts even a
	// forced terminal as dumb.
	t.Setenv("TTY_FORCE", "1")
	t.Setenv("TERM", "xterm-256color")
	if isPipedFile(w) {
		t.Error("TTY_FORCE did not count the pipe as a terminal")
	}
}
