package cli

import (
	"io"
	"os"

	"github.com/charmbracelet/colorprofile"
)

// colourOut wraps w so styled text degrades to what w can show. Lip Gloss v2
// always renders full 24-bit escapes and leaves downsampling to the writer;
// written straight to a pipe, `plumb --help | grep restart` handed an agent
// `\x1b[1;38;2;…m  restart  \x1b[m`, costing tokens and breaking the grep
// (PLAN-602). colorprofile strips every escape when w is not a terminal,
// drops colour under NO_COLOR (no-color.org) and honours CLICOLOR_FORCE.
func colourOut(w io.Writer) io.Writer {
	return colorprofile.NewWriter(w, os.Environ())
}

// isPipedFile reports whether w is a file colorprofile would treat as no
// terminal: a banner written there is decoration nobody sees, read by a
// script or an agent's shell. It is colorprofile's own test, so the escapes
// colourOut strips and the banner agree: TTY_FORCE or CLICOLOR_FORCE brings
// both back, TERM=dumb drops both. Any other writer (a test's buffer) is not
// a pipe.
func isPipedFile(w io.Writer) bool {
	f, ok := w.(*os.File)
	return ok && colorprofile.Detect(f, os.Environ()) == colorprofile.NoTTY
}
