package termout

import (
	"os"

	"github.com/charmbracelet/x/term"
)

// StdoutIsTerminal reports whether stdout is an interactive terminal.
// term.IsTerminal rather than a ModeCharDevice stat, which also counts
// /dev/null — a character device, but never a terminal.
func StdoutIsTerminal() bool {
	return term.IsTerminal(os.Stdout.Fd())
}

// StdinIsTerminal reports whether stdin is an interactive terminal rather than
// a pipe, file, or /dev/null — the last is a character device, so the
// ModeCharDevice heuristic it replaced counted it as a terminal.
func StdinIsTerminal() bool {
	return term.IsTerminal(os.Stdin.Fd())
}
