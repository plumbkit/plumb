package sessionstate

import (
	"database/sql"
	"path/filepath"
	"testing"
)

// openV12 builds a database in the v12 shape, holding a connection pin, by
// creating a current one and taking v13's column back off it, so the upgrade runs
// against a real file at the previous version.
func openV12(t *testing.T, path string) {
	t.Helper()
	s, err := openAt(path)
	if err != nil {
		t.Fatalf("openAt: %v", err)
	}
	if err := s.UpsertPin("legacy", "/tmp/legacy-root", "go", PinSourceSessionStart); err != nil {
		t.Fatalf("seed pin: %v", err)
	}
	s.Close()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer db.Close()
	if _, err := db.Exec(`ALTER TABLE pinned_workspace DROP COLUMN chosen_by; PRAGMA user_version = 12;`); err != nil {
		t.Fatalf("downgrade to v12: %v", err)
	}
}

func TestMigration_V12ToV13AddsPinChooser(t *testing.T) {
	path := filepath.Join(t.TempDir(), "session_state.db")
	openV12(t, path)

	s, err := openAt(path)
	if err != nil {
		t.Fatalf("openAt on a v12 database: %v", err)
	}
	defer s.Close()
	if !pinColumns(t, s)["chosen_by"] {
		t.Fatal("migration did not add pinned_workspace.chosen_by")
	}
	if got := userVersion(t, s); got != SchemaVersion {
		t.Fatalf("user_version = %d, want %d", got, SchemaVersion)
	}
	// The pin written before the column existed survives, chosen by nobody.
	ws, _, src, ok, err := s.LoadPin("legacy")
	if err != nil || !ok || ws != "/tmp/legacy-root" || src != PinSourceSessionStart {
		t.Fatalf("legacy pin = %q %q ok=%v err=%v", ws, src, ok, err)
	}
	if got, err := s.LoadPinChooser("legacy", "/tmp/legacy-root"); err != nil || got != "" {
		t.Fatalf("a pre-v13 pin reads as chosen by %q (err %v), want nobody", got, err)
	}
	// The column works on the upgraded file.
	if err := s.SetPinChooser("legacy", "/tmp/legacy-root", "conv-a"); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.LoadPinChooser("legacy", "/tmp/legacy-root"); got != "conv-a" {
		t.Fatalf("chooser after upgrade = %q, want conv-a", got)
	}
}

func TestPinChooserBelongsToOnePin(t *testing.T) {
	s, err := openAt(filepath.Join(t.TempDir(), "session_state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.UpsertPin("p", "/a", "", PinSourceSessionStart); err != nil {
		t.Fatal(err)
	}
	if err := s.SetPinChooser("p", "/a", "conv-a"); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.LoadPinChooser("p", "/a"); got != "conv-a" {
		t.Fatalf("chooser = %q, want conv-a", got)
	}
	// Re-persisting the same root keeps who chose it.
	if err := s.UpsertPin("p", "/a", "go", PinSourceSessionStart); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.LoadPinChooser("p", "/a"); got != "conv-a" {
		t.Fatalf("a same-root re-persist lost the chooser: %q", got)
	}
	// Asked about another root, the row says nothing.
	if got, _ := s.LoadPinChooser("p", "/b"); got != "" {
		t.Fatalf("chooser of a root the row does not hold = %q, want \"\"", got)
	}
	// A stale chooser is never stamped onto a newer pin.
	if err := s.SetPinChooser("p", "/b", "conv-b"); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.LoadPinChooser("p", "/a"); got != "conv-a" {
		t.Fatalf("setting a chooser for another root changed this pin's: %q", got)
	}
	// The pin moving clears its chooser in the same statement.
	if err := s.UpsertPin("p", "/b", "", PinSourceRoots); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.LoadPinChooser("p", "/b"); got != "" {
		t.Fatalf("a moved pin kept the old pin's chooser %q", got)
	}
	// An agent's own row never carries the connection's chooser.
	if err := s.UpsertPinForAgent("p", "conv-a", "/b", "", PinSourceSessionStart); err != nil {
		t.Fatal(err)
	}
	if err := s.SetPinChooser("p", "/b", "conv-b"); err != nil {
		t.Fatal(err)
	}
	var agentChooser string
	if err := s.db.QueryRow(`SELECT chosen_by FROM pinned_workspace WHERE proxy_session_id='p' AND logical_agent_id='conv-a'`).Scan(&agentChooser); err != nil || agentChooser != "" {
		t.Fatalf("the agent row's chooser = %q (err %v), want \"\"", agentChooser, err)
	}
}
