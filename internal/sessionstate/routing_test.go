package sessionstate

import (
	"database/sql"
	"fmt"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"
)

// buildAtVersion creates a database at schema version v by running the real
// baseline and the real migration steps up to v, so an upgrade test starts from
// exactly the shape an installed daemon of that version has on disk.
func buildAtVersion(t *testing.T, path string, v int) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if _, err := db.Exec(schema); err != nil {
		t.Fatalf("baseline: %v", err)
	}
	for i := 2; i <= v; i++ {
		if step, ok := migrationSteps[i]; ok {
			if err := runMigrationStep(db, i, step); err != nil {
				t.Fatalf("step v%d: %v", i, err)
			}
		}
	}
	return db
}

// seedLegacy writes the rows a v12 or v13 daemon leaves behind for a shared
// connection: a coordinator that pinned the connection and its own row, a
// subagent observed only, an agent with only a pre-v8 pin row, a legacy
// roots-origin follower row, and a serve that is long gone. Column lists are
// explicit, so the same rows seed both shapes.
func seedLegacy(t *testing.T, db *sql.DB, now int64) {
	t.Helper()
	old := now - int64(72*time.Hour/time.Millisecond)
	const pin = `INSERT INTO pinned_workspace (proxy_session_id, logical_agent_id, workspace, language, source, updated_at) VALUES `
	stmts := []string{
		fmt.Sprintf(pin+`('P', '', '/ws/a', 'go', 'session_start', %d)`, now-5),
		fmt.Sprintf(pin+`('P', 'conv-a', '/ws/a', 'go', 'session_start', %d)`, now-4),
		fmt.Sprintf(pin+`('P', 'pre-v8', '/ws/b', 'go', 'session_start', %d)`, now-3),
		fmt.Sprintf(pin+`('P', 'follower', '/ws/a', 'go', 'roots', %d)`, now-2),
		fmt.Sprintf(`INSERT INTO logical_agent (proxy_session_id, logical_agent_id, updated_at) VALUES ('P', 'conv-a', %d)`, now-10),
		fmt.Sprintf(`INSERT INTO logical_agent VALUES ('P', 'conv-a/sub', %d, 'calm-otter', 'sid-1')`, now-1),
		fmt.Sprintf(`INSERT INTO declared_linkage VALUES ('P', 'conv-a', %d)`, now-6),
		fmt.Sprintf(`INSERT INTO read_tracking VALUES ('P', '', '/ws/a', '/ws/a/x.go', 1, 'sha', %d)`, now),
		fmt.Sprintf(pin+`('GONE', '', '/ws/old', 'go', 'roots', %d)`, old),
	}
	for _, q := range stmts {
		if _, err := db.Exec(q); err != nil {
			t.Fatalf("seed %q: %v", q, err)
		}
	}
}

// The v14 step must run on the UPGRADE path with the rows every installed
// database already holds — one still at v12, which also takes the v13 step on
// the way, and one at v13 — and its back-fills must choose the direction that
// refuses rather than misroutes when history cannot say. A v13 chooser survives.
func TestMigrateToV14_BackfillsRoutingStateFromExistingRows(t *testing.T) {
	for _, from := range []int{12, 13} {
		t.Run(fmt.Sprintf("from v%d", from), func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "state.db")
			db := buildAtVersion(t, path, from)
			now := time.Now().UnixMilli()
			seedLegacy(t, db, now)
			wantChooser := ""
			if from == 13 {
				wantChooser = "conv-a"
				if _, err := db.Exec(`UPDATE pinned_workspace SET chosen_by='conv-a' WHERE proxy_session_id='P' AND logical_agent_id=''`); err != nil {
					t.Fatal(err)
				}
			}
			db.Close()
			for i := range 2 { // the second open is the idempotence check
				s, err := openAt(path)
				if err != nil {
					t.Fatalf("open #%d: %v", i+1, err)
				}
				checkMigratedRoutingState(t, s, now, wantChooser)
				s.Close()
			}
		})
	}
}

func checkMigratedRoutingState(t *testing.T, s *Store, now int64, wantChooser string) {
	t.Helper()
	if got := userVersion(t, s); got != SchemaVersion || SchemaVersion != 14 {
		t.Fatalf("user_version = %d, SchemaVersion = %d, want 14", got, SchemaVersion)
	}
	st, err := s.LoadRoutingState("P")
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]AgentRouting{
		"conv-a":     {Committed: true, ChoseRoot: true},
		"conv-a/sub": {Committed: true},
		"pre-v8":     {Committed: true, ChoseRoot: true},
		"follower":   {Committed: true},
	}
	for id, w := range want {
		got := st.Agents[id]
		if got.Committed != w.Committed || got.ChoseRoot != w.ChoseRoot {
			t.Errorf("agent %s = committed %v chose %v, want %v %v", id, got.Committed, got.ChoseRoot, w.Committed, w.ChoseRoot)
		}
	}
	if len(st.Agents) != len(want) {
		t.Errorf("agents = %v, want exactly %d", keys(st.Agents), len(want))
	}
	if p := st.ConnectionPin; p == nil || p.Workspace != "/ws/a" || p.ChosenBy != wantChooser || p.Unverified {
		t.Errorf("connection pin = %+v, want /ws/a chosen by %q, not unverified", p, wantChooser)
	}
	if !slices.Equal(st.Declared, []string{"conv-a"}) {
		t.Errorf("declared = %v", st.Declared)
	}
	var seen int64
	if err := s.db.QueryRow(`SELECT last_seen_at FROM connection_state WHERE proxy_session_id='P'`).Scan(&seen); err != nil || seen != now {
		t.Errorf("P last seen = %d (%v), want its newest row %d", seen, err, now)
	}
	if r, _, _ := s.RosterIdentityFor("P", "conv-a/sub"); r.Name != "calm-otter" {
		t.Errorf("the roster identity did not survive: %+v", r)
	}
}

func TestMigrateV14_FreshDatabaseHasTheRoutingState(t *testing.T) {
	s := newTestStore(t)
	for _, tbl := range []string{"declaration_refusal", "connection_state"} {
		if !tableExists(t, s, tbl) {
			t.Errorf("a fresh database lacks %s", tbl)
		}
	}
	if cols := pinColumns(t, s); !cols["chosen_by"] || !cols["unverified"] || !cols["chosen_root"] {
		t.Errorf("pinned_workspace columns = %v", cols)
	}
	if cols := logicalAgentColumns(t, s); !cols["committed"] || !cols["chose_root"] {
		t.Errorf("logical_agent columns = %v", cols)
	}
}

func keys(m map[string]AgentRouting) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// Every fact written is read back as written, and nothing more.
func TestRoutingState_RoundTripsEveryFact(t *testing.T) {
	s := newTestStore(t)
	must(t, s.UpsertConnectionPin("P", PinRow{Workspace: "/ws/a", Language: "go", Source: PinSourceSessionStart, Unverified: true}))
	must(t, s.SetPinChooser("P", "/ws/a", "conv-a"))
	must(t, s.RecordLogicalAgent("P", "conv-a"))
	must(t, s.RecordLogicalAgent("P", "conv-b"))
	must(t, s.UpsertChosenPinForAgent("P", "conv-b", PinRow{Workspace: "/ws/b", Language: "rust", Source: PinSourceSessionStart}))
	must(t, s.RecordDeclarationRefusal("P", "conv-c", DeclarationRefusal{Requested: "/ws/c", SittingOn: "/ws/a"}))
	must(t, s.RecordDeclaredLinkage("P", "conv-b"))
	must(t, s.MarkContested("P"))
	must(t, s.RecordLogicalAgent("OTHER", "conv-z")) // another serve's rows never leak in

	st, err := s.LoadRoutingState("P")
	must(t, err)
	if p := st.ConnectionPin; p == nil || *p != (PinRow{Workspace: "/ws/a", Language: "go", Source: PinSourceSessionStart, ChosenBy: "conv-a", Unverified: true}) {
		t.Errorf("connection pin = %+v", p)
	}
	if a := st.Agents["conv-a"]; !a.Committed || a.ChoseRoot || a.Pin != nil || a.Refusal != nil {
		t.Errorf("conv-a = %+v, want committed only", a)
	}
	b := st.Agents["conv-b"]
	if !b.Committed || !b.ChoseRoot || b.Pin == nil || b.Pin.Workspace != "/ws/b" || b.Pin.Language != "rust" {
		t.Errorf("conv-b = %+v, want committed, chosen, pinned at /ws/b", b)
	}
	if c := st.Agents["conv-c"]; c.Committed || c.Refusal == nil || *c.Refusal != (DeclarationRefusal{Requested: "/ws/c", SittingOn: "/ws/a"}) {
		t.Errorf("conv-c = %+v, want an uncommitted pending refusal", c)
	}
	if !st.Contested || !slices.Equal(st.Declared, []string{"conv-b"}) || len(st.Agents) != 3 {
		t.Errorf("contested %v declared %v agents %v", st.Contested, st.Declared, keys(st.Agents))
	}

	must(t, s.ClearDeclarationRefusal("P", "conv-c"))
	st, err = s.LoadRoutingState("P")
	must(t, err)
	if _, ok := st.Agents["conv-c"]; ok {
		t.Errorf("a cleared refusal left conv-c behind: %+v", st.Agents["conv-c"])
	}
}

// A roster name is not a committed identity: only RecordLogicalAgent commits,
// and committing keeps the roster columns.
func TestRoutingState_RosterRowIsNotACommittedIdentity(t *testing.T) {
	s := newTestStore(t)
	must(t, s.RecordRosterIdentity("P", "conv/agent", "calm-otter", "sid-1"))
	st, _ := s.LoadRoutingState("P")
	if st.Agents["conv/agent"].Committed {
		t.Fatal("a roster row alone reads as a committed identity")
	}
	must(t, s.RecordLogicalAgent("P", "conv/agent"))
	st, _ = s.LoadRoutingState("P")
	if !st.Agents["conv/agent"].Committed {
		t.Fatal("RecordLogicalAgent did not commit an existing roster row")
	}
	if r, ok, _ := s.RosterIdentityFor("P", "conv/agent"); !ok || r.Name != "calm-otter" {
		t.Fatalf("committing dropped the roster identity: %+v %v", r, ok)
	}
	must(t, s.RecordRosterIdentity("P", "conv/agent", "calm-otter", "sid-1"))
	if st, _ = s.LoadRoutingState("P"); !st.Agents["conv/agent"].Committed {
		t.Fatal("re-recording the roster name un-committed the identity")
	}
}

// Choosing a root does not commit an identity, and committing one does not say
// it chose a root: they are separate facts with separate writers.
func TestRoutingState_ChoosingARootLeavesCommittedAlone(t *testing.T) {
	s := newTestStore(t)
	must(t, s.UpsertChosenPinForAgent("P", "conv-a", PinRow{Workspace: "/ws/a", Source: PinSourceSessionStart}))
	if a := mustLoad(t, s, "P").Agents["conv-a"]; a.Committed || !a.ChoseRoot || a.Pin == nil {
		t.Fatalf("conv-a = %+v, want chosen and pinned, not committed", a)
	}
	must(t, s.RecordLogicalAgent("P", "conv-a"))
	must(t, s.UpsertChosenPinForAgent("P", "conv-a", PinRow{Workspace: "/ws/b", Source: PinSourceSessionStart}))
	if a := mustLoad(t, s, "P").Agents["conv-a"]; !a.Committed || !a.ChoseRoot || a.Pin.Workspace != "/ws/b" {
		t.Fatalf("conv-a = %+v, want committed, chosen, moved to /ws/b", a)
	}
	// A pin row deleted while the choice stands is what a restore must refuse on,
	// so deleting the row must not quietly forget the choice.
	must(t, s.DeletePinForAgent("P", "conv-a"))
	if a := mustLoad(t, s, "P").Agents["conv-a"]; !a.ChoseRoot || a.Pin != nil {
		t.Fatalf("conv-a = %+v, want the choice kept without a pin", a)
	}
}

func mustLoad(t *testing.T, s *Store, proxy string) RoutingState {
	t.Helper()
	st, err := s.LoadRoutingState(proxy)
	must(t, err)
	return st
}

// A pin write that does not say the pin arrived unverified records a verified
// one, and the chooser survives only while the root stays put.
func TestRoutingState_PinWriteRecordsUnverifiedAndKeepsChooserOnlyOnTheSameRoot(t *testing.T) {
	s := newTestStore(t)
	must(t, s.UpsertConnectionPin("P", PinRow{Workspace: "/ws/a", Source: PinSourceSessionStart, Unverified: true}))
	must(t, s.SetPinChooser("P", "/ws/a", "conv-a"))
	if p := mustLoad(t, s, "P").ConnectionPin; !p.Unverified || p.ChosenBy != "conv-a" {
		t.Fatalf("connection pin = %+v, want unverified and chosen by conv-a", p)
	}
	must(t, s.UpsertConnectionPin("P", PinRow{Workspace: "/ws/a", Source: PinSourceSessionStart}))
	if p := mustLoad(t, s, "P").ConnectionPin; p.Unverified || p.ChosenBy != "conv-a" {
		t.Fatalf("same root rewritten: %+v, want verified and still chosen by conv-a", p)
	}
	must(t, s.UpsertPin("P", "/ws/b", "go", PinSourceRoots))
	if p := mustLoad(t, s, "P").ConnectionPin; p.ChosenBy != "" || p.Unverified || p.Workspace != "/ws/b" {
		t.Fatalf("moved pin = %+v, want /ws/b chosen by nobody", p)
	}
}

func TestRoutingState_NilAndBlankAreSafe(t *testing.T) {
	var s *Store
	must(t, s.UpsertConnectionPin("P", PinRow{Workspace: "/ws"}))
	must(t, s.UpsertChosenPinForAgent("P", "a", PinRow{Workspace: "/ws"}))
	must(t, s.RecordDeclarationRefusal("P", "a", DeclarationRefusal{Requested: "/x"}))
	must(t, s.ClearDeclarationRefusal("P", "a"))
	must(t, s.MarkContested("P"))
	must(t, s.MarkConnected("P", time.Now()))
	if st, err := s.LoadRoutingState("P"); err != nil || len(st.Agents) != 0 || st.ConnectionPin != nil {
		t.Fatalf("nil store state = %+v, %v", st, err)
	}

	store := newTestStore(t)
	must(t, store.UpsertChosenPinForAgent("P", "", PinRow{Workspace: "/ws"}))
	must(t, store.RecordDeclarationRefusal("P", "a", DeclarationRefusal{}))
	must(t, store.UpsertConnectionPin("P", PinRow{}))
	if st := mustLoad(t, store, "P"); len(st.Agents) != 0 || st.ConnectionPin != nil {
		t.Fatalf("blank writes left rows: %+v", st)
	}
}

// Concurrent writers on one connection, and a reaper pass that knows it is
// connected, leave exactly the state the writers wrote.
func TestRoutingState_ConcurrentWritersAndReaper(t *testing.T) {
	s := newTestStore(t)
	const agents = 16
	var wg sync.WaitGroup
	errs := make(chan error, agents*8)
	for i := range agents {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			id := fmt.Sprintf("conv-%02d", i)
			ws := fmt.Sprintf("/ws/%02d", i)
			errs <- s.RecordLogicalAgent("P", id)
			errs <- s.UpsertChosenPinForAgent("P", id, PinRow{Workspace: ws, Source: PinSourceSessionStart})
			errs <- s.RecordDeclarationRefusal("P", id, DeclarationRefusal{Requested: ws + "-x", SittingOn: ws})
			if i%2 == 0 {
				errs <- s.ClearDeclarationRefusal("P", id)
			}
			errs <- s.Prune(time.Now().Add(time.Hour), "P")
			_, err := s.LoadRoutingState("P")
			errs <- err
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	st := mustLoad(t, s, "P")
	if len(st.Agents) != agents {
		t.Fatalf("agents = %v, want %d", keys(st.Agents), agents)
	}
	for i := range agents {
		id := fmt.Sprintf("conv-%02d", i)
		a := st.Agents[id]
		if !a.Committed || !a.ChoseRoot || a.Pin == nil || a.Pin.Workspace != fmt.Sprintf("/ws/%02d", i) {
			t.Errorf("%s = %+v", id, a)
		}
		if (a.Refusal == nil) != (i%2 == 0) {
			t.Errorf("%s refusal = %+v, want present only for odd agents", id, a.Refusal)
		}
	}
}

// A chooser is a fact about the root it was recorded for. An older binary that
// moves the pin sets workspace and knows nothing of chosen_by, so the previous
// root's chooser is left in the row; read against the new root it is unknown:
// the anonymous chooser for a session_start pin, nobody for any other.
func TestRoutingState_AChooserCountsOnlyForTheRootItWasRecordedFor(t *testing.T) {
	for _, tc := range []struct {
		source PinSource
		want   string
	}{{PinSourceSessionStart, PinChooserAnonymous}, {PinSourceRoots, ""}} {
		s := newTestStore(t)
		must(t, s.UpsertConnectionPin("P", PinRow{Workspace: "/ws/a", Source: PinSourceSessionStart, ChosenBy: "conv-a"}))
		if p := mustLoad(t, s, "P").ConnectionPin; p.ChosenBy != "conv-a" {
			t.Fatalf("connection pin = %+v, want chosen by conv-a", p)
		}
		if _, err := s.db.Exec(`UPDATE pinned_workspace SET workspace='/ws/b', source=? WHERE proxy_session_id='P' AND logical_agent_id=''`, string(tc.source)); err != nil {
			t.Fatal(err)
		}
		if p := mustLoad(t, s, "P").ConnectionPin; p.ChosenBy != tc.want {
			t.Errorf("%s pin moved by an older binary reads as chosen by %q, want %q", tc.source, p.ChosenBy, tc.want)
		}
		if got, err := s.LoadPinChooser("P", "/ws/b"); err != nil || got != tc.want {
			t.Errorf("%s: LoadPinChooser = %q, %v, want %q", tc.source, got, err, tc.want)
		}
		// Naming the chooser again binds it to the root the row now holds.
		must(t, s.SetPinChooser("P", "/ws/b", "conv-b"))
		if p := mustLoad(t, s, "P").ConnectionPin; p.ChosenBy != "conv-b" {
			t.Errorf("%s: after SetPinChooser the pin reads as chosen by %q, want conv-b", tc.source, p.ChosenBy)
		}
	}
}

// A move writes its chooser with the pin and binds it to the new root; a write
// to the same root keeps the chooser it has.
func TestRoutingState_AMoveRecordsItsChooserForTheNewRoot(t *testing.T) {
	s := newTestStore(t)
	must(t, s.UpsertConnectionPin("P", PinRow{Workspace: "/ws/a", Source: PinSourceSessionStart, ChosenBy: "conv-a"}))
	must(t, s.UpsertConnectionPin("P", PinRow{Workspace: "/ws/b", Source: PinSourceSessionStart, ChosenBy: "conv-b"}))
	if p := mustLoad(t, s, "P").ConnectionPin; p.Workspace != "/ws/b" || p.ChosenBy != "conv-b" {
		t.Errorf("moved pin = %+v, want /ws/b chosen by conv-b", p)
	}
	must(t, s.UpsertConnectionPin("P", PinRow{Workspace: "/ws/b", Source: PinSourceSessionStart, ChosenBy: "conv-c"}))
	if p := mustLoad(t, s, "P").ConnectionPin; p.ChosenBy != "conv-b" {
		t.Errorf("a same-root write changed the chooser to %q, want conv-b kept", p.ChosenBy)
	}
}

// A pin promoted from roots to session_start on the SAME root records its new
// chooser in that write: the row must never read as "nobody chose it" between
// the promotion and a later SetPinChooser. A chooser already bound to the root
// stays, and a legacy row's empty chooser is not overwritten by a write that
// names nobody.
func TestRoutingState_ASameRootPromotionRecordsItsChooserInTheSameWrite(t *testing.T) {
	s := newTestStore(t)
	must(t, s.UpsertConnectionPin("P", PinRow{Workspace: "/ws/a", Source: PinSourceRoots}))
	must(t, s.UpsertConnectionPin("P", PinRow{Workspace: "/ws/a", Source: PinSourceSessionStart, ChosenBy: PinChooserAnonymous}))
	if p := mustLoad(t, s, "P").ConnectionPin; p.ChosenBy != PinChooserAnonymous || p.Source != PinSourceSessionStart {
		t.Errorf("promoted pin = %+v, want session_start chosen by %q in the promotion's own write", p, PinChooserAnonymous)
	}
	must(t, s.UpsertConnectionPin("P", PinRow{Workspace: "/ws/a", Source: PinSourceSessionStart, ChosenBy: "conv-b"}))
	if p := mustLoad(t, s, "P").ConnectionPin; p.ChosenBy != PinChooserAnonymous {
		t.Errorf("a second same-root write took the pin from its chooser: %q", p.ChosenBy)
	}

	// A chooser an older binary left bound to another root is no chooser: the
	// same-root write that names one records it for this root.
	stale := newTestStore(t)
	must(t, stale.UpsertConnectionPin("P", PinRow{Workspace: "/ws/a", Source: PinSourceSessionStart, ChosenBy: "conv-a"}))
	if _, err := stale.db.Exec(`UPDATE pinned_workspace SET workspace='/ws/b' WHERE proxy_session_id='P' AND logical_agent_id=''`); err != nil {
		t.Fatal(err)
	}
	must(t, stale.UpsertConnectionPin("P", PinRow{Workspace: "/ws/b", Source: PinSourceSessionStart, ChosenBy: "conv-b"}))
	if p := mustLoad(t, stale, "P").ConnectionPin; p.ChosenBy != "conv-b" {
		t.Errorf("a same-root write naming conv-b over a stale chooser reads as %q, want conv-b", p.ChosenBy)
	}

	// Control: a legacy session_start row whose chooser is empty and bound to its
	// root keeps it through a restore's write, which names nobody.
	legacy := newTestStore(t)
	must(t, legacy.UpsertPin("P", "/ws/a", "", PinSourceSessionStart))
	must(t, legacy.UpsertConnectionPin("P", PinRow{Workspace: "/ws/a", Source: PinSourceSessionStart}))
	if p := mustLoad(t, legacy, "P").ConnectionPin; p.ChosenBy != "" {
		t.Errorf("a restore's write of a legacy row recorded chooser %q, want it left as nobody", p.ChosenBy)
	}
}
