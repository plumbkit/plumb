package tools

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/plumbkit/plumb/internal/paths"
	"github.com/plumbkit/plumb/internal/tools/txlog"
)

func TestTransactionWriteFailureChecksInterveningSave(t *testing.T) {
	const peer = "package p // external save\n"
	for _, external := range []bool{false, true} {
		name := "restore owned write"
		if external {
			name = "preserve external save"
		}
		t.Run(name, func(t *testing.T) {
			e := newTxEnv(t)
			tool := NewTransactionApply(e.deps)
			cause := errors.New("injected second-file write failure")
			tool.write = func(path string, content []byte, perm os.FileMode, publish beforeFilePublish) (writeResult, error) {
				if filepath.Base(path) != "b.go" {
					return safeWriteStaged(path, content, perm, publish)
				}
				if got := readFileString(t, e.files[0]); got != txAfter {
					t.Fatalf("first write should have run before the injected failure: %q", got)
				}
				if external {
					if err := os.WriteFile(e.files[0], []byte(peer), 0o644); err != nil {
						t.Fatal(err)
					}
				}
				return writeResult{}, cause
			}
			_, err := tool.Execute(t.Context(), transactionTestArgs(e, false))
			if !errors.Is(err, cause) {
				t.Fatalf("expected second-file write failure, got %v", err)
			}
			want := txBefore
			if external {
				want = peer
				if !strings.Contains(err.Error(), "partially rolled back") ||
					!strings.Contains(err.Error(), "NOT restored (changed or removed outside plumb)") ||
					!strings.Contains(err.Error(), e.files[0]) {
					t.Fatalf("external save was not reported: %v", err)
				}
			}
			if got := readFileString(t, e.files[0]); got != want {
				t.Errorf("first file = %q, want %q", got, want)
			}
			if got := readFileString(t, e.files[1]); got != txBefore {
				t.Errorf("failed file = %q, want original", got)
			}
			if txLogOpen(e.dir) {
				t.Error("journal remains active after a completed rollback")
			}
		})
	}
}

func TestTransactionReplayDistinguishesOwnedWriteFromIdenticalCommittedRetry(t *testing.T) {
	for _, tc := range []struct {
		name  string
		retry bool
		want  string
	}{
		{"recover original write", false, txBefore},
		{"preserve identical committed retry", true, txAfter},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newTxEnv(t)
			first := NewTransactionApply(e.deps)
			first.write = func(path string, content []byte, perm os.FileMode, publish beforeFilePublish) (writeResult, error) {
				if filepath.Base(path) == "b.go" || string(content) == txBefore {
					return writeResult{}, os.ErrPermission
				}
				return safeWriteStaged(path, content, perm, publish)
			}
			_, err := first.Execute(t.Context(), transactionTestArgs(e, false))
			if !errors.Is(err, os.ErrPermission) || !txLogOpen(e.dir) {
				t.Fatalf("first attempt must leave a recovery journal after rollback I/O fails: %v", err)
			}
			// The receipt must say WHICH file is still in its written state, or the
			// agent cannot inspect it before retrying.
			if !strings.Contains(err.Error(), "NOT restored (rollback I/O failed):\n  "+e.files[0]+": ") ||
				!strings.Contains(err.Error(), "Recovery journal retained") {
				t.Fatalf("rollback receipt does not name the unrestored file and the retained journal: %v", err)
			}
			if got := readFileString(t, e.files[0]); got != txAfter {
				t.Fatalf("partial write should still be there: %q", got)
			}
			if tc.retry {
				if err := os.WriteFile(e.files[0], []byte(txBefore), 0o644); err != nil {
					t.Fatal(err)
				}
				if _, err := NewTransactionApply(e.deps).Execute(t.Context(), transactionTestArgs(e, false)); err != nil {
					t.Fatalf("the byte-identical retry must commit: %v", err)
				}
			}
			txlog.Scan(e.dir, time.Now().Add(time.Second), func(path string) error {
				if path == paths.Canonical(e.files[0]) || path == paths.Canonical(e.files[1]) {
					return nil
				}
				return os.ErrPermission
			})
			for _, path := range e.files {
				if got := readFileString(t, path); got != tc.want {
					t.Errorf("replay left %s as %q, want %q", path, got, tc.want)
				}
			}
			if txLogOpen(e.dir) {
				t.Error("the replayed journal should be resolved")
			}
		})
	}
}

func TestTransactionRechecksTargetBeforePublication(t *testing.T) {
	for _, change := range []string{"contents", "mtime"} {
		t.Run(change, func(t *testing.T) {
			e := newTxEnv(t)
			const outside = "package p\n\nfunc a() int { return 3 }\n"
			tool := NewTransactionApply(e.deps)
			tool.write = func(path string, content []byte, perm os.FileMode, publish beforeFilePublish) (writeResult, error) {
				return safeWriteStaged(path, content, perm, func(info os.FileInfo, staged fileSnapshot) error {
					original, err := os.Stat(path)
					if err != nil {
						return err
					}
					when := original.ModTime()
					if change == "contents" {
						if err := os.WriteFile(path, []byte(outside), perm); err != nil {
							return err
						}
					} else {
						when = when.Add(-time.Hour)
					}
					if err := os.Chtimes(path, when, when); err != nil {
						return err
					}
					return publish(info, staged)
				})
			}

			_, err := tool.Execute(t.Context(), transactionTestArgs(e, false))
			if err == nil || !strings.Contains(err.Error(), change+" moved") || txLogOpen(e.dir) {
				t.Fatalf("publication should refuse the change and resolve its journal: %v", err)
			}
			want := txBefore
			if change == "contents" {
				want = outside
			}
			if got := readFileString(t, e.files[0]); got != want {
				t.Errorf("external file state changed: %q", got)
			}
			if got := readFileString(t, e.files[1]); got != txBefore {
				t.Errorf("second file changed after refusal: %q", got)
			}
		})
	}
}

func TestTransactionRefusesIncompleteJournal(t *testing.T) {
	for _, tc := range []struct {
		name    string
		prepare func(*testing.T, *txEnv)
		want    string
	}{
		{"begin", func(t *testing.T, e *txEnv) {
			t.Helper()
			if err := os.WriteFile(filepath.Join(e.dir, ".plumb", "tx-log"), nil, 0o600); err != nil {
				t.Fatal(err)
			}
		}, "cannot start recovery journal"},
		{"record", func(t *testing.T, e *txEnv) {
			t.Helper()
			large := txBefore + strings.Repeat(" ", 10<<20)
			if err := os.WriteFile(e.files[1], []byte(large), 0o644); err != nil {
				t.Fatal(err)
			}
		}, "cannot record recovery snapshot"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newTxEnv(t)
			tc.prepare(t, e)
			tool := NewTransactionApply(e.deps)
			tool.write = func(string, []byte, os.FileMode, beforeFilePublish) (writeResult, error) {
				t.Fatal("write ran before the journal was ready")
				return writeResult{}, nil
			}
			_, err := tool.Execute(t.Context(), transactionTestArgs(e, false))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Execute returned %v, want %q", err, tc.want)
			}
			if got := readFileString(t, e.files[0]); got != txBefore {
				t.Errorf("first file changed before the journal was ready: %q", got)
			}
			// A refused journal must be retired, not left active: an active one holds
			// the first file's snapshot and a later crash scan would treat it as an
			// orphan to replay.
			if txLogOpen(e.dir) {
				t.Error("the refused transaction left its journal behind")
			}
		})
	}
}

// TestTransactionCommitFailureRestoresOwnWrites covers a journal that cannot be
// retired after every write landed. The transaction is not accepted, so its own
// writes must be undone and the failure reported, rather than returning success
// with a live journal that a restart would replay over newer work.
func TestTransactionCommitFailureRestoresOwnWrites(t *testing.T) {
	e := newTxEnv(t)
	tool := NewTransactionApply(e.deps)
	tool.write = func(path string, content []byte, perm os.FileMode, publish beforeFilePublish) (writeResult, error) {
		res, err := safeWriteStaged(path, content, perm, publish)
		if err == nil && filepath.Base(path) == "b.go" {
			blockJournalRetirement(t, e.dir)
		}
		return res, err
	}
	_, err := tool.Execute(t.Context(), transactionTestArgs(e, false))
	if err == nil || !strings.Contains(err.Error(), "retiring journal") ||
		!strings.Contains(err.Error(), "the whole transaction was ROLLED BACK") {
		t.Fatalf("commit failure must abort and roll back, got %v", err)
	}
	for _, path := range e.files {
		if got := readFileString(t, path); got != txBefore {
			t.Errorf("%s = %q after a failed commit, want the original", filepath.Base(path), got)
		}
	}
}

// blockJournalRetirement makes Commit's rename of the active journal fail by
// occupying its retired name with a non-empty directory. Unlike a permission
// change, this also fails when the tests run as root.
func blockJournalRetirement(t *testing.T, workspace string) {
	t.Helper()
	root := filepath.Join(workspace, ".plumb", "tx-log")
	entries, err := os.ReadDir(root)
	if err != nil {
		t.Fatal(err)
	}
	var active []string
	for _, entry := range entries {
		if entry.IsDir() && !strings.HasSuffix(entry.Name(), ".closed") {
			active = append(active, entry.Name())
		}
	}
	if len(active) != 1 {
		t.Fatalf("want exactly one active journal, got %q among %d entries", active, len(entries))
	}
	if err := os.MkdirAll(filepath.Join(root, active[0]+".closed", "occupied"), 0o700); err != nil {
		t.Fatal(err)
	}
}

func TestTransactionUnmarkedWorkspaceRequiresOptOut(t *testing.T) {
	e := newTxEnv(t)
	if _, err := NewTransactionApply(WriteDeps{}).Execute(t.Context(), transactionTestArgs(e, false)); err == nil ||
		!strings.Contains(err.Error(), "allow_nondurable") {
		t.Fatalf("missing workspace was not refused with a remedy: %v", err)
	}
	if err := os.Remove(filepath.Join(e.dir, ".plumb")); err != nil {
		t.Fatal(err)
	}
	tool := NewTransactionApply(e.deps)
	if _, err := tool.Execute(t.Context(), transactionTestArgs(e, false)); err == nil ||
		!strings.Contains(err.Error(), "allow_nondurable") {
		t.Fatalf("missing journal was not refused with a remedy: %v", err)
	}
	out, err := tool.Execute(t.Context(), transactionTestArgs(e, true))
	if err != nil || !strings.Contains(out, "Crash recovery was disabled") {
		t.Fatalf("explicit opt-out returned %q, %v", out, err)
	}
	if got := readFileString(t, e.files[0]); got != txAfter {
		t.Errorf("explicit opt-out did not write the file: %q", got)
	}
}

func transactionTestArgs(e *txEnv, allowNondurable bool) []byte {
	ops := make([]map[string]any, 0, len(e.files))
	for _, path := range e.files {
		ops = append(ops, map[string]any{
			"file_path": path,
			"edits":     []map[string]string{{"old_string": "return 1", "new_string": "return 2"}},
		})
	}
	return jsonArgs(map[string]any{"operations": ops, "allow_nondurable": allowNondurable})
}
