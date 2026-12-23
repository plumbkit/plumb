package txlog

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"
)

func TestVerifiedReplayKeepsExternalChanges(t *testing.T) {
	root, journal := verifiedJournal(t)
	const before, after = "before", "after"
	publishJournalFixture(t, journal, filepath.Join(root, "owned"), before, after)
	peer := filepath.Join(root, "peer")
	publishJournalFixture(t, journal, peer, before, after)
	writeJournalFixture(t, peer, "editor save")

	// This file has a preimage but no published version from the journal.
	// A later independent write can carry exactly the expected after-image.
	unwritten := filepath.Join(root, "unwritten")
	if err := journal.RecordWrite(unwritten, []byte(before), 0o600); err != nil {
		t.Fatal(err)
	}
	writeJournalFixture(t, unwritten, after)
	Scan(root, time.Now().Add(time.Second), func(string) error { return nil })
	for name, want := range map[string]string{"owned": before, "peer": "editor save", "unwritten": after} {
		got, err := os.ReadFile(filepath.Join(root, name))
		if err != nil || string(got) != want {
			t.Errorf("%s after replay = %q, %v, want %q", name, got, err, want)
		}
	}
	if _, err := os.Stat(journal.dir); !os.IsNotExist(err) {
		t.Fatalf("completed journal still present: %v", err)
	}
}

func TestVerifiedReplayKeepsReplacementWithSameContentAndMtime(t *testing.T) {
	root, journal := verifiedJournal(t)
	path := filepath.Join(root, "file")
	const before, after = "before", "after"
	publishJournalFixture(t, journal, path, before, after)
	info, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	identity := fileIdentity(info)
	if identity == "" {
		t.Skip("this platform does not expose a persistent file identity")
	}
	if _, err := strconv.ParseUint(identity, 10, 64); err != nil {
		t.Fatalf("persist the inode without a mount-specific device number, got %q", identity)
	}
	replacement := filepath.Join(root, "later")
	writeJournalFixture(t, replacement, after)
	if err := os.Chtimes(replacement, info.ModTime(), info.ModTime()); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(replacement, path); err != nil {
		t.Fatal(err)
	}
	later, err := os.Lstat(path)
	if err != nil || !info.ModTime().Equal(later.ModTime()) || os.SameFile(info, later) {
		t.Fatalf("replacement fixture must have the old mtime and a different identity: %v", err)
	}
	Scan(root, time.Now().Add(time.Second), func(string) error { return nil })
	got, err := os.ReadFile(path)
	if err != nil || string(got) != after {
		t.Fatalf("replay reverted a same-content replacement: %q, %v", got, err)
	}
}

func TestVerifiedReplayRetainsFailedRestore(t *testing.T) {
	root, journal := verifiedJournal(t)
	path := filepath.Join(root, "file")
	const before, after = "before", "after"
	publishJournalFixture(t, journal, path, before, after)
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
	publishJournalFixture(t, journal, path, before, after)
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

func publishJournalFixture(t *testing.T, journal *Log, path, before, after string) {
	t.Helper()
	if err := journal.RecordWrite(path, []byte(before), 0o600); err != nil {
		t.Fatal(err)
	}
	publishStaged(t, journal, path, after)
}

// publishStaged journals the version about to be published for the last operation, then
// publishes it.
func publishStaged(t *testing.T, journal *Log, path, after string) {
	t.Helper()
	staged := path + ".staged"
	writeJournalFixture(t, staged, after)
	info, err := os.Lstat(staged)
	if err != nil {
		t.Fatal(err)
	}
	digest := fmt.Sprintf("%x", sha256.Sum256([]byte(after)))
	if err := journal.RecordPublication(len(journal.manifest.Ops)-1, VersionOf(info, digest)); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(staged, path); err != nil {
		t.Fatal(err)
	}
}

func writeJournalFixture(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}
