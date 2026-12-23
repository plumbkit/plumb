package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/plumbkit/plumb/internal/history"
	"github.com/plumbkit/plumb/internal/lsp/protocol"
	"github.com/plumbkit/plumb/internal/mcp"
	"github.com/plumbkit/plumb/internal/paths"
	"github.com/plumbkit/plumb/internal/tools/txlog"
)

var transactionApplySchema = json.RawMessage(`{
  "type": "object",
  "properties": {
    "allow_nondurable": {
      "type": "boolean",
      "description": "Explicitly run without crash recovery when the journal cannot be established. In-process rollback still checks file versions. Default false."
    },
    "dirty_ok": {
      "type": "boolean",
      "description": "Allow files with uncommitted git changes (default false: refused)."
    },
    "await_diagnostics": {
      "type": "boolean",
      "description": "Wait for the language server and append a labelled 'diagnostics delta' per written file. Default false."
    },
    "fail_on_new_errors": {
      "type": "boolean",
      "description": "Roll back on confirmed new errors. Implies await_diagnostics."
    },
    "operations": {
      "type": "array",
      "description": "Per-file edit groups; all are validated before any write.",
      "items": {
        "type": "object",
        "properties": {
          "file_path": {
            "type": "string",
            "description": "File: absolute path, file:// URI, or workspace-relative."
          },
          "edits": {
            "type": "array",
            "description": "str_replace edits in order; each old_string must appear EXACTLY ONCE.",
            "items": {
              "type": "object",
              "properties": {
                "old_string": {"type": "string"},
                "new_string": {"type": "string"}
              },
              "required": ["old_string", "new_string"],
              "additionalProperties": false
            },
            "minItems": 1
          },
          "expected_mtime": {
            "type": "string",
            "description": "mtime from read_file; refuse if the file changed since."
          },
          "expected_sha": {
            "type": "string",
            "description": "sha256 from read_file; refuse if the content changed since."
          }
        },
        "required": ["file_path", "edits"],
        "additionalProperties": false
      },
      "minItems": 1,
      "maxItems": 50
    }
  },
  "required": ["operations"],
  "additionalProperties": false
}`)

// TransactionApply applies multi-file edits atomically:
//
//  1. Acquire per-path locks for every target ordered by canonical lock key
//     (deadlock-safe across concurrent transactions spelling paths differently).
//  2. Snapshot every target's content + mtime; validate every edit in memory.
//     If any edit fails (old_string missing/ambiguous, expected_mtime mismatch),
//     no writes happen.
//  3. Journal each preimage, then apply writes. On failure, restore only
//     files still holding what this transaction wrote.
//  4. notifyLSP + invalidateCache per file on success.
//
// Concurrency: per-path locks serialise with concurrent write_file / edit_file
// / delete_file / rename_file calls to the same paths. The transaction holds
// all locks for its duration — keep transactions small.
//
// Limits: up to 50 operations per call. Rate limit applies once per operation.
type TransactionApply struct {
	deps  WriteDeps
	tool  string // the name errors and history carry; change_set commits through here too
	write func(string, []byte, os.FileMode, beforeFilePublish) (writeResult, error)
}

func NewTransactionApply(deps WriteDeps) *TransactionApply {
	return &TransactionApply{deps: deps, tool: "transaction_apply", write: safeWriteStaged}
}

func (*TransactionApply) Name() string                 { return "transaction_apply" }
func (*TransactionApply) InputSchema() json.RawMessage { return transactionApplySchema }
func (*TransactionApply) Description() string {
	return "Apply str_replace edits across up to 50 files. Validates and journals before writing. " +
		"Use for coordinated changes that should be reviewed together. Rollback preserves intervening edits and reports restore failures."
}

type txOperation struct {
	Path          string    `json:"file_path"`
	Edits         []strEdit `json:"edits"`
	ExpectedMtime string    `json:"expected_mtime"`
	ExpectedSha   string    `json:"expected_sha"`
}

type transactionApplyArgs struct {
	AllowNondurable  bool          `json:"allow_nondurable"`
	DirtyOk          bool          `json:"dirty_ok"`
	AwaitDiagnostics bool          `json:"await_diagnostics"`
	FailOnNewErrors  bool          `json:"fail_on_new_errors"`
	Operations       []txOperation `json:"operations"`
}

// txPrepared is the in-memory result of validating one operation: the
// pre-edit content, the post-edit content, the file's pre-write mtime, and
// the file mode for the eventual safeWrite. written is filled in by the write
// phase: the version the transaction published (writeResult.written).
type txPrepared struct {
	path     string
	target   string
	before   string
	after    string
	preMtime time.Time
	perm     os.FileMode
	written  fileSnapshot
	version  txlog.WriteVersion
	existed  bool
}

func (t *TransactionApply) Execute(ctx context.Context, raw json.RawMessage) (string, error) {
	if out, staged, err := t.deps.stageInstead(ctx, "transaction_apply", raw, func(d WriteDeps) toolExecutor { return NewTransactionApply(d) }); staged {
		return out, err
	}
	a, err := parseTransactionArgs(raw)
	if err != nil {
		return "", err
	}
	if err := t.txCheckRateLimits(ctx, a); err != nil {
		return "", err
	}

	// Resolve every operation path against the pinned workspace once, up front,
	// so the boundary check, locking, validation, and write all see the same
	// absolute path (a relative path would otherwise resolve against the daemon
	// CWD downstream).
	for i := range a.Operations {
		p, err := t.deps.resolvePath(ctx, a.Operations[i].Path)
		if err != nil {
			return "", err
		}
		a.Operations[i].Path = p
	}

	paths, err := t.txCanonicalPaths(ctx, a.Operations)
	if err != nil {
		return "", err
	}

	// Acquire per-path locks in canonical lock-key order (deadlock-safe with
	// parallel txs naming one path set by different spellings).
	unlocks := make([]func(), 0, len(paths))
	for _, p := range paths {
		unlocks = append(unlocks, lockPath(p))
	}
	defer func() {
		for _, u := range unlocks {
			u()
		}
	}()

	if err := txDirtyCheck(ctx, t.deps, paths, a.DirtyOk); err != nil {
		return "", err
	}

	prepared, err := txPhase1Validate(a.Operations, t.deps.reads(ctx), t.deps.staleAttrib(ctx))
	if err == nil {
		err = t.deps.refuseHeldOps(ctx, prepared)
	}
	if err != nil {
		return "", err
	}

	return t.txApplyPrepared(ctx, a, prepared)
}

func (t *TransactionApply) txApplyPrepared(ctx context.Context, a transactionApplyArgs, prepared []txPrepared) (string, error) {
	var compiled compileGateResult
	if a.FailOnNewErrors {
		files := make([]overlayFile, len(prepared))
		for i, p := range prepared {
			files[i] = overlayFile{path: p.path, content: []byte(p.after)}
		}
		var err error
		if compiled, err = t.deps.compileGate(ctx, "transaction_apply", files); err != nil {
			return "", err
		}
		a.FailOnNewErrors = !compiled.passed // else the compiler has answered what the post-write gate waits to ask
	}
	// Baselines must predate the writes, so the per-file differential can tell an
	// error this transaction introduced from one already there.
	baselines := t.txCaptureBaselines(ctx, a, prepared)

	written, txl, err := t.txPhase2Write(ctx, prepared, a.AllowNondurable)
	if err != nil {
		return "", err
	}
	if !a.FailOnNewErrors {
		// Ungated: the transaction is ACCEPTED the moment its writes land, so the
		// durable log closes here — before the notify pass, exactly as it did
		// before the gate existed. Holding it open any longer would mean a daemon
		// restart during, say, an await_diagnostics wait REVERTED a transaction
		// that had already succeeded: a behaviour change for a call that never
		// asked for the gate.
		if err := txl.Commit(); err != nil {
			return "", t.txAbort(ctx, written, txl, err)
		}
	}

	notifyFailed := t.txPhase3Notify(ctx, written)
	diag := t.txPostWriteDiagnostics(ctx, a, written, baselines, notifyFailed)
	if a.FailOnNewErrors {
		if diag.anyNewErrors() {
			// Still holding every per-path lock: write, analysis and rollback are
			// one critical section for the whole batch.
			return "", t.txRollbackNewErrors(ctx, written, txl, diag)
		}
		// Gated and accepted: only NOW is the transaction final. The log stayed
		// open across the gate on purpose — a crash mid-gate replays back to the
		// pre-transaction state, which is the same answer the gate would have
		// given.
		if err := txl.Commit(); err != nil {
			return "", t.txAbort(ctx, written, txl, err)
		}
	}

	var result strings.Builder
	result.WriteString(formatTransactionResult(ctx, t.deps, "transaction applied", written))
	if compiled.note != "" {
		result.WriteString("\n" + compiled.note + "\n")
	}
	if a.AllowNondurable {
		result.WriteString("\nCrash recovery was disabled for this transaction (allow_nondurable).\n")
	}
	for _, w := range written {
		t.deps.notifyTopology(w.path)
		result.WriteString(t.deps.reportQuality(ctx, w.path))
	}
	result.WriteString(diag.text())
	return result.String(), nil
}

func parseTransactionArgs(raw json.RawMessage) (transactionApplyArgs, error) {
	var a transactionApplyArgs
	if err := json.Unmarshal(raw, &a); err != nil {
		return a, fmt.Errorf("transaction_apply: invalid arguments: %w", err)
	}
	if len(a.Operations) == 0 {
		return a, errors.New("transaction_apply: at least one operation required")
	}
	if len(a.Operations) > 50 {
		return a, fmt.Errorf("transaction_apply: at most 50 operations per call, got %d", len(a.Operations))
	}
	return a, nil
}

func (t *TransactionApply) txCheckRateLimits(ctx context.Context, a transactionApplyArgs) error {
	for i := range a.Operations {
		if !t.deps.limiter(ctx).Allow() {
			return rateLimitError(fmt.Sprintf("transaction_apply (op %d/%d)", i+1, len(a.Operations)), t.deps.limiter(ctx))
		}
	}
	return nil
}

// txCanonicalPaths deduplicates and sorts the operation paths by their
// canonical LOCK KEY, not their raw spelling. Two spellings of one path —
// a symlinked parent, a platform alias, a path about to be created — are
// one path for locking, dedup and ordering purposes: a raw dedup would
// let both through and the two lockPath calls would take the same
// non-reentrant mutex twice (self-deadlock), and a raw sort would let two
// concurrent transactions acquire one key set in opposite orders (cycle).
func (t *TransactionApply) txCanonicalPaths(ctx context.Context, ops []txOperation) ([]string, error) {
	out := make([]string, 0, len(ops))
	seen := make(map[string]struct{}, len(ops))
	for _, op := range ops {
		p := paths.URIToPath(op.Path)
		if err := t.deps.checkBoundary(ctx, p); err != nil {
			return nil, fmt.Errorf("transaction_apply: %w", err)
		}
		key := lockPathKey(p)
		if _, dup := seen[key]; dup {
			return nil, &editLogicErr{fmt.Errorf(
				"transaction_apply: path %q appears in multiple operations (possibly under a second spelling) — combine them into one operation with multiple edits", p,
			)}
		}
		seen[key] = struct{}{}
		out = append(out, p)
	}
	key := make(map[string]string, len(out))
	for _, p := range out {
		key[p] = lockPathKey(p)
	}
	sort.Slice(out, func(i, j int) bool { return key[out[i]] < key[out[j]] })
	return out, nil
}

// txPhase1Validate validates every operation in memory. No writes happen. reads
// is the session's read tracker, for the same-mtime content check; att names who
// changed a file whose version guard refuses (nil adds nothing).
func txPhase1Validate(ops []txOperation, reads *ReadTracker, att staleAttrib) ([]txPrepared, error) {
	prepared := make([]txPrepared, 0, len(ops))
	for i, op := range ops {
		p, err := txValidateOp(i, op, paths.URIToPath(op.Path), reads, att)
		if err != nil {
			return nil, err
		}
		prepared = append(prepared, p)
	}
	return prepared, nil
}

// txValidateOp validates a single operation against the current on-disk state
// and returns the prepared in-memory result.
func txValidateOp(i int, op txOperation, path string, reads *ReadTracker, att staleAttrib) (txPrepared, error) {
	info, err := os.Stat(path)
	if err != nil {
		return txPrepared{}, &editLogicErr{fmt.Errorf("transaction_apply: op[%d]: stat %q: %w", i, path, err)}
	}
	if op.ExpectedMtime != "" {
		want, perr := time.Parse(time.RFC3339Nano, op.ExpectedMtime)
		if perr != nil {
			return txPrepared{}, badArgument(&editLogicErr{fmt.Errorf("transaction_apply: op[%d]: expected_mtime not RFC3339Nano: %w", i, perr)})
		}
		if !info.ModTime().Equal(want) {
			return txPrepared{}, staleRead(&editLogicErr{fmt.Errorf(
				"transaction_apply: op[%d]: %q changed since you read it (expected %s, got %s)%s",
				i, path, want.Format(time.RFC3339Nano), info.ModTime().Format(time.RFC3339Nano),
				causeTail(att, path, staleEvidence{tokenMtime: want, tokenSHA: op.ExpectedSha}),
			)})
		}
		if op.ExpectedSha == "" {
			if readSha, cur, changed := changedAtSameMtime(reads, path, want); changed {
				return txPrepared{}, staleRead(&editLogicErr{fmt.Errorf(
					"transaction_apply: op[%d]: %q changed since you read it (same mtime, different content)\n"+
						"  read sha256:    %s\n"+
						"  current sha256: %s%s",
					i, path, readSha, cur,
					causeTail(att, path, staleEvidence{tokenMtime: want, curSHA: cur}),
				)})
			}
		}
	}
	if op.ExpectedSha != "" {
		current, err := fileSHA256(path)
		if err != nil {
			return txPrepared{}, ioFailure(&editLogicErr{fmt.Errorf("transaction_apply: op[%d]: computing sha256 of %q: %w", i, path, err)})
		}
		if current != op.ExpectedSha {
			return txPrepared{}, staleRead(&editLogicErr{fmt.Errorf(
				"transaction_apply: op[%d]: %q content has changed since you read it\n"+
					"  expected sha256: %s\n"+
					"  current  sha256: %s%s",
				i, path, op.ExpectedSha, current,
				causeTail(att, path, staleEvidence{tokenSHA: op.ExpectedSha, curSHA: current}),
			)})
		}
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return txPrepared{}, ioFailure(&editLogicErr{fmt.Errorf("transaction_apply: op[%d]: read %q: %w", i, path, err)})
	}
	before := string(data)
	content := before
	for j, edit := range op.Edits {
		if edit.OldStr == "" {
			return txPrepared{}, &editLogicErr{fmt.Errorf("transaction_apply: op[%d].edits[%d]: old_string must not be empty", i, j)}
		}
		oldStr := matchLineEndings(edit.OldStr, content)
		newStr := matchLineEndings(edit.NewStr, content)
		count := strings.Count(content, oldStr)
		switch count {
		case 0:
			return txPrepared{}, &editLogicErr{fmt.Errorf(
				"transaction_apply: op[%d].edits[%d]: old_string not found in %q",
				i, j, path,
			)}
		case 1:
			content = strings.Replace(content, oldStr, newStr, 1)
		default:
			return txPrepared{}, &editLogicErr{fmt.Errorf(
				"transaction_apply: op[%d].edits[%d]: old_string appears %d times in %q — must be unique",
				i, j, count, path,
			)}
		}
	}
	return txPrepared{
		path:     path,
		target:   paths.Canonical(path),
		before:   before,
		after:    content,
		preMtime: info.ModTime(),
		perm:     info.Mode().Perm(),
		existed:  true,
	}, nil
}

func (t *TransactionApply) txPhase2Write(ctx context.Context, prepared []txPrepared, allowNondurable bool) ([]txPrepared, *txlog.Log, error) {
	txl, err := t.txPrepareJournal(ctx, prepared, allowNondurable)
	if err != nil {
		return nil, nil, err
	}
	written := make([]txPrepared, 0, len(prepared))
	for i, p := range prepared {
		res, err := t.write(p.target, []byte(p.after), p.perm, func(info os.FileInfo, staged fileSnapshot) error {
			p.version = txlog.VersionOf(info, staged.sha)
			if err := txl.RecordPublication(i, p.version); err != nil {
				return fmt.Errorf("cannot record staged recovery version: %w", err)
			}
			return txCheckUnchanged(p)
		})
		if err != nil {
			return nil, nil, t.txAbort(ctx, written, txl, fmt.Errorf("write %q: %w", p.path, err))
		}
		p.written = res.written
		t.deps.recordHistory(ctx, history.Change{
			Op:     opFor(p),
			Tool:   t.tool,
			Path:   p.path,
			Before: txBeforeSide(p),
			After:  history.SideFromBytes([]byte(p.after)),
		})
		written = append(written, p)
	}
	return written, txl, nil
}

func (t *TransactionApply) txPrepareJournal(ctx context.Context, prepared []txPrepared, allowNondurable bool) (*txlog.Log, error) {
	if allowNondurable {
		return &txlog.Log{}, nil
	}
	var workspace string
	if t.deps.WorkspaceFn != nil {
		workspace = t.deps.WorkspaceFn(ctx)
	}
	txl, err := txlog.Begin(workspace, mcp.CallIDFromCtx(ctx))
	if err != nil {
		return nil, fmt.Errorf("%s: cannot start recovery journal: %w; repair the journal location or explicitly opt out with allow_nondurable", t.tool, err)
	}
	if !txl.Durable() {
		return nil, badArgument(errors.New("transaction_apply: no recovery journal; initialise the workspace with plumb init or opt out with allow_nondurable"))
	}
	for _, p := range prepared {
		record := func() error { return txl.RecordWrite(p.target, []byte(p.before), p.perm) }
		if !p.existed {
			record = func() error { return txl.RecordCreate(p.target) }
		}
		if err := record(); err != nil {
			return nil, errors.Join(fmt.Errorf("%s: cannot record recovery snapshot: %w; address the journal error or explicitly opt out with allow_nondurable", t.tool, err), txl.Commit())
		}
	}
	return txl, nil
}

func txCheckUnchanged(p txPrepared) error {
	if paths.Canonical(p.path) != p.target {
		return fmt.Errorf("%q changed target during transaction", p.path)
	}
	info, err := os.Stat(p.target)
	if !p.existed && os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("stat %q before write: %w", p.path, err)
	}
	if !p.existed {
		return fmt.Errorf("%q was created by someone else during transaction", p.path)
	}
	if !info.ModTime().Equal(p.preMtime) {
		return fmt.Errorf("%q changed during transaction (mtime moved)", p.path)
	}
	sha, err := fileSHA256(p.target)
	if err != nil {
		return fmt.Errorf("read %q before write: %w", p.path, err)
	}
	if sha != sha256OfString(p.before) {
		return fmt.Errorf("%q changed during transaction (contents moved)", p.path)
	}
	return nil
}

// txPhase3Notify sends LSP notifications and invalidates the symbol cache for
// every successfully written file. It reports, per path, whether a notification
// FAILED: a server that was not told a file changed cannot produce diagnostics
// that reflect this transaction, and the post-write pass must not read a
// coincidental publish as confirmation.
func (t *TransactionApply) txPhase3Notify(ctx context.Context, written []txPrepared) map[string]bool {
	failed := make(map[string]bool, len(written))
	for _, p := range written {
		uri := "file://" + p.path
		change := protocol.FileChanged
		if !p.existed {
			change = protocol.FileCreated
		}
		if err := notifyLSP(ctx, t.deps.Client, p.path, change); err != nil {
			failed[p.path] = true
			slog.Warn("transaction_apply: LSP notification failed", "path", p.path, "err", err)
		}
		if t.deps.PostWriteNotifyFn != nil {
			if err := t.deps.PostWriteNotifyFn(ctx, p.path); err != nil {
				failed[p.path] = true
				slog.Warn("transaction_apply: post-write adapter notification failed", "path", p.path, "err", err)
			}
		}
		invalidateCache(t.deps.Cache, uri)
		t.deps.recordWritten(ctx, p.path, p.written)
	}
	return failed
}

// formatTransactionResult renders the response: the header, the relay
// instruction once when any file's diff rendered, then each file as a summary
// line with its own diff beneath. The diffs are computed first so the
// instruction can sit above them — a truncated response must not lose it —
// while each file's diff still follows that file's summary.
func formatTransactionResult(ctx context.Context, deps WriteDeps, headline string, written []txPrepared) string {
	diffs := make([]string, len(written))
	if deps.showWriteDiff(ctx) {
		for i, p := range written {
			diffs[i] = deps.gatedDiff(ctx, p.path, unifiedDiff(p.path, p.before, p.after))
		}
	}
	var sb strings.Builder
	totalBytes := 0
	for _, p := range written {
		totalBytes += len(p.after)
	}
	fmt.Fprintf(&sb, "%s: %d files updated (%d bytes total)\n", headline, len(written), totalBytes)
	if relay := deps.relayNoteFor(ctx, diffs...); relay != "" {
		sb.WriteString(relay)
		sb.WriteByte('\n')
	}
	for i, p := range written {
		summary := summariseLineChanges(p.before, p.after)
		fmt.Fprintf(&sb, "  %s", p.path)
		if summary != "" {
			fmt.Fprintf(&sb, " — %s", summary)
		}
		sb.WriteByte('\n')
		if diffs[i] != "" {
			sb.WriteString(diffs[i])
			sb.WriteByte('\n')
		}
	}
	return strings.TrimRight(sb.String(), "\n")
}

func opFor(p txPrepared) history.Op {
	if !p.existed {
		return history.OpCreate
	}
	return history.OpUpdate
}

func txBeforeSide(p txPrepared) history.Side {
	if !p.existed {
		return history.Side{}
	}
	return history.SideFromBytes([]byte(p.before))
}
