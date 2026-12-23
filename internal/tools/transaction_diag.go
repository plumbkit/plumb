package tools

// transaction_diag.go — await_diagnostics and fail_on_new_errors for
// transaction_apply.
//
// The single-file tools decide per file; a transaction is ALL-OR-NOTHING, which
// is the whole reason to use one: a coordinated multi-file change is only
// correct as a set. So the gate is applied to the batch — if ANY written file
// comes back with confirmed new errors, the transaction attempts to restore
// each file still holding its post-write content.
//
// Ordering matters. The durable rollback log (txlog) is normally committed at
// the end of the write phase; when fail_on_new_errors is set it is HELD OPEN
// across the diagnostics gate instead, so a crash mid-gate leaves an orphan log
// that replays back to the pre-transaction state — the same answer the gate
// would have given. It is committed only once the batch is accepted.

import (
	"context"
	"fmt"
	"os"
	"strings"

	"github.com/plumbkit/plumb/internal/history"
	"github.com/plumbkit/plumb/internal/lsp/protocol"
	"github.com/plumbkit/plumb/internal/paths"
	"github.com/plumbkit/plumb/internal/textfmt"
	"github.com/plumbkit/plumb/internal/tools/txlog"
)

// txFileDiag is one written file's post-write diagnostics result.
type txFileDiag struct {
	path string
	diag postWriteDiagResult
}

// txDiagReport is the batch's post-write diagnostics: one entry per written
// file, plus the rendered block appended to the response.
type txDiagReport struct {
	files []txFileDiag
}

// anyNewErrors reports whether ANY file in the batch has CONFIRMED new errors —
// the all-or-nothing gate. Unconfirmed results never count, exactly as in the
// single-file case: a transaction is not rolled back on uncertainty.
func (r txDiagReport) anyNewErrors() bool {
	for _, f := range r.files {
		if f.diag.delta.hasNewErrors() {
			return true
		}
	}
	return false
}

// text renders the per-file blocks, each headed by its path so a multi-file
// response stays readable.
func (r txDiagReport) text() string {
	var sb strings.Builder
	for _, f := range r.files {
		if f.diag.text == "" {
			continue
		}
		fmt.Fprintf(&sb, "\n%s:%s", f.path, f.diag.text)
	}
	return sb.String()
}

// txDiagOpts derives the diagnostics request for the batch.
func (a transactionApplyArgs) txDiagOpts(lspNotifyFailed bool) postWriteDiagOpts {
	confirm := a.AwaitDiagnostics || a.FailOnNewErrors
	return postWriteDiagOpts{
		awaitFresh:      confirm,
		structured:      confirm,
		lspNotifyFailed: lspNotifyFailed,
	}
}

// txCaptureBaselines snapshots the pre-write language-server state for every
// operation, BEFORE the write phase mutates anything. Only taken when the caller
// asked for a confirmed answer — the default transaction pays nothing.
func (t *TransactionApply) txCaptureBaselines(ctx context.Context, a transactionApplyArgs, prepared []txPrepared) map[string]*diagBaseline {
	if !a.AwaitDiagnostics && !a.FailOnNewErrors {
		return nil
	}
	out := make(map[string]*diagBaseline, len(prepared))
	for _, p := range prepared {
		out[p.path] = t.deps.capturePreWriteBaseline(ctx, "file://"+p.path)
	}
	return out
}

// txPostWriteDiagnostics runs the post-write pass over every written file. It is
// serial and each file may wait for the language server, so it runs only when
// the caller asked for it.
func (t *TransactionApply) txPostWriteDiagnostics(ctx context.Context, a transactionApplyArgs, written []txPrepared, baselines map[string]*diagBaseline, notifyFailed map[string]bool) txDiagReport {
	if !a.AwaitDiagnostics && !a.FailOnNewErrors {
		return txDiagReport{}
	}
	rep := txDiagReport{files: make([]txFileDiag, 0, len(written))}
	for _, p := range written {
		uri := "file://" + p.path
		rep.files = append(rep.files, txFileDiag{
			path: p.path,
			diag: t.deps.postWriteDiagnostics(ctx, uri, p.before, p.after, a.txDiagOpts(notifyFailed[p.path]), baselines[p.path]),
		})
	}
	return rep
}

func (t *TransactionApply) txRollbackNewErrors(ctx context.Context, written []txPrepared, txl *txlog.Log, rep txDiagReport) error {
	rollback := t.txRollback(ctx, written, txl)
	var sb strings.Builder
	fmt.Fprintf(&sb, "transaction_apply: refused — %d of %d written %s introduced new errors, so %s (fail_on_new_errors).\n",
		txFilesWithNewErrors(rep), len(written), textfmt.Plural(len(written), "file", "files"), rollback.headline(len(written)))
	for _, f := range rep.files {
		if f.diag.delta.hasNewErrors() {
			fmt.Fprintf(&sb, "  %s:\n%s", f.path, renderNewErrorList(f.diag.delta))
		}
	}
	sb.WriteString(rollback.text())
	sb.WriteString("Inspect the reported file states before retrying.")
	sb.WriteString(rep.text())
	return &editLogicErr{withRevertNote(fmt.Errorf("%s", sb.String()), txRestoredReverted(written, rollback.restored))}
}

// txRestoredReverted lists the subset of written that rollbackVerified actually
// restored — the file it deliberately SKIPPED (changed outside plumb) is not
// reported as reverted, because it was not.
func txRestoredReverted(written []txPrepared, restored map[string]fileSnapshot) []revertedPath {
	out := make([]revertedPath, 0, len(restored))
	for _, p := range written {
		if _, ok := restored[p.path]; ok {
			out = append(out, revertedPath{path: p.path, before: p.before, after: p.after})
		}
	}
	return out
}

func txFilesWithNewErrors(rep txDiagReport) int {
	n := 0
	for _, f := range rep.files {
		if f.diag.delta.hasNewErrors() {
			n++
		}
	}
	return n
}

// txNotifyRestored tells the language server, caches and trackers about the
// files the rollback actually restored — a file left alone by the verification
// still holds what the transaction wrote, so it must NOT be announced as
// reverted.
func (t *TransactionApply) txNotifyRestored(ctx context.Context, written []txPrepared, restored map[string]fileSnapshot) {
	for _, p := range written {
		v, ok := restored[p.path]
		if !ok {
			continue
		}
		change := protocol.FileChanged
		if !p.existed {
			change = protocol.FileDeleted
		}
		t.deps.notifyReverted(ctx, p.path, "file://"+p.path, change, v)
	}
}

type txRollbackReport struct {
	restored map[string]fileSnapshot
	skipped  []string
	failed   []string
	journal  string
}

func (t *TransactionApply) txAbort(ctx context.Context, written []txPrepared, txl *txlog.Log, cause error) error {
	rollback := t.txRollback(ctx, written, txl)
	return withRevertNote(fmt.Errorf("%s: %w; %s.\n%s", t.tool, cause, rollback.headline(len(written)), rollback.text()),
		txRestoredReverted(written, rollback.restored))
}

func (t *TransactionApply) txRollback(ctx context.Context, written []txPrepared, txl *txlog.Log) txRollbackReport {
	rep := t.rollbackVerified(ctx, written)
	t.txNotifyRestored(ctx, written, rep.restored)
	if len(rep.failed) != 0 {
		if txl.Durable() {
			rep.journal = "Recovery journal retained for another recovery attempt after a daemon restart.\n"
		}
		return rep
	}
	if err := txl.Commit(); err != nil {
		rep.journal = fmt.Sprintf("Could not retire the recovery journal: %v\n", err)
	}
	return rep
}

func (r txRollbackReport) headline(total int) string {
	switch {
	case total == 0:
		return "no files were written"
	case len(r.restored) == total:
		return "the whole transaction was ROLLED BACK"
	default:
		return "the transaction was partially rolled back"
	}
}

func (r txRollbackReport) text() string {
	var b strings.Builder
	fmt.Fprintf(&b, "restored %d %s to their pre-transaction content.\n", len(r.restored), textfmt.Plural(len(r.restored), "file", "files"))
	if len(r.skipped) > 0 {
		fmt.Fprintf(&b, "NOT restored (changed or removed outside plumb):\n  %s\n", strings.Join(r.skipped, "\n  "))
	}
	if len(r.failed) > 0 {
		fmt.Fprintf(&b, "NOT restored (rollback I/O failed):\n  %s\n", strings.Join(r.failed, "\n  "))
	}
	b.WriteString(r.journal)
	return b.String()
}

// rollbackVerified uses the same check for write failures and diagnostic
// failures. Plumb's per-path locks cannot serialise a save from an editor.
func (t *TransactionApply) rollbackVerified(ctx context.Context, written []txPrepared) txRollbackReport {
	rep := txRollbackReport{restored: make(map[string]fileSnapshot, len(written))}
	for _, p := range written {
		if paths.Canonical(p.target) != p.target {
			rep.skipped = append(rep.skipped, p.path)
			continue
		}
		_, matches, err := p.version.Match(p.target)
		switch {
		case err != nil:
			rep.failed = append(rep.failed, fmt.Sprintf("%s: %v", p.path, err))
			continue
		case !matches:
			rep.skipped = append(rep.skipped, p.path)
			continue
		}
		res, err := t.undoOne(p)
		if err != nil {
			rep.failed = append(rep.failed, fmt.Sprintf("%s: %v", p.path, err))
			continue
		}
		t.deps.recordHistory(ctx, history.Change{
			Op:             history.OpRevert,
			Tool:           t.tool,
			Path:           p.path,
			Before:         history.SideFromBytes([]byte(p.after)),
			After:          txBeforeSide(p),
			RevertsOwnCall: true,
			Reason:         "tx_rollback",
		})
		rep.restored[p.path] = res.written
	}
	return rep
}

// undoOne puts one written file back: its old content, or nothing for a file this
// transaction created.
func (t *TransactionApply) undoOne(p txPrepared) (writeResult, error) {
	if !p.existed {
		return writeResult{}, os.Remove(p.target)
	}
	return t.write(p.target, []byte(p.before), p.perm, nil)
}
