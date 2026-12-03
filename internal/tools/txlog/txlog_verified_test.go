package txlog

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestVerifiedReplayKeepsExternalChanges(t *testing.T) {
	root, journal := verifiedJournal(t)
	const before, after = "before", "after"
	digest := fmt.Sprintf("%x", sha256.Sum256([]byte(after)))
	for name, current := range map[string]string{"owned": after, "peer": "editor save", "unwritten": before} {
		path := filepath.Join(root, name)
		if err := journal.RecordWrite(path, []byte(before), 0o600, digest); err != nil {
			t.Fatal(err)
		}
		writeJournalFixture(t, path, current)
	}
	Scan(root, time.Now().Add(time.Second), func(string) error { return nil })
	for name, want := range map[string]string{"owned": before, "peer": "editor save", "unwritten": before} {
		got, err := os.ReadFile(filepath.Join(root, name))
		if err != nil || string(got) != want {
			t.Errorf("%s after replay = %q, %v, want %q", name, got, err, want)
		}
	}
	if _, err := os.Stat(journal.dir); !os.IsNotExist(err) {
		t.Fatalf("completed journal still present: %v", err)
	}
}

func TestVerifiedReplayRetainsFailedRestore(t *testing.T) {
	root, journal := verifiedJournal(t)
	path := filepath.Join(root, "file")
	const before, after = "before", "after"
	digest := fmt.Sprintf("%x", sha256.Sum256([]byte(after)))
	if err := journal.RecordWrite(path, []byte(before), 0o600, digest); err != nil {
		t.Fatal(err)
	}
	writeJournalFixture(t, path, after)
	snapshot := snapshotPath(journal.dir, 0)
	if err := os.Remove(snapshot); err != nil {
		t.Fatal(err)
	}
	cutoff := time.Now().Add(time.Second)
	guard := func(string) error { return nil }
	Scan(root, cutoff, guard)
	if _, err := os.Stat(journal.dir); err != nil {
		t.Fatalf("journal lost after I/O failure: %v", err)
	}
	writeJournalFixture(t, snapshot, before)
	Scan(root, cutoff, guard)
	got, err := os.ReadFile(path)
	if err != nil || string(got) != before {
		t.Fatalf("retried restore = %q, %v, want %q", got, err, before)
	}
}

func TestRetiredJournalCleanupFailureCannotReplay(t *testing.T) {
	root, journal := verifiedJournal(t)
	path := filepath.Join(root, "file")
	const before, after = "before", "after"
	digest := fmt.Sprintf("%x", sha256.Sum256([]byte(after)))
	if err := journal.RecordWrite(path, []byte(before), 0o600, digest); err != nil {
		t.Fatal(err)
	}
	writeJournalFixture(t, path, after)
	var cleanupAttempted bool
	if err := journal.commit(func(string) error {
		cleanupAttempted = true
		return errors.New("injected cleanup failure")
	}); err != nil || !cleanupAttempted {
		t.Fatalf("commit did not retire before cleanup: %v", err)
	}
	if _, err := os.Stat(journal.dir); err != nil {
		t.Fatalf("positive control: cleanup failure did not retain retired journal: %v", err)
	}
	Scan(root, time.Now().Add(time.Second), func(string) error { return nil })
	got, err := os.ReadFile(path)
	if err != nil || string(got) != after {
		t.Fatalf("retired journal replayed: %q, %v, want %q", got, err, after)
	}
	if _, err := os.Stat(journal.dir); !os.IsNotExist(err) {
		t.Fatalf("retired journal wasn't cleaned up: %v", err)
	}
}

func verifiedJournal(t *testing.T) (string, *Log) {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(root, ".plumb"), 0o700); err != nil {
		t.Fatal(err)
	}
	journal, err := Begin(root, "call")
	if err != nil || !journal.Durable() {
		t.Fatalf("Begin: %v", err)
	}
	return root, journal
}

func writeJournalFixture(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}
