// Package txlog implements a durable write-ahead log for transaction_apply.
//
// When transaction_apply enters phase 2 (the actual writes), it calls Begin to
// create a per-transaction snapshot directory under <workspace>/.plumb/tx-log/.
// Before writing, transaction_apply records each preimage and the expected
// post-write digest. Commit retires the directory before cleaning it up.
//
// If the daemon crashes between writes, the snapshot directory is left behind.
// The next time the workspace attaches, Scan finds orphaned directories and
// rolls them back automatically.
//
// Concurrency: Log is not safe for concurrent use — transaction_apply holds
// per-path locks for the duration of phase 2, so no concurrent access occurs.
// Scan is safe to call concurrently from multiple goroutines because it
// operates on distinct txID sub-directories.
package txlog

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/plumbkit/plumb/internal/fsync"
	"github.com/plumbkit/plumb/internal/history"
)

const (
	txLogSubDir  = ".plumb/tx-log"
	closedSuffix = ".closed"
	// maxSnapSize bounds disk amplification. RecordWrite refuses a larger
	// preimage before the caller starts writing.
	maxSnapSize = 10 << 20 // 10 MiB
)

var txCounter atomic.Int64

// newID returns a unique transaction ID combining a nanosecond timestamp with
// a monotone counter. The timestamp component makes IDs from distinct daemon
// runs distinguishable; the counter guarantees uniqueness within a run.
func newID() string {
	n := txCounter.Add(1)
	return fmt.Sprintf("%d-%d", time.Now().UnixNano(), n)
}

// opMeta describes one operation recorded in the manifest.
type opMeta struct {
	N           int           `json:"n"`
	Path        string        `json:"path"`
	Perm        os.FileMode   `json:"perm"`
	Snapshotted bool          `json:"snapshotted"`
	Verified    bool          `json:"verified,omitempty"`
	BeforeSHA   string        `json:"before_sha,omitempty"`
	After       *WriteVersion `json:"after,omitempty"`
	// Created marks a file that did not exist before the transaction: undoing it means
	// removing it, on the same proof (After) that restoring a rewrite needs.
	Created bool `json:"created,omitempty"`
}

type txManifest struct {
	TxID      string    `json:"tx_id"`
	StartedAt time.Time `json:"started_at"`
	Workspace string    `json:"workspace"`
	CallID    string    `json:"call_id,omitempty"`
	Ops       []opMeta  `json:"ops"`
}

// Restored records the pre- and post-restoration content of one file rolled
// back by crash recovery, along with the call ID of the manifest that owned it.
// Before is the file as recovery found it: absent, carried, or — when it is
// too large to carry — hashed by streaming, never mistaken for an empty file.
// Removed means the rolled-back transaction had created the file, so After is nothing.
type Restored struct {
	Path    string
	Before  history.Side
	After   []byte
	Removed bool
	CallID  string
}

// RestoreSink receives crash recovery restores as they happen.
type RestoreSink func(Restored)

func (r RestoreSink) recordHistory(x Restored) {
	if r != nil {
		r(x)
	}
}

// Log represents one in-flight transaction's write-ahead log.
// A zero-value Log is a no-op (returned when the workspace has no .plumb/).
type Log struct {
	dir      string
	manifest txManifest
	n        int
}

// Begin creates the journal in the workspace's real .plumb directory.
// An unmarked workspace returns a no-op log. The caller decides whether an
// unjournalled transaction is permitted.
func Begin(workspace, callID string) (*Log, error) {
	if workspace == "" {
		return &Log{}, nil
	}
	plumbDir := filepath.Join(workspace, ".plumb")
	info, err := os.Lstat(plumbDir)
	if os.IsNotExist(err) {
		return &Log{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("txlog: checking workspace marker: %w", err)
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("txlog: %q is not a directory", plumbDir)
	}
	logDir := filepath.Join(workspace, txLogSubDir)
	if err := os.Mkdir(logDir, 0o700); err == nil {
		if err := fsync.SyncDir(plumbDir); err != nil {
			return nil, fmt.Errorf("txlog: syncing workspace marker: %w", err)
		}
	} else if !os.IsExist(err) {
		return nil, fmt.Errorf("txlog: creating log root: %w", err)
	}
	if !logDirIsTheRealTxLogDir(workspace, logDir) {
		return nil, fmt.Errorf("txlog: log root %q resolves outside the journal directory", logDir)
	}
	txID := newID()
	l := &Log{
		dir: filepath.Join(logDir, txID),
		manifest: txManifest{
			TxID:      txID,
			StartedAt: time.Now(),
			Workspace: workspace,
			CallID:    callID,
		},
	}
	if err := os.Mkdir(l.dir, 0o700); err != nil {
		return nil, fmt.Errorf("txlog: creating log dir: %w", err)
	}
	if err := l.start(logDir); err != nil {
		_ = os.RemoveAll(l.dir)
		return nil, err
	}
	return l, nil
}

func (l *Log) start(logDir string) error {
	if err := l.writeManifest(); err != nil {
		return err
	}
	if err := fsync.SyncDir(logDir); err != nil {
		return fmt.Errorf("txlog: syncing log root: %w", err)
	}
	return nil
}

// Durable reports whether the journal is active for crash recovery.
func (l *Log) Durable() bool { return l.dir != "" && !strings.HasSuffix(l.dir, closedSuffix) }

// Record writes a legacy snapshot without an after-image, for reading and
// exercising journals written before verified recovery.
func (l *Log) Record(path string, content []byte, perm os.FileMode) error {
	return l.record(opMeta{Path: path, Perm: perm}, content)
}

// RecordWrite durably snapshots the preimage without authorising a restore.
// The caller must record the staged version before publishing it.
func (l *Log) RecordWrite(path string, content []byte, perm os.FileMode) error {
	if !l.Durable() {
		return nil
	}
	if len(content) > maxSnapSize {
		return fmt.Errorf("txlog: snapshot for %q exceeds the %d-byte limit", path, maxSnapSize)
	}
	return l.record(opMeta{
		Path: path, Perm: perm, Verified: true,
		BeforeSHA: hex.EncodeToString(history.SideFromBytes(content).SHA()),
	}, content)
}

// RecordCreate records that path does not exist yet, so that undoing the transaction
// removes it. Like RecordWrite it authorises nothing until RecordPublication.
func (l *Log) RecordCreate(path string) error {
	if !l.Durable() {
		return nil
	}
	l.manifest.Ops = append(l.manifest.Ops, opMeta{N: l.n, Path: path, Verified: true, Created: true})
	l.n++
	return l.writeManifest()
}

// RecordPublication durably binds the recorded preimage to the staged file.
// Call it before rename so replay is safe even if a crash follows publication
// immediately. If the rename never lands, the path will have a different version.
func (l *Log) RecordPublication(index int, version WriteVersion) error {
	if !l.Durable() {
		return nil
	}
	l.manifest.Ops[index].After = &version
	return l.writeManifest()
}

func (l *Log) record(meta opMeta, content []byte) error {
	if !l.Durable() {
		return nil
	}
	n := l.n
	l.n++
	meta.N = n
	if len(content) <= maxSnapSize {
		if err := fsync.AtomicWrite(snapshotPath(l.dir, n), content, fsync.Options{Mode: 0o600, Label: "txlog-snapshot"}); err != nil {
			return fmt.Errorf("txlog: writing snapshot for %q: %w", meta.Path, err)
		}
		meta.Snapshotted = true
	}
	l.manifest.Ops = append(l.manifest.Ops, meta)
	return l.writeManifest()
}

// Commit first retires the journal from crash recovery. Removing it is
// housekeeping and can safely be retried if it fails.
func (l *Log) Commit() error { return l.commit(os.RemoveAll) }

func (l *Log) commit(remove func(string) error) error {
	if l.dir == "" {
		return nil
	}
	if !strings.HasSuffix(l.dir, closedSuffix) {
		closed := l.dir + closedSuffix
		if err := os.Rename(l.dir, closed); err != nil {
			return fmt.Errorf("txlog: retiring journal: %w", err)
		}
		l.dir = closed
	}
	if err := fsync.SyncDir(filepath.Dir(l.dir)); err != nil {
		// Keep the journal recoverable if the caller cannot roll back.
		active := strings.TrimSuffix(l.dir, closedSuffix)
		syncErr := fmt.Errorf("txlog: syncing retired journal: %w", err)
		if renameErr := os.Rename(l.dir, active); renameErr != nil {
			return errors.Join(syncErr, fmt.Errorf("txlog: restoring active name: %w", renameErr))
		}
		l.dir = active
		return syncErr
	}
	if err := remove(l.dir); err != nil {
		slog.Warn("txlog: retired journal cleanup failed", "dir", l.dir, "err", err)
	}
	return nil
}

// Rollback restores each snapshotted file to its pre-transaction content and
// removes the tx-log directory. Best-effort: failures are logged and rollback
// continues with remaining files.
//
// This replays the IN-MEMORY manifest, never the copy on disk, and that is the
// whole reason Scan is a separate function rather than a second caller of one
// shared replay. The ops here were recorded by this process during this
// transaction, and every path in them passed the write tools' boundary guard
// before the write it is undoing, so they need no re-check. Reading the file
// back would make this function's safety depend on the file's provenance — and
// it is exactly that conflation which let a cloned repository's manifest be
// replayed with no boundary check at all.
func (l *Log) Rollback() {
	if l.dir == "" {
		return
	}
	for _, op := range l.manifest.Ops {
		// Resolve here too. The forward write went through safeWrite, which follows
		// a symlink to its target, so the file this transaction actually changed is
		// the resolved one; restoring the link's own name would replace the link
		// with a regular file instead of undoing the write. Resolution failure
		// falls back to the recorded path rather than abandoning the rollback.
		target := op.Path
		if resolved, err := replayTarget(op.Path); err == nil {
			target = resolved
		}
		// nil sink: transaction_apply's rollback already recorded this restoration
		// (tx_rollback); recording the txlog replay of the same bytes would duplicate it.
		restoreOp(l.dir, op, op.Perm, target, nil, "")
	}
	if err := os.RemoveAll(l.dir); err != nil {
		slog.Error("txlog: failed to remove log dir after rollback", "dir", l.dir, "err", err)
	}
}

// snapshotPath is where Record stored the pre-write content of op n. op.N is an
// int, so strconv.Itoa can only produce digits and a leading minus — never a
// separator — and the join therefore cannot leave dir.
func snapshotPath(dir string, n int) string {
	return filepath.Join(dir, strconv.Itoa(n)+"-before")
}

// restoreOp returns false if a verified journal should be retained for retry.
func restoreOp(dir string, op opMeta, perm os.FileMode, target string, sink RestoreSink, callID string) bool {
	before, matches, err := recoverySide(op, target, sink != nil)
	if err != nil {
		slog.Warn("txlog: cannot read current version before rollback", "path", target, "err", err)
		if op.Verified {
			return false
		}
	}
	if !matches {
		return true
	}
	if op.Created {
		return removeCreated(target, before, sink, callID)
	}
	if !op.Snapshotted {
		slog.Warn("txlog: rollback skipped a file without a snapshot", "path", op.Path)
		return !op.Verified
	}
	snapPath := snapshotPath(dir, op.N)
	content, err := os.ReadFile(snapPath)
	if err != nil {
		slog.Error("txlog: rollback: cannot read snapshot", "snap", snapPath, "err", err)
		return !op.Verified
	}
	if err := fsync.AtomicWrite(target, content, fsync.Options{Mode: perm, Label: "txlog"}); err != nil {
		slog.Error("txlog: rollback: cannot restore file", "path", target, "err", err)
		return !op.Verified
	}
	sink.recordHistory(Restored{Path: target, Before: before, After: content, CallID: callID})
	slog.Info("txlog: rollback: restored", "path", target)
	return true
}

// removeCreated undoes a creation. The caller has matched target against the version the
// transaction published, so a file somebody else has written there since is not touched.
func removeCreated(target string, before history.Side, sink RestoreSink, callID string) bool {
	if err := os.Remove(target); err != nil && !os.IsNotExist(err) {
		slog.Error("txlog: rollback: cannot remove created file", "path", target, "err", err)
		return false
	}
	sink.recordHistory(Restored{Path: target, Before: before, Removed: true, CallID: callID})
	slog.Info("txlog: rollback: removed", "path", target)
	return true
}

func recoverySide(op opMeta, target string, recordsHistory bool) (history.Side, bool, error) {
	if !op.Verified {
		if !recordsHistory {
			return history.Side{}, true, nil
		}
		side, err := history.SideFromFile(target)
		return side, true, err
	}
	if op.After == nil {
		return history.Side{}, false, nil // nothing was published for this operation
	}
	side, matches, err := op.After.Match(target)
	if err == nil && !matches && hex.EncodeToString(side.SHA()) != op.BeforeSHA {
		slog.Warn("txlog: rollback preserved a different file version", "path", target)
	}
	return side, matches, err
}

func (l *Log) writeManifest() error {
	data, err := json.MarshalIndent(l.manifest, "", "  ")
	if err != nil {
		return fmt.Errorf("txlog: marshalling manifest: %w", err)
	}
	if err := atomicWriteManifest(filepath.Join(l.dir, "manifest.json"), data); err != nil {
		return err
	}
	if err := fsync.SyncDir(l.dir); err != nil {
		return fmt.Errorf("txlog: syncing journal: %w", err)
	}
	return nil
}

// atomicWriteManifest writes the manifest via a uniquely-named temp file in the
// same directory, fsync'd then renamed into place. The manifest is rewritten on
// every Record of a live multi-file transaction, and a cross-connection Scan can
// os.ReadFile it concurrently for orphan recovery: a non-atomic truncate-in-place
// write would let Scan observe a half-written manifest, fail to unmarshal it, miss
// the StartedAt-cutoff guard, and roll back the *live* transaction's already-
// written files (silent corruption). The POSIX-atomic rename guarantees a reader
// always sees a complete manifest — the old one or the new one, never a torn one.
func atomicWriteManifest(path string, data []byte) error {
	if err := fsync.AtomicWrite(path, data, fsync.Options{
		TempPattern: ".manifest-*.tmp",
		Label:       "txlog",
	}); err != nil {
		return fmt.Errorf("txlog: writing manifest: %w", err)
	}
	return nil
}
