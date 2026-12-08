package stats

import (
	"sync"
	"testing"
)

// A call's phase timings round-trip through the row, and a call with none
// stores ” rather than "null" or "{}".
func TestRecord_StoresPhasesAsJSON(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	db, err := Open()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	c := sampleCall("timed", "edit_file")
	c.Phases = map[string]int64{"lock_wait": 3, "diag_wait": 290}
	if err := db.Record(c); err != nil {
		t.Fatal(err)
	}
	if err := db.Record(sampleCall("untimed", "read_file")); err != nil {
		t.Fatal(err)
	}
	for session, want := range map[string]string{
		"timed":   `{"diag_wait":290,"lock_wait":3}`,
		"untimed": ``,
	} {
		var got string
		if err := db.db.QueryRow(`SELECT phases_json FROM tool_calls WHERE session_id = ?`, session).Scan(&got); err != nil {
			t.Fatal(err)
		}
		if got != want {
			t.Errorf("%s: phases_json = %q, want %q", session, got, want)
		}
	}
}

// A database a v24 daemon wrote has no phases_json column; opening it
// read-write adds it, keeps every row, and the old rows read back as ”.
func TestMigrateFrom24AddsPhasesColumn(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	db, err := Open()
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Record(sampleCall("kept", "read_file")); err != nil {
		t.Fatal(err)
	}
	if _, err := db.db.Exec(`ALTER TABLE tool_calls DROP COLUMN phases_json; PRAGMA user_version = 24`); err != nil {
		t.Fatalf("rolling back to v24: %v", err)
	}
	db.Close()

	db, err = Open()
	if err != nil {
		t.Fatalf("Open (upgrade): %v", err)
	}
	defer db.Close()
	var phases string
	if err := db.db.QueryRow(`SELECT phases_json FROM tool_calls WHERE session_id = 'kept'`).Scan(&phases); err != nil {
		t.Fatalf("phases_json missing after the upgrade: %v", err)
	}
	if phases != "" {
		t.Errorf("an old row's phases_json = %q, want ''", phases)
	}
	c := sampleCall("new", "edit_file")
	c.Phases = map[string]int64{"git": 12}
	if err := db.Record(c); err != nil {
		t.Errorf("recording into the upgraded table: %v", err)
	}
}

// The daemon and `plumb stats health` can open a v24 database at the same
// moment. Both see phases_json missing and both ALTER; the loser's "duplicate
// column name" is work already done, never a failed Open.
func TestMigrateFrom24_ConcurrentOpensAllSucceed(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	for round := range 5 {
		db, err := Open()
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.db.Exec(`ALTER TABLE tool_calls DROP COLUMN phases_json; PRAGMA user_version = 24`); err != nil {
			t.Fatalf("rolling back to v24: %v", err)
		}
		db.Close()

		errs := make(chan error, 6)
		var wg sync.WaitGroup
		for range 6 {
			wg.Go(func() {
				d, err := Open()
				if err == nil {
					d.Close()
				}
				errs <- err
			})
		}
		wg.Wait()
		close(errs)
		for err := range errs {
			if err != nil {
				t.Fatalf("round %d: a concurrent Open of a v24 database failed: %v", round, err)
			}
		}
	}
}
