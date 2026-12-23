package tools

// stale_symbols.go — naming the functions a peer changed, under the cause line.
//
// The peer's writes are undone from the current bytes with the diffs history
// kept. Each step must produce the bytes its row says it started from, which
// proves the result is the version the caller read. The change is then mapped
// BACKWARDS, from the current bytes to that version: the index describes the
// file as it now stands, so only that direction has spans to trust, and only
// there can the caller's own pending edit be placed in the same coordinates.
//
// It runs only on a refusal, under staleLookupBudget, and every doubt adds
// nothing at all: the refusal and its cause line never depend on it.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"strings"

	"github.com/plumbkit/plumb/internal/coord"
	"github.com/plumbkit/plumb/internal/textdiff"
	"github.com/plumbkit/plumb/internal/textfmt"
)

// StaleSymbolHooks is what naming a peer's change needs from the daemon. The
// zero value names nothing.
type StaleSymbolHooks struct {
	// Index is the symbol index of the caller's root, or nil.
	Index TopologyFn
	// Diffs returns the recorded unified diff of each history row, in order; a
	// withheld or missing one is "". It may block on I/O.
	Diffs func(ctx context.Context, seqs []int64) ([]string, bool)
}

// editPreview returns content as the caller's pending edit would leave it, and
// false when the edit does not apply to it. It takes and returns bytes on
// purpose: gosec resolves a func value by its signature, and as
// func(string) (string, bool) it tainted unrelated path checks.
type editPreview func(content []byte) ([]byte, bool)

// forEdit hands the attributor the refused call's edit, so the cause can say
// whether it meets the peer's change.
func (a staleAttrib) forEdit(preview editPreview) staleAttrib {
	if a == nil {
		return nil
	}
	return func(path string, ev staleEvidence) string {
		ev.preview = preview
		return a(path, ev)
	}
}

// editPreview applies a's edits in memory with the matching the write itself
// uses, without the write's diagnosis of an edit that does not apply.
func (t *EditFile) editPreview(path string, a editFileArgs) editPreview {
	return func(before []byte) ([]byte, bool) {
		content := string(before)
		edits := a.Edits
		if a.anchorMode() {
			edit, _, err := t.resolveAnchorEdit(path, a)
			if err != nil {
				return nil, false
			}
			edits = []strEdit{edit}
		}
		if conflictBatch(edits) {
			out, _, err := resolveConflictEdits(content, edits)
			return []byte(out), err == nil
		}
		for _, edit := range edits {
			out, ok := previewEdit(content, edit)
			if !ok {
				return nil, false
			}
			content = out
		}
		return []byte(content), true
	}
}

// previewEdit is one range or str_replace edit of editPreview.
func previewEdit(content string, edit strEdit) (string, bool) {
	if edit.StartLine != 0 {
		out, err := applyRangeEdit(content, edit.StartLine, edit.EndLine, matchLineEndings(edit.NewStr, content))
		return out, err == nil
	}
	old, repl, count, _ := resolveStrMatch(content, edit)
	switch {
	case edit.OldStr == "" || count == 0 || (count > 1 && !edit.ReplaceAll):
		return "", false
	case edit.ReplaceAll:
		return strings.ReplaceAll(content, old, repl), true
	}
	return strings.Replace(content, old, repl, 1), true
}

// peerSymbols is the lines that follow a peer cause line, each starting with a
// newline, or "". A chain holding the caller's own writes is left alone: undoing
// it would report their work as the peer's.
func (d WriteDeps) peerSymbols(ctx context.Context, path string, v staleVerdict, preview editPreview) string {
	h := d.StaleSymbols
	if v.cause != causePeer || v.ownWrites > 0 || h.Index == nil || h.Diffs == nil {
		return ""
	}
	cur, err := os.ReadFile(path) //nolint:gosec // G304: the path the refused write already names
	if err != nil {
		return ""
	}
	edited, applies := []byte(nil), false
	if preview != nil {
		edited, applies = preview(cur)
	}
	text, _ := boundedLookup(ctx, func(ctx context.Context) (string, bool) {
		store := h.Index(ctx)
		if store == nil {
			return "", false
		}
		prior, ok := h.undo(ctx, string(cur), v.chain)
		if !ok {
			return "", false
		}
		theirs := coord.Map(ctx, store, path, cur, []byte(prior))
		out := "\n  their change: " + describeTouched(theirs)
		switch {
		case preview == nil:
		case !applies:
			out += "\n  your edit: does not apply to the current file, so whether it meets their change is unknown"
		default:
			out += "\n  your edit: " + describeOverlap(theirs, coord.Map(ctx, store, path, cur, edited))
		}
		return out, true
	})
	return text
}

// undo takes content back through chain, newest first, to the version before its
// oldest row, or reports false as soon as a diff does not yield that row's
// BeforeSHA. A redacted or truncated diff fails here.
func (h StaleSymbolHooks) undo(ctx context.Context, content string, chain []Writer) (string, bool) {
	seqs := make([]int64, len(chain))
	for i, w := range chain {
		seqs[i] = w.Seq
	}
	diffs, ok := h.Diffs(ctx, seqs)
	if !ok || len(diffs) != len(chain) || len(chain) == 0 {
		return "", false
	}
	sha := func(s string) string {
		sum := sha256.Sum256([]byte(s))
		return hex.EncodeToString(sum[:])
	}
	for i, w := range chain {
		if w.Replaces {
			return "", false
		}
		prior, err := textdiff.Apply(content, textdiff.Reverse(diffs[i]))
		if err != nil || sha(prior) != w.BeforeSHA {
			return "", false
		}
		content = prior
	}
	return content, true
}

// maxStaleNames caps the symbols and line ranges one message lists.
const maxStaleNames = 3

// maxSymbolName caps one name: it is file content, a heading as much as a
// function, so it is scrubbed and bounded before a model reads it.
const maxSymbolName = 60

func describeTouched(r coord.Result) string {
	lines := describeLines(r.Ranges)
	if r.Degraded != "" {
		return fmt.Sprintf("%s of the current file (%s, so no function is named)", lines, r.Degraded)
	}
	if names := r.Symbols(); len(names) > 0 {
		return fmt.Sprintf("%s (%s of the current file)", describeNames(names), lines)
	}
	return lines + " of the current file, outside any function or type"
}

func describeOverlap(theirs, mine coord.Result) string {
	v := coord.Overlap(theirs, mine)
	if theirs.Degraded != "" || mine.Degraded != "" {
		if v == coord.Same {
			return describeLines(mine.Ranges) + ", which their change also touches"
		}
		return describeLines(mine.Ranges) + ", which their change does not touch (compared by line only)"
	}
	names := mine.Symbols()
	switch {
	case len(names) == 0:
		return "outside any function or type, so no symbol in common with their change"
	case v == coord.Same:
		return describeNames(names) + ", which their change also touches"
	}
	return describeNames(names) + " — disjoint from their change"
}

func describeNames(names []string) string {
	shown := make([]string, 0, maxStaleNames)
	for _, n := range names[:min(len(names), maxStaleNames)] {
		shown = append(shown, textfmt.Ellipsis(textfmt.TerminalSafeLine(n), maxSymbolName))
	}
	return joinCapped(shown, len(names))
}

// describeLines words ranges; an insertion is "after line N".
func describeLines(ranges []coord.LineRange) string {
	shown := make([]string, 0, maxStaleNames)
	for _, r := range ranges[:min(len(ranges), maxStaleNames)] {
		switch {
		case r.End < r.Start:
			shown = append(shown, fmt.Sprintf("after line %d", r.Start-1))
		case r.End == r.Start:
			shown = append(shown, fmt.Sprintf("line %d", r.Start))
		default:
			shown = append(shown, fmt.Sprintf("lines %d-%d", r.Start, r.End))
		}
	}
	if len(shown) == 0 {
		return "no line"
	}
	return joinCapped(shown, len(ranges))
}

func joinCapped(shown []string, total int) string {
	out := strings.Join(shown, ", ")
	if more := total - len(shown); more > 0 {
		out += fmt.Sprintf(" and %d more", more)
	}
	return out
}
