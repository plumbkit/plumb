package tools

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"time"

	"github.com/plumbkit/plumb/internal/callphase"
	"github.com/plumbkit/plumb/internal/history"
	"github.com/plumbkit/plumb/internal/lsp/protocol"
	"github.com/plumbkit/plumb/internal/textdiff"
)

// editFileApply runs the retry loop, notifies the LSP on success, and
// delegates response formatting to formatEditFileSuccess.
func (t *EditFile) editFileApply(ctx context.Context, path string, a editFileArgs, uri string) (string, error) {
	// Captured before any write attempt so the cross-file sweep compares against
	// the pre-edit language-server state.
	baseline := t.deps.capturePreWriteBaseline(ctx, uri)
	var lastErr error
	for attempt := 1; attempt <= maxEditRetries; attempt++ {
		result, before, content, notes, checked, err := t.tryEdit(ctx, path, a.Edits, a.FailOnNewErrors)
		if err != nil {
			if isEditLogicError(err) {
				return "", err
			}
			lastErr = err
			slog.Warn("edit_file: attempt failed", "path", path, "attempt", attempt, "err", err)
			continue
		}
		if concurrentWriteDetected(path, result, t.deps.concurrentWriteSkew(ctx)) {
			slog.Warn("edit_file: concurrent write detected after rename, retrying",
				"path", path, "attempt", attempt)
			lastErr = fmt.Errorf(
				"concurrent write detected after attempt %d: another process modified %q "+
					"while this edit was in progress", attempt, path,
			)
			continue
		}
		// A failed notification is not just a warning for the diagnostics pass:
		// the server does not know the file changed, so anything it publishes
		// during the wait describes the PREVIOUS content. Thread it through, so
		// freshness is derived from what actually happened rather than from the
		// caller's request.
		notifyFailed := false
		if err := notifyLSP(ctx, t.deps.Client, path, protocol.FileChanged); err != nil {
			notifyFailed = true
			slog.Warn("edit_file: LSP notification failed", "path", path, "err", err)
		}
		if t.deps.PostWriteNotifyFn != nil {
			if err := t.deps.PostWriteNotifyFn(ctx, path); err != nil {
				notifyFailed = true
				slog.Warn("edit_file: post-write adapter notification failed", "path", path, "err", err)
			}
		}
		invalidateCache(t.deps.Cache, uri)
		t.deps.recordWritten(ctx, path, result.written)
		t.deps.recordUndo(ctx, path, before, content, true, "edit_file")

		if checked {
			// The compiler has already answered what the post-write gate waits to ask.
			a.FailOnNewErrors = false
		}
		// Still inside the per-path lock taken in Execute: the write, the
		// analysis and the rollback decision are one critical section, so no
		// other plumb writer can land between them.
		diag := t.deps.postWriteDiagnostics(ctx, uri, before, content, a.diagOpts(notifyFailed), baseline)
		if a.FailOnNewErrors && diag.delta.hasNewErrors() {
			return "", t.deps.rollbackNewErrors(ctx, rollbackRequest{
				tool: "edit_file", path: path, uri: uri,
				before: before, existedBefore: true, wrote: content, diag: diag,
			})
		}
		return t.formatEditFileSuccess(ctx, path, attempt, a.Edits, before, content, notes, diag, result.written), nil
	}
	return "", fmt.Errorf("edit_file: failed after %d attempts: %w", maxEditRetries, lastErr)
}

// formatEditFileSuccess renders the reply. Its mtime line is written — the
// version this edit published and recordWritten recorded — never a re-stat of
// the path: this runs after the post-write diagnostics wait (seconds, with
// await_diagnostics), and an outside writer landing in it would otherwise hand
// the caller ITS mtime. Passed back as expected_mtime, that matched the file,
// and changedAtSameMtime could not second-guess it (the recorded read is at
// plumb's mtime), so the next write went over a change it never saw (#528).
func (t *EditFile) formatEditFileSuccess(ctx context.Context, path string, attempt int, edits []strEdit, before, content string, notes []string, diag postWriteDiagResult, written fileSnapshot) string {
	defer callphase.Begin(ctx, callphase.Render)()
	noun := "edit"
	if len(edits) > 1 {
		noun = "edits"
	}
	// Compute the edit script once and feed both the line summary and the diff,
	// so a successful edit never pays two Myers passes over the same content.
	script := textdiff.ComputeExact(before, content)
	summary := summariseEditScript(script)
	var sb strings.Builder
	fmt.Fprintf(&sb, "applied %d %s to %s %s", len(edits), noun, path, sizeSummary(content))
	if attempt > 1 {
		fmt.Fprintf(&sb, " (succeeded on attempt %d)", attempt)
	}
	if !written.mtime.IsZero() {
		fmt.Fprintf(&sb, "\nmtime: %s", written.mtime.Format(time.RFC3339Nano))
	}
	for _, n := range notes {
		fmt.Fprintf(&sb, "\n%s", n)
	}
	if summary != "" {
		sb.WriteString("\n")
		sb.WriteString(summary)
	}
	if t.deps.showWriteDiff(ctx) {
		// gatedDiff: a sensitive path shows the withholding marker instead, so
		// the transcript and history.db agree about what may be seen.
		if d := t.deps.gatedDiff(ctx, path, renderUnifiedDiff(path, script)); d != "" {
			appendSections(&sb, t.deps.relayNoteFor(ctx, d), d)
		}
	}
	sb.WriteString(diag.text)
	return sb.String()
}

// applyStrEdit applies one str_replace edit to content: CRLF normalisation +
// gutter forgiveness via resolveStrMatch (literal match always first), the
// exactly-once / replace_all contract, and a non-empty advisory note when the
// display-only read_file line-number gutter was stripped before matching.
func (t *EditFile) applyStrEdit(ctx context.Context, content string, edit strEdit, i int, path string, preReadMtime time.Time) (string, string, error) {
	if edit.OldStr == "" {
		return "", "", &editLogicErr{
			fmt.Errorf("edit_file: edit[%d]: old_string must not be empty — use write_file to replace the entire file or start_line to replace by line range", i),
		}
	}
	oldStr, newStr, count, stripped := resolveStrMatch(content, edit)
	var note string
	if stripped {
		note = fmt.Sprintf("note: edit[%d] %s", i, gutterStrippedNote)
	}
	if count == 0 {
		return "", "", &editLogicErr{t.notFoundError(ctx, i, path, edit.OldStr, oldStr, content, preReadMtime)}
	}
	if edit.ReplaceAll {
		return strings.ReplaceAll(content, oldStr, newStr), note, nil
	}
	if count > 1 {
		return "", "", &editLogicErr{ambiguousError(i, count, path, edit.OldStr, oldStr)}
	}
	return strings.Replace(content, oldStr, newStr, 1), note, nil
}

// applyEdits applies a batch to content in memory: conflict edits resolve
// hunks (edit_file_conflict.go); every other batch is str_replace and range
// edits, applied in order.
func (t *EditFile) applyEdits(ctx context.Context, content string, edits []strEdit, path string, preReadMtime time.Time) (string, []string, error) {
	if conflictBatch(edits) {
		updated, notes, err := resolveConflictEdits(content, edits)
		if err == nil && rebaseInProgressAt(ctx, path) {
			notes = append(notes, rebaseSidesNote)
		}
		return updated, notes, err
	}
	var notes []string
	for i, edit := range edits {
		if edit.StartLine != 0 {
			updated, rerr := applyRangeEdit(content, edit.StartLine, edit.EndLine, matchLineEndings(edit.NewStr, content))
			if rerr != nil {
				return "", nil, &editLogicErr{fmt.Errorf("edit_file: edit[%d]: %w", i, rerr)}
			}
			content = updated
			continue
		}
		updated, note, serr := t.applyStrEdit(ctx, content, edit, i, path, preReadMtime)
		if serr != nil {
			return "", nil, serr
		}
		if note != "" {
			notes = append(notes, note)
		}
		content = updated
	}
	return content, notes, nil
}

// tryEdit reads the file, applies all edits in memory, and writes the result.
// Returns (writeResult, originalContent, newContent, notes, checked, error); notes
// carry per-edit advisories (e.g. gutter forgiveness fired) for the success
// response, and checked reports that gate was set and the compiler passed the
// result before it was written (overlay_gate.go). Errors from edit logic (old_string not found, ambiguous) are
// marked with editLogicErr so the caller knows not to retry them.
//
// Pre-rename mtime check: between reading the file and writing the result,
// we re-stat and confirm the mtime hasn't changed. If it has, another
// process wrote during our edit and we surface a retryable error.
func (t *EditFile) tryEdit(ctx context.Context, path string, edits []strEdit, gate bool) (writeResult, string, string, []string, bool, error) {
	_ = ctx

	info, statErr := os.Stat(path)
	if statErr != nil {
		if os.IsNotExist(statErr) {
			return writeResult{}, "", "", nil, false, &editLogicErr{
				fmt.Errorf("edit_file: file not found: %q — use write_file to create new files", path),
			}
		}
		return writeResult{}, "", "", nil, false, fmt.Errorf("edit_file: stat %q: %w", path, statErr)
	}
	preReadMtime := info.ModTime()

	data, err := os.ReadFile(path)
	if err != nil {
		return writeResult{}, "", "", nil, false, fmt.Errorf("edit_file: reading %q: %w", path, err)
	}
	original := string(data)
	content, notes, err := t.applyEdits(ctx, original, edits, path, preReadMtime)
	if err != nil {
		return writeResult{}, "", "", nil, false, err
	}

	if err := t.deps.refuseHeld(ctx, "edit_file", path, data, []byte(content)); err != nil {
		return writeResult{}, "", "", nil, false, err
	}

	// Before the mtime check below, not after: compiling takes a second or so, and a
	// write that lands meanwhile must still be seen.
	var compiled compileGateResult
	if gate {
		if compiled, err = t.deps.compileGate(ctx, "edit_file", []overlayFile{{path: path, content: []byte(content)}}); err != nil {
			return writeResult{}, "", "", nil, false, err
		}
		if compiled.note != "" {
			notes = append(notes, compiled.note)
		}
	}

	// Pre-rename mtime check: did anything change between our read and now?
	if info2, err := os.Stat(path); err == nil {
		if !info2.ModTime().Equal(preReadMtime) {
			return writeResult{}, "", "", nil, false, fmt.Errorf(
				"edit_file: file %q changed between read and write (mtime moved from %s to %s) — retry will re-read",
				path, preReadMtime.Format(time.RFC3339Nano), info2.ModTime().Format(time.RFC3339Nano),
			)
		}
	}

	perm := info.Mode().Perm()
	if perm == 0 {
		perm = 0o644
	}

	res, err := safeWrite(path, []byte(content), perm)
	if err != nil {
		return writeResult{}, "", "", nil, false, fmt.Errorf("edit_file: write failed: %w", err)
	}

	t.deps.recordHistory(ctx, history.Change{
		Op:     history.OpUpdate,
		Tool:   "edit_file",
		Path:   path,
		Before: history.SideFromBytes(data),
		After:  history.SideFromBytes([]byte(content)),
	})

	return res, original, content, notes, compiled.passed, nil
}
