package tools

import (
	"context"
	"path/filepath"
	"time"

	"github.com/plumbkit/plumb/internal/cache"
	"github.com/plumbkit/plumb/internal/callphase"
	"github.com/plumbkit/plumb/internal/history"
	"github.com/plumbkit/plumb/internal/lsp"
	"github.com/plumbkit/plumb/internal/paths"
)

// QualityReportFn is a function that runs post-write quality analysis on path
// and returns a formatted findings section ("\ncode quality (...):\n  ...").
// Returns "" when analysis is disabled, no analyser supports the file, or
// there are no findings. nil is a no-op. Intended to be assigned to
// WriteDeps.QualityReport.
type QualityReportFn = func(ctx context.Context, path string) string

// TopologyNotifyFn is called after a successful write to enqueue the written
// path for topology re-indexing. path is the absolute path to the written file.
// nil is a no-op.
type TopologyNotifyFn = func(path string)

// WriteDeps bundles the dependencies every file-mutating tool needs.
// Pulling these into one struct stops the constructor signatures from
// growing every time we add a cross-cutting concern (rate limit, strict
// mode, post-write diagnostics, etc.).
//
// All fields are optional and nil-safe: a freshly-constructed WriteDeps{}
// behaves like "no LSP client, no cache, no diagnostics, no limit, no
// strict mode, no read tracking" — useful for unit tests.
//
// Concurrency: WriteDeps is read-only after construction; embedded objects
// (RateLimiter, ReadTracker, *cache.Cache) have their own locking.
type WriteDeps struct {
	// Client is the LSP client used to send didChangeWatchedFiles. nil
	// skips LSP notification (tests, headless mode).
	Client lsp.Client
	// Cache is the symbol cache that gets invalidated by URI after every
	// successful write. nil skips invalidation.
	Cache *cache.Cache
	// Diag is the diagnostics source polled after a write so the tool can
	// append fresh errors/warnings to its output. nil skips the post-write
	// diagnostics window.
	Diag postWriteDiagSource
	// Limiter caps how many write operations a session may issue per
	// minute. nil disables rate limiting.
	Limiter *RateLimiter
	// LimiterFor, when set, resolves the rate limiter for the logical agent
	// carried in the call ctx (a shared connection budgets each agent
	// independently). It takes precedence over Limiter when it returns non-nil.
	LimiterFor func(ctx context.Context) *RateLimiter
	// Strict, when non-nil, reports whether strict mode applies to this
	// call (per the resolved per-workspace [edits].strict config and the
	// PLUMB_STRICT_EDITS env var). nil falls back to env-only.
	Strict StrictModeFn
	// Reads is the per-session ReadTracker that record_file populates and
	// edit_file consults in strict mode. nil disables per-session
	// tracking (strict mode becomes a no-op for the requires-read check).
	Reads *ReadTracker
	// ReadsFor, when set, resolves the ReadTracker for the logical agent in the
	// call ctx. Takes precedence over Reads when it returns non-nil.
	ReadsFor func(ctx context.Context) *ReadTracker
	// Writes is the per-session WriteTracker recording paths plumb has written
	// this session. The dirty-guard consults it so re-editing a file plumb
	// itself wrote is never blocked, while pre-existing uncommitted work still
	// requires dirty_ok. nil disables session-awareness (every dirty file then
	// blocks unless dirty_ok is set).
	Writes *WriteTracker
	// WritesFor, when set, resolves the WriteTracker for the logical agent in
	// the call ctx. Takes precedence over Writes when non-nil.
	WritesFor func(ctx context.Context) *WriteTracker
	// FileWrites reads the recorded writes to files, for a commit of the caller's own
	// changes (git_own_plan.go). nil makes own_changes refuse.
	FileWrites FileWritesFn
	// Boundary rejects paths outside the workspace pinned to this MCP
	// connection. nil disables boundary checks (tests / unattached sessions).
	Boundary BoundaryGuard
	// Contested, when non-nil, reports whether the connection's workspace pin is
	// contested (several agents multiplexing one serve without an identity —
	// issue #182). When it reports true, a RELATIVE path argument is refused at
	// resolvePath (see ContestedRelativePathError); an absolute path still
	// resolves and is then checked by Boundary as usual. nil means never
	// contested.
	Contested ContestedFn
	// PostWriteDiagWindow is how long write/edit tools wait for the LSP
	// server to re-publish diagnostics after a successful write. Zero means
	// "use the 300 ms default" (back-compat for test setups that use
	// WriteDeps{}). Negative means "disabled — skip the wait entirely".
	PostWriteDiagWindow time.Duration
	// PostWriteDiagWindowFn, when set, overrides PostWriteDiagWindow at call
	// time. The daemon uses this so project config loaded after tool
	// registration affects subsequent writes.
	PostWriteDiagWindowFn func() time.Duration
	// DiagWait, when non-nil, adapts the post-write diagnostics wait to the
	// language server's observed re-publish latency — the configured window is
	// treated as a ceiling. Shared per connection so all write tools learn
	// together. nil disables adaptation (the full window is always used).
	DiagWait *DiagWaitEstimator
	// CrossFileDiag enables the cross-file post-write diagnostics sweep: after a
	// write, plumb reports NEW errors the edit introduced in OTHER files (see
	// post_write_diag_crossfile.go). Off in a bare WriteDeps{}; the daemon sets
	// CrossFileDiagFn from [edits].post_write_cross_file.
	CrossFileDiag bool
	// CrossFileDiagFn, when set, overrides CrossFileDiag at call time so project
	// config loaded after tool registration takes effect.
	CrossFileDiagFn func() bool
	// CrossFileSettle is the bounded grace the cross-file sweep waits for
	// dependent-file diagnostics to land before comparing. Zero compares
	// immediately.
	CrossFileSettle time.Duration
	// CrossFileSettleFn, when set, overrides CrossFileSettle at call time.
	CrossFileSettleFn func() time.Duration
	// ConcurrentWriteSkew is the clock-skew allowance for edit_file's
	// post-rename mtime check. Zero falls back to the 100 ms compiled-in
	// default. Increase on slow filesystems (network mounts, FUSE).
	ConcurrentWriteSkew time.Duration
	// ConcurrentWriteSkewFn, when set, overrides ConcurrentWriteSkew at call
	// time.
	ConcurrentWriteSkewFn func() time.Duration
	// WorkspaceFn returns the resolved workspace root for the current session.
	// Used by transaction_apply to locate .plumb/tx-log/ for the durable
	// rollback log. Without a workspace, transaction_apply requires an
	// explicit allow_nondurable opt-out.
	WorkspaceFn func(ctx context.Context) string
	// TaskEnvRefusal, when non-nil, refuses a run_task call's per-call env
	// changes (its env and unset arguments): the name shape, the loader and
	// execution-steering taxonomy, and one name in both lists. The cli seam wires
	// config.ValidateTaskEnvOverrides, because that taxonomy is config's and this
	// package does not import config.
	//
	// nil means run_task REFUSES any env/unset argument rather than applying an
	// unvalidated one. That direction is deliberate: a second NewTasks caller with
	// its own resolver must not be able to skip the rule by forgetting to wire it
	// (#634 review).
	TaskEnvRefusal func(set map[string]string, unset []string) error
	// ShowWriteDiff, when true, appends a diff of the change to every
	// content-changing write response: create, update, delete, rename, copy and
	// revert alike (write_diff_response.go owns the policy). Defaults to true
	// (zero value of bool is false, but callers should set this from the
	// resolved config). Set to false for implicit-verification mode (tokens
	// matter more than inline confirmation).
	ShowWriteDiff bool
	// ShowWriteDiffFn, when set, overrides ShowWriteDiff at call time.
	ShowWriteDiffFn func() bool
	// RelayDiff, when true, appends one line asking the agent to show the diff
	// to the user. Wired from [edits].relay_write_diff (default false). A bare
	// WriteDeps{} leaves it off, exactly like ShowWriteDiff, so unit tests see
	// the unchanged response unless they opt in.
	RelayDiff bool
	// RelayDiffFn, when set, overrides RelayDiff at call time.
	RelayDiffFn func() bool
	// SensitivePathFn reports whether a change's content must be withheld from a
	// RESPONSE (rendered as a marker, never as bytes). path is the file the
	// change landed in and from is its copy/rename source, or "". The pair is ONE
	// change: the daemon wires this to the same decision the history store takes
	// for it, so the transcript and history.db agree about which content may be
	// seen. nil withholds nothing.
	SensitivePathFn func(ctx context.Context, path, from string) bool
	// BlockDirtyFn reports whether the dirty-guard is enabled for this call
	// (the resolved [edits].block_dirty_writes / PLUMB_BLOCK_DIRTY_WRITES). When
	// it returns false the guard is a no-op — a destructive write to a
	// pre-existing dirty file is allowed without dirty_ok. nil means "enabled"
	// (blockDirty defaults to true) so a bare WriteDeps{} keeps the safe default.
	BlockDirtyFn func() bool
	// PostWriteNotifyFn, when non-nil, is called after a successful
	// notifyLSP to perform any adapter-specific post-write notification.
	// The daemon sets this for Java workspaces to send DidOpen + DidClose so
	// jdtls emits diagnostics for modified files (unlike gopls/pyright, jdtls
	// only publishes diagnostics for open documents). nil is a no-op.
	PostWriteNotifyFn func(ctx context.Context, path string) error
	// QualityReport, when non-nil, is called after a successful write to run
	// offline quality analysis on the written path. Returns a formatted
	// findings section appended to the tool response, or "" if no findings
	// or analysis is disabled for this session.
	QualityReport QualityReportFn
	// TopologyNotify, when non-nil, is called after a successful write to
	// enqueue the written path for topology re-indexing. path is the absolute
	// path to the written file. nil is a no-op.
	TopologyNotify TopologyNotifyFn
	// ChangeSetFor says whose change set a write belongs to (changeset_route.go). nil means
	// there are none, and every write goes to disk.
	ChangeSetFor ChangeSetCallerFn
	// Undo, when non-nil, records the single most recent revertible write per
	// path so undo_edit can safely revert it. nil disables undo capture.
	Undo *UndoStore
	// UndoFor, when set, resolves the UndoStore for the logical agent in the
	// call ctx. Takes precedence over Undo when it returns non-nil.
	UndoFor func(ctx context.Context) *UndoStore
	// HistoryFn, when non-nil, receives every successful write from mutating
	// tools to record in write-diff history. nil disables history recording.
	HistoryFn func(ctx context.Context, c history.Change)
	// HistoryEnabledFn reports whether write-diff history is enabled for this
	// session/call. nil means enabled when HistoryFn is non-nil.
	HistoryEnabledFn func() bool
	// WritersSinceFn, when non-nil, lets a stale-read refusal name who changed the
	// file: it looks up the recorded writes to a path from the version the caller
	// last held to now (stale_attrib.go). It is called only on a refusal path and
	// under a time budget, never on a clean write. nil is "history unavailable":
	// the refusal still says what it said, and names its cause as unknown.
	WritersSinceFn WritersSinceFn
	// CoverageFn, when non-nil, reports how far history can vouch for the project a
	// path lies in (when it began, its last dropped write, its last prune), so a refusal
	// does not call a change "outside plumb" while a plumb write of that age may have
	// left no row. nil cannot vouch: such a refusal is unknown.
	CoverageFn CoverageFn
	// StaleSymbols lets a peer cause line name the functions the peer changed.
	StaleSymbols StaleSymbolHooks
	// Holds refuses a write to a function a peer is drafting (changeset_hold.go).
	Holds HoldHooks
	// stageHeld replaces the hold check for a write redirected to a draft, whose path is
	// not the file's own.
	stageHeld func(ctx context.Context, tool, path string, before, after []byte) error
	// SettingsFor, when set, resolves every per-project write setting above
	// (strict, the dirty guard, the diagnostics windows, the diff relay and
	// history) for the CALLER in ctx, and takes precedence over each Fn and
	// plain field. The daemon wires it: on a shared connection an agent pinned
	// to another project writes under that project's [edits] and [history],
	// never the connection's. See write_settings.go.
	SettingsFor WriteSettingsFn
	// LandingGuardsFor, when set, reports the strict mode and dirty guard of
	// the project a write to path LANDS in. Both keys can only tighten, so a
	// write is held to the stricter of the caller's and the landing project's
	// (strictAt, blockDirtyAt): writing into a nested project, or another root,
	// that sets strict = true is strict whoever's project the caller works in.
	LandingGuardsFor func(ctx context.Context, path string) (strict, blockDirty bool)
	// Owed is the per-session ledger of writes whose post-write diagnostics
	// were never confirmed, so a later confirmed pass on the same
	// file names the errors they left behind. nil disables it.
	Owed *DiagLedger
	// OwedFor, when set, resolves the ledger for the logical agent in the call
	// ctx. Takes precedence over Owed when it returns non-nil.
	OwedFor func(ctx context.Context) *DiagLedger
}

// limiter resolves the rate limiter for this call: the per-logical-agent limiter
// (LimiterFor) on a shared connection, else the connection-level Limiter.
// nil-safe — a bare WriteDeps{} has neither and disables limiting.
func (d WriteDeps) limiter(ctx context.Context) *RateLimiter {
	if d.LimiterFor != nil {
		if l := d.LimiterFor(ctx); l != nil {
			return l
		}
	}
	return d.Limiter
}

// reads resolves the ReadTracker for this call: per-logical-agent (ReadsFor) on
// a shared connection, else the connection-level Reads.
func (d WriteDeps) reads(ctx context.Context) *ReadTracker {
	if d.ReadsFor != nil {
		if r := d.ReadsFor(ctx); r != nil {
			return r
		}
	}
	return d.Reads
}

// writes resolves the WriteTracker for this call: per-logical-agent (WritesFor)
// on a shared connection, else the connection-level Writes.
func (d WriteDeps) writes(ctx context.Context) *WriteTracker {
	if d.WritesFor != nil {
		if w := d.WritesFor(ctx); w != nil {
			return w
		}
	}
	return d.Writes
}

// undo resolves the UndoStore for this call: per-logical-agent (UndoFor) on a
// shared connection, else the connection-level Undo.
func (d WriteDeps) undo(ctx context.Context) *UndoStore {
	if d.UndoFor != nil {
		if u := d.UndoFor(ctx); u != nil {
			return u
		}
	}
	return d.Undo
}

// longPostWriteDiagWindow is the wait used when a write tool requests an
// authoritative post-write diagnostics pass (await_diagnostics:true). It is far
// longer than the default adaptive window so the language server almost always
// re-publishes within it — giving the agent a trustworthy "did my change
// compile?" answer without shelling out to a build.
const longPostWriteDiagWindow = 5 * time.Second

// capturePreWriteBaseline snapshots the language server's pre-write state for a
// write to uri. It ALWAYS records the edited file's own diagnostics (used by the
// single-file differential block) when a Diag source is wired, and ADDITIONALLY
// records a whole-workspace error baseline (for the cross-file sweep) when that
// sweep is enabled and the source can serve one. Returns nil only when no Diag
// source is wired. Callers MUST invoke this BEFORE the write mutates the file, so
// the baseline reflects the pre-edit language-server state.
func (d WriteDeps) capturePreWriteBaseline(ctx context.Context, uri string) *diagBaseline {
	if d.Diag == nil {
		return nil
	}
	defer callphase.Begin(ctx, callphase.DiagBaseline)()
	published := lastPublished(ctx, d.Diag, uri)
	var b *diagBaseline
	if d.crossFileEnabled(ctx) {
		b = newDiagBaseline(ctx, d.Diag, published) // nil when the source cannot serve a whole-workspace snapshot
	}
	if b == nil {
		b = &diagBaseline{at: time.Now()}
	}
	b.editedURI = uri
	b.editedPre = withPublished(d.Diag.Diagnostics(uri), published[uri])
	if l := d.owedLedger(ctx); l != nil {
		if verified, writes, ok := l.pending(uri, stampOf(uri)); ok {
			b.verifiedPre, b.owedWrites = verified, writes
		}
		b.published = len(b.editedPre) > 0 || everPublished(ctx, d.Diag, uri)
	}
	return b
}

// workspaceRoot resolves this connection's workspace root, or "" when none is
// wired. Used to relativise paths in responses.
func (d WriteDeps) workspaceRoot() string {
	if d.WorkspaceFn == nil {
		return ""
	}
	return d.WorkspaceFn(context.Background())
}

// reportQuality invokes QualityReport if set and returns its output.
func (d WriteDeps) reportQuality(ctx context.Context, path string) string {
	if d.QualityReport == nil {
		return ""
	}
	defer callphase.Begin(ctx, callphase.Quality)()
	return d.QualityReport(ctx, path)
}

// notifyTopology enqueues path for topology re-indexing when TopologyNotify is wired.
func (d WriteDeps) notifyTopology(path string) {
	if d.TopologyNotify != nil {
		d.TopologyNotify(path)
	}
}

// recordUndo snapshots a successful write so undo_edit can revert it. before is
// the file content prior to the write ("" with existedBefore=false for a
// creation); after is the content plumb wrote. A before larger than the
// snapshot cap is skipped, so undo is simply unavailable for very large files.
// nil-safe (no-op when no UndoStore resolves). The UndoStore is resolved per
// logical agent, so one agent's snapshot never overwrites another's.
func (d WriteDeps) recordUndo(ctx context.Context, path, before, after string, existedBefore bool, tool string) {
	defer callphase.Begin(ctx, callphase.Undo)()
	u := d.undo(ctx)
	if u == nil {
		return
	}
	if len(before) > maxUndoSnapshotBytes {
		return
	}
	u.Record(path, undoSnapshot{
		before:        before,
		existedBefore: existedBefore,
		afterSHA:      sha256OfString(after),
		tool:          tool,
	})
}

func (d WriteDeps) checkBoundary(ctx context.Context, path string) error {
	return d.Boundary.check(ctx, path)
}

// writeTarget resolves a path argument and checks that this call may write there.
func (d WriteDeps) writeTarget(ctx context.Context, arg string) (string, error) {
	path, err := d.resolvePath(ctx, arg)
	if err != nil {
		return "", err
	}
	return path, d.checkBoundary(ctx, path)
}

// resolvePath resolves a path argument against the connection's pinned
// workspace. It strips a leading file:// scheme and, when the remainder is
// relative and WorkspaceFn resolves a root, anchors it there
// (filepath.Join(root, path)). An absolute path is returned unchanged; a
// relative path with no resolvable workspace is returned cleaned but still
// relative, so the boundary check rejects it rather than the tool silently
// touching a daemon-CWD-relative file. nil/empty WorkspaceFn is a no-op,
// preserving WriteDeps{} test setups. The resolved path must feed BOTH the
// boundary check and the filesystem operation.
//
// A non-empty relative path is refused outright when d.Contested reports true
// (see ContestedRelativePathError); an absolute path is unaffected.
func (d WriteDeps) resolvePath(ctx context.Context, path string) (string, error) {
	p := paths.URIToPath(path)
	if !filepath.IsAbs(p) && p != "" && d.Contested != nil && d.Contested() {
		return "", classifyContestedRelative(ContestedRelativePathError{Path: p})
	}
	if filepath.IsAbs(p) {
		return p, nil
	}
	var base string
	if d.WorkspaceFn != nil {
		base = d.WorkspaceFn(ctx)
	}
	if base == "" {
		return filepath.Clean(p), nil
	}
	return filepath.Join(base, p), nil
}

// writeDepsOrZero normalises a possibly-nil *WriteDeps to a usable value. The
// symbol edits take write deps as a pointer and can be constructed with none at
// all (unit tests, and any caller that wired none); a zero WriteDeps is exactly
// what "no deps" should mean — no sensitive-path resolver, no relay knob,
// history off — so callers get an ordinary value to call methods on rather than
// a nil check at every use.
func writeDepsOrZero(deps *WriteDeps) *WriteDeps {
	if deps == nil {
		return &WriteDeps{}
	}
	return deps
}

// recordWritten marks path as written by plumb this session in BOTH per-session
// trackers. It is the single "this session now knows path's current state" seam,
// called on every successful content write (edit_file, write_file, find_replace,
// rename/copy destination, transaction).
//
//   - WriteTracker: powers the dirty-guard (re-editing a file plumb wrote is not
//     blocked) and the read-time concurrent-edit warning.
//   - ReadTracker: a write is as authoritative as a read for the file's current
//     content, so recording the post-write mtime means (a) strict mode does not
//     demand a re-read after the session's own edit, and (b) the
//     changedSinceSessionRead staleness guard does not false-positive on the
//     session's own consecutive writes (read → edit → edit no longer warns).
//
// v is the version the caller WROTE — writeResult.written, the hash of its
// bytes and the mtime of the file it wrote them to — never a re-read of the
// path. The per-path lock excludes only plumb's own writers, so by the time this
// runs an outside process may have replaced the file, and re-reading it recorded
// that process's content as this session's version: the session's next write
// then passed both guards over a change it never saw (issue #528). A zero v
// (version unknown) records the write but leaves the read state alone. nil-safe
// on both trackers. Both trackers resolve per logical agent, so a
// write is recorded against the calling agent's own read/write state.
func (d WriteDeps) recordWritten(ctx context.Context, path string, v fileSnapshot) {
	if w := d.writes(ctx); w != nil {
		w.recordAt(path, v.mtime)
	}
	if r := d.reads(ctx); r != nil && !v.mtime.IsZero() {
		r.Record(path, v.mtime, v.sha)
	}
}
