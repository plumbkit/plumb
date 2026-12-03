package tools

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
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
			tool.write = func(path string, content []byte, perm os.FileMode) (writeResult, error) {
				if filepath.Base(path) != "b.go" {
					return safeWrite(path, content, perm)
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
			tool.write = func(string, []byte, os.FileMode) (writeResult, error) {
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
		})
	}
}

func TestTransactionUnmarkedWorkspaceRequiresOptOut(t *testing.T) {
	e := newTxEnv(t)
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
