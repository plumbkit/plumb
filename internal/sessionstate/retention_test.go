package sessionstate

import (
	"slices"
	"testing"
	"time"
)

// fullServe writes one row into every expendable table for proxy, plus its
// identity record, and returns the store.
func fullServe(t *testing.T, s *Store, proxy string) {
	t.Helper()
	must(t, s.UpsertRead(proxy, "/ws", "/ws/a.go", time.Unix(1, 0), "sha"))
	must(t, s.UpsertConnectionPin(proxy, PinRow{Workspace: "/ws", Source: PinSourceSessionStart}))
	must(t, s.RecordLogicalAgent(proxy, "conv-a"))
	must(t, s.UpsertChosenPinForAgent(proxy, "conv-a", PinRow{Workspace: "/ws/a", Source: PinSourceSessionStart}))
	must(t, s.RecordDeclaredLinkage(proxy, "conv-a"))
	must(t, s.RecordDeclarationRefusal(proxy, "conv-b", DeclarationRefusal{Requested: "/ws/b", SittingOn: "/ws"}))
	must(t, s.MarkConnected(proxy, time.Now()))
	must(t, s.SaveIdentity(proxy, Identity{Name: "calm-" + proxy, SessionID: "sid-" + proxy}))
}

// rowsOf counts proxy's rows per expendable table.
func rowsOf(t *testing.T, s *Store, proxy string) map[string]int {
	t.Helper()
	out := map[string]int{}
	for _, tbl := range expendableTables {
		var n int
		if err := s.db.QueryRow(`SELECT COUNT(*) FROM `+tbl+` WHERE proxy_session_id=?`, proxy).Scan(&n); err != nil { //nolint:gosec // test: tbl from a constant list
			t.Fatalf("count %s: %v", tbl, err)
		}
		out[tbl] = n
	}
	return out
}

func allPresent(rows map[string]int) bool {
	for _, n := range rows {
		if n == 0 {
			return false
		}
	}
	return true
}

func allGone(rows map[string]int) bool {
	for _, n := range rows {
		if n != 0 {
			return false
		}
	}
	return true
}

// The control for every retention test below: fullServe really does reach every
// table Prune reclaims, so "kept" and "reclaimed" are measured on all of them.
func TestRetention_FullServeReachesEveryExpendableTable(t *testing.T) {
	s := newTestStore(t)
	fullServe(t, s, "P")
	if rows := rowsOf(t, s, "P"); !allPresent(rows) {
		t.Fatalf("control: fullServe left a table empty: %v", rows)
	}
}

// A connected serve's rows are never reclaimed, however old every one of them
// is: a pin is written once and held for as long as the conversation works.
func TestRetention_NeverPrunesALiveServe(t *testing.T) {
	s := newTestStore(t)
	fullServe(t, s, "LIVE")
	must(t, s.BackdateSession("LIVE", time.Now().Add(-30*24*time.Hour)))
	must(t, s.Prune(time.Now().Add(-24*time.Hour), "LIVE"))
	if rows := rowsOf(t, s, "LIVE"); !allPresent(rows) {
		t.Fatalf("a live serve lost rows: %v", rows)
	}
}

// A serve that is between connections when a pass runs — reconnecting after a
// dropped transport or a daemon restart — is not in that pass's live list. The
// previous pass saw it connected, and that is what keeps it.
func TestRetention_KeepsAServeSeenWithinTheTTLThoughNotLiveNow(t *testing.T) {
	s := newTestStore(t)
	fullServe(t, s, "BETWEEN")
	must(t, s.BackdateSession("BETWEEN", time.Now().Add(-30*24*time.Hour)))
	// The previous reaper pass, while it was connected.
	must(t, s.Prune(time.Now().Add(-24*time.Hour), "BETWEEN"))
	// This pass: it is reconnecting, so nobody lists it.
	must(t, s.Prune(time.Now().Add(-24*time.Hour)))
	if rows := rowsOf(t, s, "BETWEEN"); !allPresent(rows) {
		t.Fatalf("a serve seen connected within the TTL lost rows: %v", rows)
	}
	// MarkConnected alone (the connect-time stamp) protects it the same way.
	fullServe(t, s, "RECONNECTED")
	must(t, s.BackdateSession("RECONNECTED", time.Now().Add(-30*24*time.Hour)))
	must(t, s.MarkConnected("RECONNECTED", time.Now()))
	must(t, s.Prune(time.Now().Add(-24*time.Hour)))
	if rows := rowsOf(t, s, "RECONNECTED"); !allPresent(rows) {
		t.Fatalf("a serve stamped connected within the TTL lost rows: %v", rows)
	}
}

// A serve gone for longer than the TTL is reclaimed whole, its identity record
// excepted; another serve's rows are untouched.
func TestRetention_ReclaimsAGoneServeWhole(t *testing.T) {
	s := newTestStore(t)
	fullServe(t, s, "GONE")
	fullServe(t, s, "STAYS")
	must(t, s.BackdateSession("GONE", time.Now().Add(-48*time.Hour)))
	must(t, s.Prune(time.Now().Add(-24*time.Hour)))
	if rows := rowsOf(t, s, "GONE"); !allGone(rows) {
		t.Fatalf("a gone serve kept rows: %v", rows)
	}
	if _, ok, _ := s.LoadIdentity("GONE"); !ok {
		t.Fatal("the identity record was reclaimed; it must outlive the TTL")
	}
	if rows := rowsOf(t, s, "STAYS"); !allPresent(rows) {
		t.Fatalf("a fresh serve lost rows to another's prune: %v", rows)
	}
}

// All or nothing: one recent row, in ANY expendable table, is a sign of life
// that keeps every row of its serve, because reclaiming the old ones alone
// leaves a routing state nobody ever had — here, a committed agent whose chosen
// pin is gone.
func TestRetention_NeverReclaimsPartOfAServe(t *testing.T) {
	freshen := map[string]func(s *Store, p string) error{
		"read_tracking": func(s *Store, p string) error {
			return s.UpsertRead(p, "/ws", "/ws/fresh.go", time.Unix(1, 0), "")
		},
		"pinned_workspace": func(s *Store, p string) error { return s.UpsertPin(p, "/ws", "go", PinSourceRoots) },
		"logical_agent":    func(s *Store, p string) error { return s.RecordLogicalAgent(p, "conv-fresh") },
		"declared_linkage": func(s *Store, p string) error { return s.RecordDeclaredLinkage(p, "conv-fresh") },
		"declaration_refusal": func(s *Store, p string) error {
			return s.RecordDeclarationRefusal(p, "conv-fresh", DeclarationRefusal{Requested: "/ws/x"})
		},
		"connection_state": func(s *Store, p string) error { return s.MarkConnected(p, time.Now()) },
	}
	for _, tbl := range expendableTables {
		t.Run(tbl, func(t *testing.T) {
			fresh, ok := freshen[tbl]
			if !ok {
				t.Fatalf("no way to freshen %s: a new expendable table needs a case here", tbl)
			}
			s := newTestStore(t)
			fullServe(t, s, "MIXED")
			must(t, s.BackdateSession("MIXED", time.Now().Add(-48*time.Hour)))
			must(t, fresh(s, "MIXED")) // one fresh row
			must(t, s.Prune(time.Now().Add(-24*time.Hour)))
			if rows := rowsOf(t, s, "MIXED"); !allPresent(rows) {
				t.Fatalf("part of a serve with a recent %s row was reclaimed: %v", tbl, rows)
			}
			a := mustLoad(t, s, "MIXED").Agents["conv-a"]
			if !a.Committed || !a.ChoseRoot || a.Pin == nil {
				t.Fatalf("conv-a = %+v, want its whole routing state", a)
			}
		})
	}
}

// The connection stamp never moves backwards: a late, older stamp cannot age a
// serve into the sweep.
func TestRetention_MarkConnectedIsMonotonic(t *testing.T) {
	s := newTestStore(t)
	now := time.Now()
	must(t, s.MarkConnected("P", now))
	must(t, s.MarkConnected("P", now.Add(-72*time.Hour)))
	var at int64
	if err := s.db.QueryRow(`SELECT last_seen_at FROM connection_state WHERE proxy_session_id='P'`).Scan(&at); err != nil {
		t.Fatal(err)
	}
	if at != now.UnixMilli() {
		t.Fatalf("last_seen_at = %d, want %d", at, now.UnixMilli())
	}
}

// Every table keyed by proxy session ID is either reclaimed with its serve or
// deliberately kept (the identity record and its credential); a new table must
// choose, or a gone serve leaves it behind.
func TestRetention_EveryProxySessionTableIsClassified(t *testing.T) {
	kept := []string{"resume_credential", "session_names"}
	for _, tbl := range namespacedTables {
		if !slices.Contains(expendableTables, tbl) && !slices.Contains(kept, tbl) {
			t.Errorf("%s is keyed by proxy session but neither reclaimed nor kept on purpose", tbl)
		}
	}
	for _, tbl := range expendableTables {
		if !slices.Contains(namespacedTables, tbl) {
			t.Errorf("%s is reclaimed by Prune but a namespace purge does not reach it", tbl)
		}
	}
}
