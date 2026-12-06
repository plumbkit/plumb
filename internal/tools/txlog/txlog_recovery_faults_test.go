package txlog

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// TestVerifiedReplayRetainsJournalWhenCurrentVersionUnreadable pins the retry
// contract: if replay cannot read the file to compare it with the published
// version, it cannot know whether restoring is safe, so the journal must survive
// for a later attempt instead of being discarded as handled.
func TestVerifiedReplayRetainsJournalWhenCurrentVersionUnreadable(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("running as root: a 0o000 file is still readable, so the version check would not fail")
	}
	root, journal := verifiedJournal(t)
	path := filepath.Join(root, "file")
	const before, after = "before", "after"
	publishJournalFixture(t, journal, path, before, after)
	if err := os.Chmod(path, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(path, 0o600) })

	cutoff := time.Now().Add(time.Second)
	guard := func(string) error { return nil }
	Scan(root, cutoff, guard)
	if _, err := os.Stat(journal.dir); err != nil {
		t.Fatalf("journal discarded although the current version could not be checked: %v", err)
	}

	// Chmod leaves the mtime alone, so the file is still the published version.
	if err := os.Chmod(path, 0o600); err != nil {
		t.Fatal(err)
	}
	Scan(root, cutoff, guard)
	got, err := os.ReadFile(path)
	if err != nil || string(got) != before {
		t.Fatalf("retried replay = %q, %v, want %q", got, err, before)
	}
	if _, err := os.Stat(journal.dir); !os.IsNotExist(err) {
		t.Fatalf("journal kept after a successful retry: %v", err)
	}
}

// TestVerifiedReplayPreservesTargetMovedToAnotherPath covers a journalled path
// that now resolves somewhere else. The published file itself (same inode,
// mtime and bytes) lives under a new name and the old name is a symlink to it,
// so the version check alone would accept it. Replay must leave the new
// location alone: restoring there would write into a file this transaction never
// named.
func TestVerifiedReplayPreservesTargetMovedToAnotherPath(t *testing.T) {
	root, journal := verifiedJournal(t)
	path := filepath.Join(root, "file")
	const before, after = "before", "after"
	publishJournalFixture(t, journal, path, before, after)

	moved := filepath.Join(root, "moved")
	if err := os.Link(path, moved); err != nil {
		t.Skipf("hard links unavailable: %v", err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(moved, path); err != nil {
		t.Fatal(err)
	}
	// Positive control: the moved file still matches the published version, so
	// only the target check stands between replay and a write to it.
	var published WriteVersion
	if v := journal.manifest.Ops[0].After; v != nil {
		published = *v
	}
	if _, matches, err := published.Match(moved); err != nil || !matches {
		t.Fatalf("fixture must keep the published version under the new name: matches=%v err=%v", matches, err)
	}

	Scan(root, time.Now().Add(time.Second), func(string) error { return nil })
	got, err := os.ReadFile(moved)
	if err != nil || string(got) != after {
		t.Fatalf("replay wrote through a changed target: %q, %v, want %q", got, err, after)
	}
	info, err := os.Lstat(path)
	if err != nil || info.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("replay replaced the symlink at the journalled path: %v, %v", info, err)
	}
}
