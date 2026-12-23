package txlog

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// publishCreation journals a new file and puts it in place, as a commit does.
func publishCreation(t *testing.T, journal *Log, path, content string) {
	t.Helper()
	if err := journal.RecordCreate(path); err != nil {
		t.Fatal(err)
	}
	publishStaged(t, journal, path, content)
}

// A commit cut short by a crash must not leave the files it created, unless somebody else
// has written one since.
func TestReplayRemovesWhatTheTransactionCreated(t *testing.T) {
	root, journal := verifiedJournal(t)
	created, peer, edited, never := filepath.Join(root, "created"), filepath.Join(root, "peer"), filepath.Join(root, "edited"), filepath.Join(root, "never")
	publishCreation(t, journal, created, "new")
	publishCreation(t, journal, peer, "new")
	publishJournalFixture(t, journal, edited, "before", "after")
	if err := journal.RecordCreate(never); err != nil { // the crash came before this one was written
		t.Fatal(err)
	}
	writeJournalFixture(t, peer, "somebody else's")
	writeJournalFixture(t, never, "somebody else's")

	var removed []string
	ScanRecording(root, time.Now().Add(time.Second), func(string) error { return nil }, func(r Restored) {
		if r.Removed {
			removed = append(removed, r.Path)
		}
	})
	if _, err := os.Stat(created); !os.IsNotExist(err) {
		t.Errorf("the created file survived the replay: %v", err)
	}
	for path, want := range map[string]string{peer: "somebody else's", never: "somebody else's", edited: "before"} {
		if got, err := os.ReadFile(path); err != nil || string(got) != want {
			t.Errorf("%s = %q, %v, want %q", filepath.Base(path), got, err, want)
		}
	}
	if len(removed) != 1 || removed[0] != created {
		t.Errorf("removals reported to history: %q", removed)
	}
}

// Control: a retired journal removes nothing.
func TestCommittedCreationStays(t *testing.T) {
	root, journal := verifiedJournal(t)
	path := filepath.Join(root, "created")
	publishCreation(t, journal, path, "new")
	if err := journal.Commit(); err != nil {
		t.Fatal(err)
	}
	Scan(root, time.Now().Add(time.Second), func(string) error { return nil })
	if got, err := os.ReadFile(path); err != nil || string(got) != "new" {
		t.Errorf("a committed file was removed: %q, %v", got, err)
	}
}
