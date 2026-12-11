package tools

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/plumbkit/plumb/internal/textfmt"
	"github.com/plumbkit/plumb/internal/toolerror"
)

// notFoundError builds the "old_string not found" error. It tiers its message on
// what the daemon knows about the agent's prior read of this path: when a
// read_file mtime is recorded and differs from the current mtime, the file
// definitely changed since the agent read it (re-read needed); when the
// recorded mtime equals the current mtime, the file is unchanged and the
// snippet itself is wrong (snippet needs verification); when no read is
// recorded, we fall back to the generic message.
//
// If matchLineEndings transformed old_string, both the sent and the searched
// forms are surfaced so the agent can see what plumb actually looked for.
//
// content is the current file content; when a sufficiently similar region
// exists, a labelled closest-match diff is appended so the agent can see the
// exact whitespace or token drift without a re-read (see closestMatchDiff).
func (t *EditFile) notFoundError(ctx context.Context, i int, path, sent, searched, content string, preReadMtime time.Time) error {
	recorded := t.deps.reads(ctx).Mtime(path)

	sentSnippet := textfmt.Ellipsis(sent, snippetBudget)
	searchedSnippet := textfmt.Ellipsis(searched, snippetBudget)

	var b strings.Builder
	fmt.Fprintf(&b, "edit_file: edit[%d]: old_string not found in %q", i, path)

	switch {
	case !recorded.IsZero() && !recorded.Equal(preReadMtime):
		fmt.Fprintf(&b, " — file has been modified since you read it")
	case !recorded.IsZero():
		fmt.Fprintf(&b, " — file unchanged since your read; the snippet is incorrect")
	}

	fmt.Fprintf(&b, "\n  old_string: %q", sentSnippet)
	if searched != sent {
		fmt.Fprintf(&b, "\n  searched (after newline normalisation): %q", searchedSnippet)
	}

	switch {
	case !recorded.IsZero() && !recorded.Equal(preReadMtime):
		fmt.Fprintf(&b, "\n  your read mtime: %s", recorded.Format(time.RFC3339Nano))
		fmt.Fprintf(&b, "\n  current mtime:  %s", preReadMtime.Format(time.RFC3339Nano))
		b.WriteString(causeTail(t.deps.staleAttrib(ctx), path, staleEvidence{}))
		b.WriteString("\n  Re-read the file with read_file, then retry with the updated content.")
	case !recorded.IsZero():
		fmt.Fprintf(&b, "\n  This file has not been modified since your read at %s.", recorded.Format(time.RFC3339Nano))
		b.WriteString("\n  Verify the snippet character-by-character — whitespace, line endings, and stray punctuation are the usual culprits.")
	default:
		b.WriteString("\n  The file may have been modified since you last read it, or the string is incorrect.")
		b.WriteString("\n  Use read_file to check the current content.")
	}
	// Multi-line unambiguous gutters are stripped automatically before this
	// error can fire (resolveStrMatch); this hint covers the residue — a
	// single guttered line, or a stripped form that still didn't match.
	if looksGuttered(searched) {
		b.WriteString("\n  Hint: old_string appears to include the display-only line-number gutter from read_file/read_symbol (\"<n>\\t\" at line start) — strip the gutter and retry.")
	}
	// #588's D2 residual, closed: a sensitive path's content is withheld from the
	// write response, and this error response was the other way out — so it asks the
	// same resolver, and keeps only what reveals no content (the line number and the
	// RANGE-mode retry route).
	withheld := t.deps.withholdsResponse(ctx, path)
	diff := closestMatchDiff(content, searched, path, withheld)
	if diff != "" {
		b.WriteString("\n")
		b.WriteString(diff)
	}
	// One RANGE call, not two: the withheld block already names the exact call for
	// the window it found, and rangeModeHint would name it a second time (review nit
	// on the sensitive-path hint). Its generic pointer still helps when no window was found, so the
	// hint is only suppressed alongside a rendered withheld block.
	if !withheld || diff == "" {
		b.WriteString(rangeModeHint(content, searched))
	}
	if !recorded.IsZero() && !recorded.Equal(preReadMtime) {
		// The snippet may well have been right: the file moved under the caller.
		return staleRead(errors.New(b.String()))
	}
	return errors.New(b.String())
}

// ambiguousError builds the "old_string appears N times" error. Re-reading
// doesn't help when the snippet is non-unique, so we don't consult
// ReadTracker here — we only surface the post-normalisation form when it
// differs from what the agent sent.
func ambiguousError(i, count int, path, sent, searched string) error {
	sentSnippet := textfmt.Ellipsis(sent, snippetBudget)
	searchedSnippet := textfmt.Ellipsis(searched, snippetBudget)

	var b strings.Builder
	fmt.Fprintf(&b, "edit_file: edit[%d]: old_string appears %d times in %q — must be unique", i, count, path)
	fmt.Fprintf(&b, "\n  old_string: %q", sentSnippet)
	if searched != sent {
		fmt.Fprintf(&b, "\n  searched (after newline normalisation): %q", searchedSnippet)
	}
	b.WriteString("\n  Add more surrounding context to old_string to make it unambiguous.")
	return errors.New(b.String())
}

// snippetBudget caps the old_string/searched excerpts quoted back in edit
// errors, keeping them compact for callers that surface them in chat.
//
// Counted in runes by textfmt.Ellipsis, not bytes: this used to slice s[:60],
// which emitted a replacement character whenever byte 60 landed inside a
// multi-byte sequence — routine for any non-ASCII source file.
const snippetBudget = 60

// matchLineEndings normalises s so its newline style matches that of ref.
// If ref contains CRLF and s only LF, all LF in s are upgraded to CRLF (and
// pre-existing CRLF in s left alone). If ref is pure LF, s is normalised to LF.
func matchLineEndings(s, ref string) string {
	refHasCRLF := strings.Contains(ref, "\r\n")
	sHasCRLF := strings.Contains(s, "\r\n")
	if refHasCRLF && !sHasCRLF {
		return strings.ReplaceAll(s, "\n", "\r\n")
	}
	if !refHasCRLF && sHasCRLF {
		return strings.ReplaceAll(s, "\r\n", "\n")
	}
	return s
}

// summariseLineChanges returns a compact human-readable description of which
// line numbers changed between before and after. Best-effort: shows up to 5
// ranges; collapses adjacent changed lines into a single range. Line numbers
// refer to the resulting (after) file and are derived from a Myers edit script
// (shared with the unified diff), so an insertion does not falsely flag every
// line below it.
func summariseLineChanges(before, after string) string {
	if before == after {
		return ""
	}
	return summariseEditScript(computeEditScript(diffSplitLines(before), diffSplitLines(after)))
}

// summariseEditScript renders the compact "lines changed: …" summary from a
// pre-computed edit script. Split from summariseLineChanges so a caller that
// already has the script (formatEditFileSuccess, which also feeds it to
// renderUnifiedDiff) summarises without a second Myers pass.
func summariseEditScript(script editScript) string {
	type rng struct{ start, end int }
	var ranges []rng

	// Walk the edit script tracking the new-file line number; each maximal run of
	// non-common lines (additions and/or deletions) collapses to one range.
	newLine := 1
	for i := 0; i < len(script); {
		if script[i].Op == ' ' {
			newLine++
			i++
			continue
		}
		runStart := newLine
		added := false
		for i < len(script) && script[i].Op != ' ' {
			if script[i].Op == '+' {
				added = true
				newLine++
			}
			i++
		}
		// A run that added lines spans them; a pure deletion has no new line of
		// its own, so point at the line now occupying its position.
		if added {
			ranges = append(ranges, rng{runStart, newLine - 1})
		} else {
			ranges = append(ranges, rng{runStart, runStart})
		}
	}
	if len(ranges) == 0 {
		return ""
	}
	var parts []string
	limit := 5
	for i, r := range ranges {
		if i >= limit {
			parts = append(parts, fmt.Sprintf("…(+%d more)", len(ranges)-limit))
			break
		}
		if r.start == r.end {
			parts = append(parts, fmt.Sprintf("L%d", r.start))
		} else {
			parts = append(parts, fmt.Sprintf("L%d-%d", r.start, r.end))
		}
	}
	return "lines changed: " + strings.Join(parts, ", ")
}

// editLogicErr wraps errors caused by bad edit logic (wrong old_string, empty
// old_string, ambiguous match, expected_mtime mismatch). These are distinct from
// I/O or concurrency errors — retrying won't fix them.
type editLogicErr struct{ err error }

func (e *editLogicErr) Error() string { return e.err.Error() }
func (e *editLogicErr) Unwrap() error { return e.err }

// ToolErrorClass makes every edit-logic error a classified failure
// (toolerror.Classed): the call as written cannot succeed, so the caller fixes
// its arguments. A site with a more specific claim wraps its own *toolerror.Error
// — staleRead, dirtyWrite, rateLimitError — and that wins.
func (e *editLogicErr) ToolErrorClass() (toolerror.Kind, toolerror.RemediationClass) {
	return toolerror.KindInvalidArguments, toolerror.ClassFixArguments
}

// isEditLogicError reports whether err is an edit logic error that should not
// be retried.
func isEditLogicError(err error) bool {
	var le *editLogicErr
	return errors.As(err, &le)
}
