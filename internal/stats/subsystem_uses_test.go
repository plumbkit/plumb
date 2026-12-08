package stats

import (
	"testing"
	"time"
)

// One RecordSubsystemUse is one row: the count a reader sees is the number of
// launches, not of anything else (PLAN-580).
func TestSubsystemUses_OneRowPerUse(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	w, err := NewWriter()
	if err != nil {
		t.Fatalf("NewWriter: %v", err)
	}
	w.RecordSubsystemUse(SubsystemTUI, "test")
	w.RecordSubsystemUse(SubsystemWeb, "test")
	w.RecordSubsystemUse(SubsystemWeb, "test")
	w.RecordSubsystemUse(Subsystem("made_up"), "test")
	w.Close()

	db, err := OpenReadOnly()
	if err != nil || db == nil {
		t.Fatalf("OpenReadOnly: %v", err)
	}
	defer db.Close()
	got, err := db.SubsystemUseCounts(time.Time{})
	if err != nil {
		t.Fatalf("SubsystemUseCounts: %v", err)
	}
	want := map[Subsystem]int{SubsystemTUI: 1, SubsystemWeb: 2, SubsystemQuality: 0}
	for s, n := range want {
		if got[s] != n {
			t.Errorf("%s = %d, want %d", s, got[s], n)
		}
	}
	if _, ok := got["made_up"]; ok || len(got) != len(want) {
		t.Errorf("counts carry a name outside the closed set: %v", got)
	}
}

func TestSubsystemUseCounts_RespectsSince(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	db, err := Open()
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer db.Close()
	now := time.Now()
	if err := db.recordSubsystemUse(SubsystemQuality, now.Add(-48*time.Hour), "old"); err != nil {
		t.Fatal(err)
	}
	if err := db.recordSubsystemUse(SubsystemQuality, now, "new"); err != nil {
		t.Fatal(err)
	}
	recent, err := db.SubsystemUseCounts(now.Add(-24 * time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	all, err := db.SubsystemUseCounts(time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	if recent[SubsystemQuality] != 1 || all[SubsystemQuality] != 2 {
		t.Errorf("since filter: recent=%d all=%d, want 1 and 2", recent[SubsystemQuality], all[SubsystemQuality])
	}
}

// A database a v23 daemon wrote has no subsystem_uses table; opening it
// read-write must add the table and stamp v24, keeping every other row.
func TestMigrateFrom23AddsSubsystemUses(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	db, err := Open()
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if err := db.Record(sampleCall("kept", "read_file")); err != nil {
		t.Fatal(err)
	}
	if _, err := db.db.Exec(`DROP TABLE subsystem_uses; PRAGMA user_version = 23`); err != nil {
		t.Fatalf("rolling back to v23: %v", err)
	}
	db.Close()

	db, err = Open()
	if err != nil {
		t.Fatalf("Open (upgrade): %v", err)
	}
	defer db.Close()
	var v int
	if err := db.db.QueryRow("PRAGMA user_version").Scan(&v); err != nil {
		t.Fatal(err)
	}
	if v != SchemaVersion || SchemaVersion != 24 {
		t.Fatalf("user_version = %d (SchemaVersion %d), want 24", v, SchemaVersion)
	}
	if err := db.recordSubsystemUse(SubsystemTUI, time.Now(), "t"); err != nil {
		t.Fatalf("subsystem_uses missing after the upgrade: %v", err)
	}
	if got := countRows(t, "kept"); got != 1 {
		t.Errorf("upgrade lost tool_calls rows: %d, want 1", got)
	}
}
