package termout

import (
	"bytes"
	"fmt"
	"os"
	"strings"
	"testing"

	"charm.land/lipgloss/v2"
)

// The positive control for every absence check below: forced colour keeps the
// escapes through Writer, so "no escapes" means Writer stripped them,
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
	fmt.Fprint(Writer(&buf), styled)
	if !strings.Contains(buf.String(), "38;2;") {
		t.Fatalf("forced colour lost its escapes: %q", buf.String())
	}

	// NO_COLOR drops the colour even when forced; text attributes may stay.
	// Any non-empty value counts (no-color.org), not only a boolean.
	for _, v := range []string{"1", "yes", "anything"} {
		t.Setenv("NO_COLOR", v)
		buf.Reset()
		fmt.Fprint(Writer(&buf), styled)
		if strings.Contains(buf.String(), "38;") {
			t.Errorf("NO_COLOR=%s kept a colour escape: %q", v, buf.String())
		}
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
	PrintLogoTo(w)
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
	PrintLogoTo(&buf)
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
