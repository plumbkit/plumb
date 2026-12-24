package cli

// conn_routing_restart_test.go — the restart matrix for the connection's routing
// facts (conn_routing_state.go, conn_logical_agent_seed.go).
//
// For every fact: set it on a live connection, observe how that connection
// routes, restart (close it and attach a new connection under the same proxy
// session, as handleInitialize and OnInit do), and observe again. The two
// observations must be identical. Then the same sequence with the fact's row
// deleted before the restart: the connection must refuse where it can no longer
// know, and never resolve an agent into another conversation's project.
//
// TestRoutingRebuildsFromTheRowsAlone then rebuilds a connection with nothing but
// the database: a fresh data directory, no session files, no process state.

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/plumbkit/plumb/internal/identity"
	"github.com/plumbkit/plumb/internal/sessionstate"
	"github.com/plumbkit/plumb/internal/sqlitex"
)

const matrixProxy = "proxy-routing-matrix"

// callRouting is how one caller's first call routes: the workspace it resolves
// against, whether a state-changing call is refused, and whether its path-bearing
// calls are refused as unpinned.
type callRouting struct {
	ws           string
	writeRefused bool
	unpinned     bool
}

// connRouting is a connection's routing as its callers see it.
type connRouting struct {
	conn       string
	chooser    string
	unverified bool
	contested  bool
	calls      map[string]callRouting
}

// observeRouting makes each caller's first call the way the server does: the
// refusal hook asks about a write, OnBeforeTool commits the identity, and the
// tool resolves its workspace. "" is a call with no identity.
func observeRouting(s *connSession, callers []string) connRouting {
	v := s.view()
	out := connRouting{conn: v.acquiredRoot, chooser: v.pinChooser, unverified: v.pinUnverifiedReplay, contested: s.pinContested(), calls: map[string]callRouting{}}
	for _, id := range callers {
		ctx := context.Background()
		if id != "" {
			ctx = ctxOf(id)
		}
		refused := s.refuseSharedStateChange(ctx, "write_file", id) != nil
		if id != "" {
			s.recordLogicalAgentCall(id)
		}
		out.calls[id] = callRouting{ws: s.workspaceFor(ctx), writeRefused: refused, unpinned: s.unpinnedAgentErr(ctx) != nil}
	}
	return out
}

// deleteRows runs a fact's row deletion against the live database, through a
// second connection as an operator or a broken migration would.
func deleteRows(t *testing.T, stmts ...string) {
	t.Helper()
	db, err := sqlitex.Open(sessionstate.DBPath(), sqlitex.Options{MaxOpenConns: 1})
	if err != nil {
		t.Fatalf("open the state database: %v", err)
	}
	defer db.Close()
	for _, q := range stmts {
		if _, err := db.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
}

// routingFact is one row of the matrix.
type routingFact struct {
	name    string
	callers []string
	// setup makes the fact true on a live connection. ws holds three projects.
	setup func(t *testing.T, s *connSession, ws []string)
	// replay is the pin the reconnecting serve replays in its initialize _meta.
	replay func(ws []string) string
	// rows deletes the fact's rows, for the control.
	rows []string
	// control judges the connection that came back without the rows.
	control func(t *testing.T, got connRouting, ws []string)
}

// restartWith runs fact's sequence and returns the routing observed before and
// after the restart, the rows deleted in between when deleteRow is set.
func restartWith(t *testing.T, f routingFact, deleteRow bool) (before, after connRouting, ws []string) {
	t.Helper()
	store, ss := newOriginStore(t)
	ws = gitRoots(t, 3)
	first := newPersistSession(t, store, ss, matrixProxy)
	f.setup(t, first, ws)
	before = observeRouting(first, f.callers)
	first.close()
	if deleteRow {
		deleteRows(t, f.rows...)
	}
	second := newPersistSession(t, store, ss, matrixProxy)
	if f.replay != nil {
		second.mutate(func(v *sessionView) { v.replayedPin = f.replay(ws) })
	}
	second.attachOnInit(context.Background(), rootsSilent())
	return before, observeRouting(second, f.callers), ws
}

// neverIn fails when any caller in got resolves against one of roots.
func neverIn(t *testing.T, got connRouting, caller string, roots ...string) {
	t.Helper()
	for _, r := range roots {
		if got.calls[caller].ws == r {
			t.Errorf("without its row %q resolves against %s, another conversation's project", caller, r)
		}
	}
}

func routingFacts() []routingFact {
	return []routingFact{
		{
			// The A3 shape: conv-a is the connection, conv-b chose its own
			// project, and conv-a's rows are a week old when the daemon restarts.
			name:    "identities and declarations",
			callers: []string{"", "conv-b", "conv-a"},
			setup: func(t *testing.T, s *connSession, ws []string) {
				t.Helper()
				pinConnAs(t, s, "conv-a", ws[0])
				s.recordLogicalAgentAttach("conv-b")
				if _, err := s.repinWorkspace(ctxOf("conv-b"), ws[1], "", false, false); err != nil {
					t.Fatalf("conv-b's first pin: %v", err)
				}
				if err := s.sessionState.BackdateLogicalAgents(matrixProxy, time.Now().Add(-7*24*time.Hour)); err != nil {
					t.Fatal(err)
				}
			},
			rows: []string{`DELETE FROM logical_agent`, `DELETE FROM declared_linkage`},
			control: func(t *testing.T, got connRouting, ws []string) {
				t.Helper()
				if !got.calls["conv-b"].writeRefused {
					t.Error("without its declaration conv-b's write was admitted")
				}
				neverIn(t, got, "conv-b", ws[0])
			},
		},
		{
			// conv-a is the connection's own conversation and chose a project of its
			// own for its shard. Without the row the connection pin is all that is
			// left to seed it from, and that is the misroute.
			name:    "an agent's chosen root",
			callers: []string{"conv-a"},
			setup: func(t *testing.T, s *connSession, ws []string) {
				t.Helper()
				pinConnAs(t, s, "conv-a", ws[0])
				s.recordLogicalAgentAttach("conv-b")
				if _, err := s.repinWorkspace(ctxOf("conv-a"), ws[2], "", true, false); err != nil {
					t.Fatalf("conv-a moves its own shard: %v", err)
				}
			},
			rows: []string{`DELETE FROM pinned_workspace WHERE logical_agent_id='conv-a'`},
			control: func(t *testing.T, got connRouting, ws []string) {
				t.Helper()
				if c := got.calls["conv-a"]; !c.unpinned || c.ws != "" {
					t.Errorf("without its row conv-a = %+v, want refused as unpinned; it chose %s, not the connection's %s", c, ws[2], ws[0])
				}
			},
		},
		{
			// conv-a chose the connection's pin; conv-b only arrived.
			name:    "who chose the connection pin",
			callers: []string{"conv-b", "conv-a"},
			setup: func(t *testing.T, s *connSession, _ []string) {
				t.Helper()
				pinConnAs(t, s, "conv-a", gitRoots(t, 1)[0])
				s.recordLogicalAgentCall("conv-b")
			},
			rows: []string{`UPDATE pinned_workspace SET chosen_by='' WHERE logical_agent_id=''`},
			control: func(t *testing.T, got connRouting, _ []string) {
				t.Helper()
				if c := got.calls["conv-b"]; !c.unpinned || c.ws != "" {
					t.Errorf("without the chooser conv-b = %+v, want refused as unpinned, never on conv-a's pin", c)
				}
			},
		},
		{
			// conv-a was working in the connection's project (a pin nobody chose,
			// which it adopted) when conv-b moved the connection: conv-a is kept.
			name:    "a kept root",
			callers: []string{"conv-a", "conv-b"},
			setup: func(t *testing.T, s *connSession, ws []string) {
				t.Helper()
				s.attachWorkspace(context.Background(), "file://"+ws[0])
				s.recordLogicalAgentAttach("conv-a")
				s.recordLogicalAgentAttach("conv-b")
				_ = s.workspaceFor(ctxOf("conv-a"))
				if _, err := s.repinConnection(ctxOf("conv-b"), ws[1], "", false); err != nil {
					t.Fatalf("conv-b moves the connection: %v", err)
				}
			},
			rows: []string{`DELETE FROM pinned_workspace WHERE logical_agent_id='conv-a'`},
			control: func(t *testing.T, got connRouting, ws []string) {
				t.Helper()
				if c := got.calls["conv-a"]; !c.unpinned || c.ws != "" {
					t.Errorf("without its kept row conv-a = %+v, want refused as unpinned, never in conv-b's %s", c, ws[1])
				}
			},
		},
		{
			// A subagent seeded on its conversation's root asked for an unrelated
			// project and was refused: it resolves against nothing until it chooses.
			name:    "a refused declaration",
			callers: []string{"conv-a/sub"},
			setup: func(t *testing.T, s *connSession, ws []string) {
				t.Helper()
				pinConnAs(t, s, "conv-a", ws[0])
				s.recordLogicalAgentAttach("conv-b")
				s.recordLogicalAgentCall("conv-a/sub")
				if _, err := s.repinWorkspace(ctxOf("conv-a/sub"), ws[2], "", false, false); err == nil {
					t.Fatal("precondition: the subagent's move to an unrelated project should be refused")
				}
			},
			rows: []string{`DELETE FROM declaration_refusal`},
			// The refusal is the only evidence the subagent tried to leave. Without
			// it the subagent is back where any new subagent of its conversation
			// starts: its conversation's own root.
			control: func(t *testing.T, got connRouting, ws []string) {
				t.Helper()
				if c := got.calls["conv-a/sub"]; c.ws != ws[0] || c.unpinned {
					t.Errorf("without the refusal conv-a/sub = %+v, want its conversation's %s", c, ws[0])
				}
			},
		},
		{
			// Forced moves back and forth latch the connection as contested, which
			// changes the advice a refused re-pin gives.
			name: "the contested latch",
			setup: func(t *testing.T, s *connSession, ws []string) {
				t.Helper()
				if _, err := s.repinWorkspace(context.Background(), ws[0], "", false, false); err != nil {
					t.Fatal(err)
				}
				for _, w := range []string{ws[1], ws[2], ws[0], ws[1]} {
					if _, err := s.repinWorkspace(context.Background(), w, "", true, false); err != nil {
						t.Fatal(err)
					}
				}
				if !s.pinContested() {
					t.Fatal("precondition: the connection should be contested")
				}
			},
			rows: []string{`DELETE FROM connection_state`},
			// Advice only: without the row the connection is merely not contested.
			control: func(t *testing.T, got connRouting, ws []string) {
				t.Helper()
				if got.conn != ws[1] {
					t.Errorf("without the latch the connection pin moved to %q", got.conn)
				}
			},
		},
		{
			// The pin arrived over the unauthenticated replay channel, with no row,
			// and is recorded as the claim it is.
			name: "an unverified claim",
			setup: func(t *testing.T, s *connSession, ws []string) {
				t.Helper()
				s.mutate(func(v *sessionView) { v.replayedPin = ws[0] })
				s.attachOnInit(context.Background(), rootsSilent())
				if !s.view().pinUnverifiedReplay {
					t.Fatal("precondition: the replayed pin should be an unverified claim")
				}
			},
			rows: []string{`DELETE FROM pinned_workspace`},
			control: func(t *testing.T, got connRouting, _ []string) {
				t.Helper()
				if got.conn != "" {
					t.Errorf("without its row the connection attached %q with nothing replayed", got.conn)
				}
			},
		},
		{
			// A roots row is a row too: the replay outranks the client's roots
			// only where the database holds no pin for the connection at all.
			name: "a roots pin over a stale replay",
			setup: func(t *testing.T, s *connSession, ws []string) {
				t.Helper()
				s.attachWorkspace(context.Background(), "file://"+ws[0])
			},
			replay: func(ws []string) string { return ws[1] },
			rows:   []string{`DELETE FROM pinned_workspace`},
			control: func(t *testing.T, got connRouting, ws []string) {
				t.Helper()
				if got.conn == ws[1] && !got.unverified {
					t.Error("without the row the replayed pin was attached as a verified declaration")
				}
			},
		},
		{
			// The row outranks the serve's replay: a proxy that recorded an older
			// pin replays it, and the daemon restores the newer row.
			name: "the connection pin over a stale replay",
			setup: func(t *testing.T, s *connSession, ws []string) {
				t.Helper()
				if _, err := s.repinWorkspace(context.Background(), ws[0], "", false, false); err != nil {
					t.Fatal(err)
				}
			},
			replay: func(ws []string) string { return ws[1] },
			rows:   []string{`DELETE FROM pinned_workspace`},
			// With no row the replay is all there is, and it is only ever a claim.
			control: func(t *testing.T, got connRouting, ws []string) {
				t.Helper()
				if got.conn == ws[1] && !got.unverified {
					t.Error("without the row the replayed pin was attached as a verified declaration")
				}
			},
		},
	}
}

func TestRoutingSurvivesARestartFactByFact(t *testing.T) {
	for _, f := range routingFacts() {
		t.Run(f.name, func(t *testing.T) {
			before, after, _ := restartWith(t, f, false)
			if f.replay == nil && !reflect.DeepEqual(before, after) {
				t.Errorf("routing changed across the restart:\n before %+v\n  after %+v", before, after)
			}
			if f.replay != nil && (after.conn != before.conn || after.unverified) {
				t.Errorf("the stale replay outranked the row: before %+v, after %+v", before, after)
			}
		})
	}
}

func TestRoutingWithoutItsRowRefusesRatherThanMisroutes(t *testing.T) {
	for _, f := range routingFacts() {
		t.Run(f.name, func(t *testing.T) {
			_, after, ws := restartWith(t, f, true)
			f.control(t, after, ws)
		})
	}
}

// TestRoutingRebuildsFromTheRowsAlone: nothing but session_state.db crosses the
// restart. The connection that comes back is built in a fresh data directory,
// with no session files and no state of the process that made the rows, and it
// routes exactly as the live connection did.
func TestRoutingRebuildsFromTheRowsAlone(t *testing.T) {
	store, ss := newOriginStore(t)
	ws := gitRoots(t, 3)
	callers := []string{"", "conv-a", "conv-b", "conv-a/sub", "conv-c"}

	first := newPersistSession(t, store, ss, matrixProxy)
	pinConnAs(t, first, "conv-a", ws[0])
	first.recordLogicalAgentAttach("conv-b")
	if _, err := first.repinWorkspace(ctxOf("conv-b"), ws[1], "", false, false); err != nil {
		t.Fatal(err)
	}
	if _, err := first.repinWorkspace(ctxOf("conv-a"), ws[2], "", true, false); err != nil {
		t.Fatal(err)
	}
	before := observeRouting(first, callers)
	liveChose := map[string]bool{}
	for _, id := range callers {
		liveChose[id] = first.logicalAgents.ChoseRoot(id)
	}
	first.close()
	ss.Close()

	rows, err := os.ReadFile(sessionstate.DBPath())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_DATA_HOME", t.TempDir()) // a new data directory: no session files
	if err := os.MkdirAll(filepath.Dir(sessionstate.DBPath()), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(sessionstate.DBPath(), rows, 0o600); err != nil {
		t.Fatal(err)
	}
	fresh, err := sessionstate.Open()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { fresh.Close() })

	second := newPersistSession(t, store, fresh, matrixProxy)
	second.attachOnInit(context.Background(), rootsSilent())
	after := observeRouting(second, callers)

	if !reflect.DeepEqual(before, after) {
		t.Errorf("a connection rebuilt from the rows alone routes differently:\n live    %+v\n rebuilt %+v", before, after)
	}
	// Memory is a cache of the rows: what the live connection held must be
	// exactly what the rows rebuild.
	for _, id := range callers {
		if got := second.logicalAgents.ChoseRoot(id); got != liveChose[id] {
			t.Errorf("%q chose a root: live cache %v, rebuilt from rows %v", id, liveChose[id], got)
		}
	}
	if after.calls["conv-b"].ws != ws[1] || after.calls["conv-a"].ws != ws[2] {
		t.Errorf("rebuilt routing lost an agent's own choice: %+v", after.calls)
	}
}

// TestARestoredAgentRowNamingHomeNeedsItsSessionStart: an agent's row is
// validated as the connection's is before it attaches. A kept row is copied
// from the connection's root, never named by the agent, so a home directory in
// one is not restored (issue #306's containment guard); the same row naming a
// project is the positive control.
func TestARestoredAgentRowNamingHomeNeedsItsSessionStart(t *testing.T) {
	for _, tc := range []struct {
		name     string
		home     bool
		restored bool
	}{{"a project", false, true}, {"the home directory", true, false}} {
		t.Run(tc.name, func(t *testing.T) {
			store, ss := newOriginStore(t)
			ws := gitRoots(t, 2)
			kept := ws[1]
			if tc.home {
				t.Setenv("HOME", kept)
			}
			first := newPersistSession(t, store, ss, matrixProxy)
			pinConnAs(t, first, "conv-a", ws[0])
			first.close()
			if err := ss.UpsertPinForAgent(matrixProxy, "conv-b", kept, "", sessionstate.PinSourceKept); err != nil {
				t.Fatal(err)
			}
			s := newPersistSession(t, store, ss, matrixProxy)
			s.attachOnInit(context.Background(), rootsSilent())
			s.recordLogicalAgentCall("conv-b")
			got := s.workspaceFor(ctxOf("conv-b"))
			if tc.restored && got != kept {
				t.Errorf("conv-b resolves to %q, want its kept row %q restored", got, kept)
			}
			if !tc.restored && got == kept {
				t.Errorf("conv-b's kept row restored the home directory %q, which no session_start of its named", got)
			}
		})
	}
}

// TestARepinWhoseRowCannotBeWrittenIsRefused: a live change the rows do not
// hold would come back after a restart as something else, so it is refused and
// memory is left as it was. The connection's move and an agent's own move are
// both written before they are applied.
func TestARepinWhoseRowCannotBeWrittenIsRefused(t *testing.T) {
	t.Run("the connection", func(t *testing.T) {
		store, ss := newOriginStore(t)
		ws := gitRoots(t, 2)
		s := newPersistSession(t, store, ss, matrixProxy)
		if _, err := s.repinWorkspace(context.Background(), ws[0], "", false, false); err != nil {
			t.Fatal(err)
		}
		ss.Close() // every write from here fails
		if _, err := s.repinWorkspace(context.Background(), ws[1], "", true, false); err == nil || !strings.Contains(err.Error(), "could not record the new workspace") {
			t.Errorf("the connection moved with its row unwritten: err = %v", err)
		}
		if got := s.workspace(); got != ws[0] {
			t.Errorf("the connection pin is %q after a refused move, want %q", got, ws[0])
		}
	})
	t.Run("an agent", func(t *testing.T) {
		store, ss := newOriginStore(t)
		ws := gitRoots(t, 3)
		s := newPersistSession(t, store, ss, matrixProxy)
		pinConnAs(t, s, "conv-a", ws[0])
		s.recordLogicalAgentAttach("conv-b")
		if _, err := s.repinWorkspace(ctxOf("conv-b"), ws[1], "", false, false); err != nil {
			t.Fatal(err)
		}
		ss.Close()
		if _, err := s.repinWorkspace(ctxOf("conv-b"), ws[2], "", true, false); err == nil || !strings.Contains(err.Error(), "could not record the new workspace") {
			t.Errorf("conv-b moved with its row unwritten: err = %v", err)
		}
		if got := s.workspaceFor(ctxOf("conv-b")); got != ws[1] {
			t.Errorf("conv-b resolves to %q after a refused move, want %q", got, ws[1])
		}
	})
}

// TestAFailedRoutingWriteNeverLeavesMemoryAhead covers the write points that
// only loosen routing: a declaration admits an identity's writes and clearing a
// refused declaration lets an agent resolve again, so neither is applied in
// memory when its row cannot be written. A routing state that cannot be read at
// all applies the stricter, multiplexed rules.
func TestAFailedRoutingWriteNeverLeavesMemoryAhead(t *testing.T) {
	t.Run("a declaration", func(t *testing.T) {
		store, ss := newOriginStore(t)
		s := newPersistSession(t, store, ss, matrixProxy)
		ss.Close()
		s.declareLogicalAgent("conv-x")
		s.logicalAgents.Record("conv-a")
		s.logicalAgents.Record("conv-b") // shared, so only a declared identity is admitted
		if s.logicalAgents.Refusal("conv-x") != identity.RefusalUndeclared {
			t.Error("conv-x was declared in memory with no row recording it")
		}
	})
	t.Run("clearing a refused declaration", func(t *testing.T) {
		store, ss := newOriginStore(t)
		s := newPersistSession(t, store, ss, matrixProxy)
		s.markDeclarationRefused("conv-x", "/requested", "/sitting-on")
		if _, ok := s.pendingDecl.For("conv-x"); !ok {
			t.Fatal("precondition: the refusal should be recorded")
		}
		ss.Close()
		s.clearDeclarationRefused("conv-x")
		if _, ok := s.pendingDecl.For("conv-x"); !ok {
			t.Error("the refusal was cleared in memory while its row still holds it")
		}
	})
	t.Run("who chose the connection pin", func(t *testing.T) {
		store, ss := newOriginStore(t)
		s := newPersistSession(t, store, ss, matrixProxy)
		s.attachWorkspace(context.Background(), "file://"+gitRoots(t, 1)[0])
		ss.Close()
		s.mutate(func(v *sessionView) { s.setPinChooserLocked(v, "conv-x") })
		if got := s.view().pinChooser; got == "conv-x" {
			t.Error("the cache names conv-x as the pin's chooser though no row records it")
		}
	})
	t.Run("an unreadable routing state", func(t *testing.T) {
		store, ss := newOriginStore(t)
		s := newPersistSession(t, store, ss, matrixProxy)
		ss.Close()
		s.restoreRoutingState(matrixProxy)
		if !s.logicalAgents.Multiplexed() {
			t.Error("a connection whose routing state could not be read kept the one-conversation rules")
		}
	})
}
