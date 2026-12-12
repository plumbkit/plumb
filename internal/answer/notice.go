// Package answer owns how a tool result says it was cut: one notice grammar,
// shared by every site that leaves something out.
//
// A cut result that does not say so reads as a complete one, and a reader who
// takes "these are the matches" for "all the matches" draws a conclusion the
// data does not support. Before this package each cut site worded its own
// notice, put it wherever was convenient (the last line of a 119 KB response,
// the third line after a redirect note) and named a remedy in its own terms.
// Lead is the line that goes first and changes how everything below it is read;
// Tail is the short copy for the reader who reached the end.
//
// The grammar is deliberately greppable:
//
//	⚠ TRUNCATED — 108 of 271+ hits shown (9.5 KiB of 22.3 KiB). More: none kept; re-run with max_results=N. Narrow: glob, path, pattern.
//
// matches ^⚠ TRUNCATED — (\d+) of (\d+)(\+?) (\w+) shown at the start of a line,
// whatever the site. The marker, the count and the remedy are always present.
//
// This package renders; it decides nothing. Where a cut falls, and what a site
// keeps, stays with the site. Everything here is a pure function of its input,
// safe for concurrent use.
package answer

import (
	"fmt"
	"strings"

	"github.com/plumbkit/plumb/internal/textfmt"
)

// Marker opens every leading notice. The symbol makes a notice visually distinct
// from the content of a payload that is otherwise plain text, and the word is
// what scripts and stats queries search for.
const Marker = "⚠ TRUNCATED"

// TailPrefix opens every trailing notice, in the `# plumb-` family the header
// lines of read_file and git already use.
const TailPrefix = "# plumb-more:"

// Cut describes one thing that was left out of a result. The zero value means
// nothing was cut; a real cut always names its Unit.
//
// Concurrency: a plain value, safe to copy and share.
type Cut struct {
	// Unit is the plural noun the counts are in: "hits", "files", "lines",
	// "packages", "items". One word, so the notice stays greppable.
	Unit string

	// Shown is how many Units the result carries. Total is how many exist, or a
	// negative number when that is unknown, in which case the notice says "N of
	// N+": at least what was shown.
	Shown, Total int

	// TotalIsFloor says Total is the least that exist, because the scan stopped
	// early ("271+").
	TotalIsFloor bool

	// ShownBytes and TotalBytes add the size, when the site knows it. They are
	// both ignored unless TotalBytes is positive.
	ShownBytes, TotalBytes int

	// Cause is a short phrase for why the cut fell where it did, for the sites
	// where "N of M" alone does not say: "search timed out after 30s", "cut at
	// the 200 KiB output budget". It goes inside the parenthesis.
	Cause string

	// Narrow names the parameters that make the call return less, so a re-run
	// can fit: "glob", "path", "pattern".
	Narrow []string

	// Handle names a kept copy of the rest ("more:k7f3a2") when the pipeline
	// kept one. Empty when nothing was kept, which is every site today.
	Handle string

	// Regrow is how to get the rest when no handle exists: the call's own
	// parameter ("max_results=N", "start_line=201") or the call that returns it.
	// It reads after "re-run with" and after "none kept", both of which the
	// notice already says, so it is a bare phrase: not "none kept: …", and not one
	// that opens with "with".
	Regrow string
}

// IsZero reports whether c describes no cut at all. Callers can build a Cut
// unconditionally and pass it through; a zero one renders nothing.
func (c Cut) IsZero() bool { return strings.TrimSpace(c.Unit) == "" }

// Lead renders the one leading line: what was cut, how much, and how to get
// the rest. It is "" for a zero Cut, so a caller can prepend unconditionally.
//
// The line never contains a newline, whatever the fields hold: a notice that
// spills onto a second line stops being the single, greppable line the
// grammar promises.
func Lead(c Cut) string {
	if c.IsZero() {
		return ""
	}
	var sb strings.Builder
	sb.WriteString(Marker)
	sb.WriteString(" — ")
	sb.WriteString(counts(c))
	if detail := parenthesis(c); detail != "" {
		sb.WriteString(" (" + detail + ")")
	}
	sb.WriteString(". More: " + more(c) + ".")
	if narrow := names(c.Narrow); narrow != "" {
		sb.WriteString(" Narrow: " + narrow + ".")
	}
	return sb.String()
}

// Tail renders the one trailing line, for the reader who made it to the point
// where the data stops. It is "" for a zero Cut. It repeats only the remedy: the
// leading line already said what was cut and how much.
func Tail(c Cut) string {
	if c.IsZero() {
		return ""
	}
	if c.Handle != "" {
		rest := "the rest"
		if shown := max(c.ShownBytes, 0); c.TotalBytes > shown {
			rest = textfmt.HumanBytes(c.TotalBytes-shown) + " more"
		}
		return fmt.Sprintf("%s %s holds %s.", TailPrefix, oneLine(c.Handle), rest)
	}
	if c.Regrow != "" {
		return fmt.Sprintf("%s none kept; re-run with %s.", TailPrefix, oneLine(c.Regrow))
	}
	if narrow := names(c.Narrow); narrow != "" {
		return fmt.Sprintf("%s none kept; narrow with %s.", TailPrefix, narrow)
	}
	return TailPrefix + " none kept."
}

// counts is "108 of 271+ hits shown". An unknown total reads as a floor of what
// was shown, which keeps the line matching the grammar's regular expression and
// says only what is known: at least this many exist.
func counts(c Cut) string {
	shown := max(c.Shown, 0)
	total, floor := c.Total, c.TotalIsFloor
	if total < 0 {
		total, floor = shown, true
	}
	total = max(total, shown)
	plus := ""
	if floor {
		plus = "+"
	}
	return fmt.Sprintf("%d of %d%s %s shown", shown, total, plus, oneWord(c.Unit))
}

// parenthesis joins the optional size and the cause: "9.5 KiB of 22.3 KiB;
// search timed out after 30s". Empty when the site has neither.
func parenthesis(c Cut) string {
	var parts []string
	if c.TotalBytes > 0 {
		shown := min(max(c.ShownBytes, 0), c.TotalBytes)
		parts = append(parts, textfmt.HumanBytes(shown)+" of "+textfmt.HumanBytes(c.TotalBytes))
	}
	if cause := oneLine(c.Cause); cause != "" {
		parts = append(parts, cause)
	}
	return strings.Join(parts, "; ")
}

// more is the remedy for the rest, in order of preference: a kept copy, then the
// call that regrows it, then an honest "nothing kept". The last form is never
// silent about the cost: the agent learns that narrowing is its only way.
func more(c Cut) string {
	switch {
	case c.Handle != "":
		return oneLine(c.Handle)
	case c.Regrow != "":
		return "none kept; re-run with " + oneLine(c.Regrow)
	default:
		return "none kept"
	}
}

// names joins parameter names with commas, dropping blanks.
func names(ns []string) string {
	var kept []string
	for _, n := range ns {
		if n = oneLine(n); n != "" {
			kept = append(kept, n)
		}
	}
	return strings.Join(kept, ", ")
}

// oneLine collapses every run of whitespace, newlines included, to one space.
func oneLine(s string) string { return strings.Join(strings.Fields(s), " ") }

// oneWord is a unit as one word: the grammar's regular expression reads it as
// \w+, so a site that passes "files shown" does not break every parser. A Cut
// that reaches here has a unit (IsZero returned false), so the result is never
// empty.
func oneWord(unit string) string { return strings.Join(strings.Fields(unit), "_") }
