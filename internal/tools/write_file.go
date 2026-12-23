package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"

	"github.com/plumbkit/plumb/internal/history"
	"github.com/plumbkit/plumb/internal/lsp/protocol"
)

var writeFileSchema = json.RawMessage(`{
  "type": "object",
  "properties": {
    "file_path": {
      "type": "string",
      "description": "File: absolute path, file:// URI, or workspace-relative."
    },
    "content": {
      "type": "string",
      "description": "Full content to write to the file."
    },
    "create_dirs": {
      "type": "boolean",
      "description": "Create missing parent directories (default true)."
    },
    "dirty_ok": {
      "type": "boolean",
      "description": "Allow a file with uncommitted git changes (default false: refused)."
    },
    "overwrite_changed": {
      "type": "boolean",
      "description": "Overwrite a file someone changed since this session read it (default false: refused, so a stale overwrite cannot discard their change; re-read and merge instead). Ignored when expected_mtime/sha is given."
    },
    "expected_mtime": {
      "type": "string",
      "description": "mtime from read_file; refuse if the file changed since."
    },
    "expected_sha": {
      "type": "string",
      "description": "sha256 from read_file; refuse if the content changed since (stronger than mtime)."
    },
    "await_diagnostics": {
      "type": "boolean",
      "description": "Wait a few seconds for the language server and append a labelled 'diagnostics delta' line (new_errors, resolved, pre_existing). Default false."
    },
    "fail_on_new_errors": {
      "type": "boolean",
      "description": "Roll the write back (file unchanged) if the language server CONFIRMS new errors in this file; unconfirmed checks, warnings and errors elsewhere never roll back. Implies await_diagnostics; not over 1 MiB."
    }
  },
  "required": ["file_path", "content"],
  "additionalProperties": false
}`)

// WriteFile creates or overwrites a file atomically.
//
// Safety model:
//   - Content is staged in a temp file in os.TempDir() (no project-tree noise),
//     then renamed into place. os.Rename is atomic on POSIX — the target is
//     never partially written. If the temp dir and target are on different
//     filesystems (EXDEV), a .plumb.tmp sibling is used automatically.
//   - Existing file permissions are preserved. New files get 0644.
//   - After a successful write the LSP server receives didOpen/didChange/
//     didClose so its in-memory view stays consistent immediately.
//
// Concurrency: Execute is safe for concurrent use.
type WriteFile struct {
	deps WriteDeps
}

func NewWriteFile(deps WriteDeps) *WriteFile { return &WriteFile{deps: deps} }

func (*WriteFile) Name() string                 { return "write_file" }
func (*WriteFile) InputSchema() json.RawMessage { return writeFileSchema }
func (*WriteFile) Description() string {
	return "Create or overwrite a file with content. Atomic and crash-durable (temp file, fsync, rename): after a transport error " +
		"the file is either fully written or untouched, so re-read to see which. Creates parent directories and notifies " +
		"the language server. Pass expected_mtime or expected_sha from read_file so a full overwrite cannot clobber a " +
		"change made since you read it. For targeted edits use edit_file."
}

type writeFileArgs struct {
	Path             string `json:"file_path"`
	Content          string `json:"content"`
	CreateDirs       *bool  `json:"create_dirs"`
	DirtyOk          bool   `json:"dirty_ok"`
	AwaitDiagnostics bool   `json:"await_diagnostics"`
	FailOnNewErrors  bool   `json:"fail_on_new_errors"`
	ExpectedMtime    string `json:"expected_mtime"`
	ExpectedSha      string `json:"expected_sha"`
	OverwriteChanged bool   `json:"overwrite_changed"`
}

// diagOpts derives the post-write diagnostics request from the call's flags.
// fail_on_new_errors implies await_diagnostics: a rollback decision may only
// ever rest on a confirmed pass, so it must pay for one.
func (a writeFileArgs) diagOpts(lspNotifyFailed bool) postWriteDiagOpts {
	confirm := a.AwaitDiagnostics || a.FailOnNewErrors
	return postWriteDiagOpts{
		awaitFresh:      confirm,
		structured:      confirm,
		lspNotifyFailed: lspNotifyFailed,
	}
}

func (t *WriteFile) Execute(ctx context.Context, raw json.RawMessage) (string, error) {
	if out, staged, err := t.deps.stageInstead(ctx, "write_file", raw, func(d WriteDeps) toolExecutor { return NewWriteFile(d) }); staged {
		return out, err
	}
	return t.writeNow(ctx, raw)
}

// writeNow is write_file without a change set: the content goes to disk.
func (t *WriteFile) writeNow(ctx context.Context, raw json.RawMessage) (string, error) {
	if !t.deps.limiter(ctx).Allow() {
		return "", rateLimitError("write_file", t.deps.limiter(ctx))
	}
	a, err := parseWriteFileArgs(raw)
	if err != nil {
		return "", err
	}

	path, err := t.deps.writeTarget(ctx, a.Path)
	if err != nil {
		return "", fmt.Errorf("write_file: %w", err)
	}

	unlock := lockPath(path)
	defer unlock()

	if err := t.writeFilePreconditions(ctx, path, a); err != nil {
		return "", err
	}

	_, statErr := os.Stat(path)
	isNew := os.IsNotExist(statErr)
	histBefore := history.Side{}
	if !isNew {
		histBefore = t.deps.historySide(ctx, path)
	}
	uri := "file://" + path

	oldContent, undoBefore, undoOK := t.writeFileCapture(ctx, path, isNew, a.FailOnNewErrors)
	if a.FailOnNewErrors && !isNew && !undoOK {
		// The pre-write bytes could not be captured (an unreadable file, or one
		// that grew past the cap between the precheck and now). Refuse BEFORE
		// writing: proceeding would arm a "rollback" that restores an empty file,
		// which is worse than the breakage it is meant to prevent.
		return "", badArgument(fmt.Errorf(
			"write_file: fail_on_new_errors needs a readable snapshot of %q to restore, and it could not be captured — retry without the flag", path))
	}
	compiledNote, err := t.compileGate(ctx, path, &a, isNew, undoBefore)
	if err != nil {
		return "", err
	}
	// Baseline must be captured before the bytes change so the cross-file sweep
	// can tell errors this write introduced from ones already present.
	baseline := t.deps.capturePreWriteBaseline(ctx, uri)

	// One copy serves the write and the history side; neither mutates it.
	data := []byte(a.Content)
	res, err := safeWrite(path, data, 0o644)
	if err != nil {
		return "", fmt.Errorf("write_file: %w", err)
	}

	notifyFailed := t.writeFilePostWrite(ctx, path, uri, isNew, res.written)
	if undoOK {
		t.deps.recordUndo(ctx, path, undoBefore, a.Content, !isNew, "write_file")
	}
	t.recordHistory(ctx, path, histBefore, data, isNew)
	// Prefer the untruncated pre-write content for the differential: oldContent
	// is capped for diff rendering, and an unknown "before" costs the
	// re-index-lag suppression that keeps phantom errors out of the delta — which
	// under fail_on_new_errors would mean rolling a good write back.
	diagBefore := oldContent
	if undoOK {
		diagBefore = undoBefore
	}
	// Still inside the per-path lock taken in Execute: write, analysis and
	// rollback decision are one critical section.
	diag := t.deps.postWriteDiagnostics(ctx, uri, diagBefore, a.Content, a.diagOpts(notifyFailed), baseline)
	if a.FailOnNewErrors && diag.delta.hasNewErrors() {
		return "", t.deps.rollbackNewErrors(ctx, rollbackRequest{
			tool: "write_file", path: path, uri: uri,
			before: undoBefore, existedBefore: !isNew, wrote: a.Content, diag: diag,
		})
	}
	result := t.formatWriteFileResult(ctx, path, a.Content, oldContent, isNew, diag)
	t.deps.notifyTopology(path)
	return result + compiledNote + t.deps.reportQuality(ctx, path), nil
}

// compileGate asks the compiler about the content before it is written, for a call that
// passed fail_on_new_errors. A pass clears the flag, because the compiler has then
// answered what the post-write gate waits to ask. It returns the line for the response.
//
// Compiling takes a second or so, long enough for an outside writer to change path after
// the version guards passed, and a full overwrite would discard that change: so path must
// still hold before (or still be absent) when the answer is in.
func (t *WriteFile) compileGate(ctx context.Context, path string, a *writeFileArgs, isNew bool, before string) (string, error) {
	if !a.FailOnNewErrors {
		return "", nil
	}
	res, err := t.deps.compileGate(ctx, "write_file", []overlayFile{{path: path, content: []byte(a.Content)}})
	if err != nil || res.note == "" {
		return "", err
	}
	cur, readErr := os.ReadFile(path)
	if isNew && os.IsNotExist(readErr) || !isNew && readErr == nil && string(cur) == before {
		a.FailOnNewErrors = !res.passed
		return "\n" + res.note, nil
	}
	return "", staleRead(fmt.Errorf(
		"write_file: %q changed on disk while its new content was being compiled, so nothing was written — re-read it and retry", path))
}

func (t *WriteFile) recordHistory(ctx context.Context, path string, before history.Side, content []byte, isNew bool) {
	op := history.OpUpdate
	if isNew {
		op = history.OpCreate
	}
	t.deps.recordHistory(ctx, history.Change{
		Op:     op,
		Tool:   "write_file",
		Path:   path,
		Before: before,
		After:  history.SideFromBytes(content),
	})
}

func parseWriteFileArgs(raw json.RawMessage) (writeFileArgs, error) {
	var a writeFileArgs
	if err := json.Unmarshal(raw, &a); err != nil {
		return a, fmt.Errorf("write_file: invalid arguments: %w", err)
	}
	if a.Path == "" {
		return a, badArgument(errors.New("write_file: file_path is required"))
	}
	// content is schema-required; the MCP layer rejects missing keys.
	// An explicit empty string is allowed (e.g. truncating a file).
	return a, nil
}

func (t *WriteFile) writeFilePreconditions(ctx context.Context, path string, a writeFileArgs) error {
	if info, err := os.Stat(path); err == nil && info.IsDir() {
		return fmt.Errorf("write_file: %q is a directory — pass a file path, not a directory", path)
	}
	if a.FailOnNewErrors {
		if err := failOnNewErrorsPrecheck("write_file", path); err != nil {
			return err
		}
	}
	if err := checkDirtyWrite(ctx, t.deps, path, a.DirtyOk, "write_file", "overwrite"); err != nil {
		return dirtyWrite(err)
	}
	if err := verifyExpectedVersion("write_file", path, a.ExpectedMtime, a.ExpectedSha, t.deps.reads(ctx), t.deps.staleAttrib(ctx)); err != nil {
		return err
	}
	// Automatic session-aware guard: if the caller gave no explicit version guard
	// but this session read the file and it has since changed on disk, a full
	// overwrite would silently discard that change. Refuse unless overridden.
	if a.ExpectedMtime == "" && a.ExpectedSha == "" && !a.OverwriteChanged &&
		changedSinceSessionRead(t.deps.reads(ctx), path) {
		return staleOverride(fmt.Errorf("write_file: %q changed on disk since you read it this session — "+
			"a peer agent or process edited it after your read, and a full overwrite would discard that change. "+
			"Re-read to merge, or pass overwrite_changed: true to overwrite anyway%s", path,
			causeTail(t.deps.staleAttrib(ctx), path, staleEvidence{})))
	}
	createDirs := a.CreateDirs == nil || *a.CreateDirs
	if !createDirs {
		if _, err := os.Stat(filepath.Dir(path)); err != nil {
			return fmt.Errorf("write_file: parent directory does not exist (set create_dirs=true to create it): %w", err)
		}
	}
	return t.deps.refuseHeldFile(ctx, "write_file", path, []byte(a.Content))
}

// writeFileCapture reads the pre-write content once and derives both the diff
// baseline (oldContent, gated on show_write_diff and the 200 KiB diff cap) and
// the undo snapshot (undoBefore + undoOK, gated on the undo store being wired
// and the 1 MiB snapshot cap). A new file needs no read: oldContent is empty
// and the write is undoable by deletion. A read failure or an over-cap file
// disables undo for this write rather than erroring.
func (t *WriteFile) writeFileCapture(ctx context.Context, path string, isNew, wantRollback bool) (oldContent, undoBefore string, undoOK bool) {
	wantDiff := t.deps.showWriteDiff(ctx)
	// wantRollback (fail_on_new_errors) needs the pre-write bytes regardless of
	// whether an undo store is wired — they ARE the restore source. The 1 MiB cap
	// below still applies, and the tool refuses fail_on_new_errors over it
	// up-front, so this never silently returns a rollback with nothing to restore.
	wantUndo := t.deps.undo(ctx) != nil || wantRollback
	if isNew {
		return "", "", wantUndo
	}
	if !wantDiff && !wantUndo {
		return "", "", false
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return "", "", false
	}
	s := string(b)
	if wantDiff && len(b) <= 200*1024 {
		oldContent = s
	}
	if wantUndo && len(b) <= maxUndoSnapshotBytes {
		undoBefore, undoOK = s, true
	}
	return oldContent, undoBefore, undoOK
}

// writeFilePostWrite notifies the language server, cache and trackers. It
// reports whether a notification FAILED: the diagnostics pass needs to know,
// because a server that was never told the file changed cannot produce a result
// that reflects this write.
func (t *WriteFile) writeFilePostWrite(ctx context.Context, path, uri string, isNew bool, written fileSnapshot) (notifyFailed bool) {
	changeType := protocol.FileChanged
	if isNew {
		changeType = protocol.FileCreated
	}
	if err := notifyLSP(ctx, t.deps.Client, path, changeType); err != nil {
		notifyFailed = true
		slog.Warn("write_file: LSP notification failed", "path", path, "err", err)
	}
	if t.deps.PostWriteNotifyFn != nil {
		if err := t.deps.PostWriteNotifyFn(ctx, path); err != nil {
			notifyFailed = true
			slog.Warn("write_file: post-write adapter notification failed", "path", path, "err", err)
		}
	}
	invalidateCache(t.deps.Cache, uri)
	t.deps.recordWritten(ctx, path, written)
	return notifyFailed
}

func (t *WriteFile) formatWriteFileResult(ctx context.Context, path, newContent, oldContent string, isNew bool, diag postWriteDiagResult) string {
	verb := "updated"
	if isNew {
		verb = "created"
	}
	var sb strings.Builder
	fmt.Fprintf(&sb, "%s %s %s", verb, path, sizeSummary(newContent))
	if t.deps.showWriteDiff(ctx) {
		if isNew {
			// A creation deliberately reports the marker rather than the whole
			// content: the agent supplied those bytes, so re-sending them is
			// cost without information.
			sb.WriteString("\nnew file")
		} else if d := t.deps.gatedDiff(ctx, path, unifiedDiff(path, oldContent, newContent)); d != "" {
			appendSections(&sb, t.deps.relayNoteFor(ctx, d), d)
		}
	}
	sb.WriteString(diag.text)
	return sb.String()
}
