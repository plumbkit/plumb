package cli

// conn_routing_restart_edges_test.go — restarts the matrix in
// conn_routing_restart_test.go does not reach: a state database that is out of
// reach, rows an older binary wrote, a serve whose rows were reclaimed, a
// relaunched serve, and restarts in a row. Most came from the independent review
// of the change that made routing durable.

import (
	"context"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/plumbkit/plumb/internal/sessionstate"
)

const edgeProxy = "proxy-routing-edges"

// restartOn brings back the connection of s0's proxy session on ss (nil: the
// daemon could not open its state database), with replay as the pin the serve
// replays in its initialize _meta.
func restartOn(t *testing.T, s0 *connSession, ss *sessionstate.Store, replay string) *connSession {
	t.Helper()
	s := newConnSession(context.Background(), detectTestPool(), nil, s0.store, nil, ss, newSharedBudgets())
	t.Cleanup(s.close)
	s.onProxySession(edgeProxy)
	if replay != "" {
		s.mutate(func(v *sessionView) { v.replayedPin = replay })
	}
	s.attachOnInit(context.Background(), rootsSilent())
	return s
}

// twoConversations leaves the rows of a connection conv-a pinned and conv-b
// shared, having chosen a project of its own.
func twoConversations(t *testing.T) (*connSession, *sessionstate.Store, []string) {
	t.Helper()
	store, ss := newOriginStore(t)
	ws := gitRoots(t, 2)
	first := newPersistSession(t, store, ss, edgeProxy)
	pinConnAs(t, first, "conv-a", ws[0])
	first.recordLogicalAgentAttach("conv-b")
	if _, err := first.repinWorkspace(ctxOf("conv-b"), ws[1], "", false, false); err != nil {
		t.Fatal(err)
	}
	first.close()
	return first, ss, ws
}

// A daemon that could not open its state database runs with none. Persistence is
// still configured, so the serve's replay is all that comes back, with nothing to
// say who chose it: the connection is under the shared-connection rules, and
// conv-b, calling first, does not take conv-a's project.
func TestAStateDatabaseThatCannotOpenAppliesTheSharedRules(t *testing.T) {
	first, _, ws := twoConversations(t)
	second := restartOn(t, first, nil, ws[0])
	got := observeRouting(second, []string{"conv-b", "conv-a"})
	if got.calls["conv-b"].ws == ws[0] {
		t.Errorf("with no state database conv-b resolves against %s, conv-a's project: %+v", ws[0], got)
	}
}

// The control: the database opened but cannot be read.
func TestAStateDatabaseThatCannotBeReadAppliesTheSharedRules(t *testing.T) {
	first, ss, ws := twoConversations(t)
	ss.Close()
	second := restartOn(t, first, ss, ws[0])
	got := observeRouting(second, []string{"conv-b", "conv-a"})
	for _, id := range []string{"conv-b", "conv-a"} {
		if c := got.calls[id]; c.ws != "" {
			t.Errorf("%s resolves %q with an unreadable store", id, c.ws)
		}
	}
}

// A serve whose rows were reclaimed comes back on a multiplexing client: the
// replay is no conversation's.
func TestAReclaimedServeOnAMultiplexedClientRoutesNoConversationToTheReplay(t *testing.T) {
	first, ss, ws := twoConversations(t)
	if err := ss.BackdateSession(edgeProxy, time.Now().Add(-48*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if err := ss.Prune(time.Now().Add(-24 * time.Hour)); err != nil {
		t.Fatal(err)
	}
	s := newConnSession(context.Background(), detectTestPool(), nil, first.store, nil, ss, newSharedBudgets())
	t.Cleanup(s.close)
	s.onMultiplexedHint("true")
	s.onProxySession(edgeProxy)
	s.mutate(func(v *sessionView) { v.replayedPin = ws[0] })
	s.attachOnInit(context.Background(), rootsSilent())
	got := observeRouting(s, []string{"conv-b", "conv-a"})
	for _, id := range []string{"conv-b", "conv-a"} {
		if c := got.calls[id]; c.ws != "" {
			t.Errorf("%s resolves %q", id, c.ws)
		}
	}
}

// A relaunched serve has a new proxy session, and inherits nothing.
func TestARelaunchedServeInheritsNoRouting(t *testing.T) {
	first, ss, _ := twoConversations(t)
	second := newPersistSession(t, first.store, ss, "proxy-routing-relaunched")
	second.attachOnInit(context.Background(), rootsSilent())
	got := observeRouting(second, []string{"conv-b", "conv-a", ""})
	for id, c := range got.calls {
		if c.ws != "" {
			t.Errorf("%q resolves %q on a relaunched serve", id, c.ws)
		}
	}
	if got.conn != "" {
		t.Errorf("relaunched serve attached %q", got.conn)
	}
}

// Restarts in a row, the middle one before any call, route as one does.
func TestRoutingSurvivesRestartsInARow(t *testing.T) {
	for _, f := range routingFacts() {
		if f.replay != nil {
			continue
		}
		t.Run(f.name, func(t *testing.T) {
			store, ss := newOriginStore(t)
			ws := gitRoots(t, 3)
			first := newPersistSession(t, store, ss, matrixProxy)
			f.setup(t, first, ws)
			before := observeRouting(first, f.callers)
			first.close()
			second := newPersistSession(t, store, ss, matrixProxy)
			second.attachOnInit(context.Background(), rootsSilent())
			second.close()
			third := newPersistSession(t, store, ss, matrixProxy)
			third.attachOnInit(context.Background(), rootsSilent())
			mid := observeRouting(third, f.callers)
			third.close()
			fourth := newPersistSession(t, store, ss, matrixProxy)
			fourth.attachOnInit(context.Background(), rootsSilent())
			after := observeRouting(fourth, f.callers)
			if !reflect.DeepEqual(before, mid) || !reflect.DeepEqual(before, after) {
				t.Errorf("routing drifted:\n before %+v\n    mid %+v\n  after %+v", before, mid, after)
			}
		})
	}
}

// Single-conversation clients come back as they were.
func TestSingleConversationClientsComeBackAsTheyWere(t *testing.T) {
	t.Run("hooked CLI on its roots", func(t *testing.T) {
		store, ss := newOriginStore(t)
		ws := gitRoots(t, 1)
		first := newPersistSession(t, store, ss, edgeProxy)
		first.attachWorkspace(context.Background(), "file://"+ws[0])
		before := observeRouting(first, []string{"conv-a", "conv-a/sub"})
		first.close()
		after := observeRouting(restartOn(t, first, ss, ""), []string{"conv-a", "conv-a/sub"})
		if !reflect.DeepEqual(before.calls, after.calls) || before.conn != after.conn || after.calls["conv-a"].ws != ws[0] || after.calls["conv-a"].writeRefused {
			t.Errorf("before %+v\n after %+v", before, after)
		}
	})
	t.Run("anonymous client with an explicit pin", func(t *testing.T) {
		store, ss := newOriginStore(t)
		ws := gitRoots(t, 1)
		first := newPersistSession(t, store, ss, edgeProxy)
		if _, err := first.repinWorkspace(context.Background(), ws[0], "", false, false); err != nil {
			t.Fatal(err)
		}
		before := observeRouting(first, []string{""})
		first.close()
		after := observeRouting(restartOn(t, first, ss, ws[0]), []string{""})
		if !reflect.DeepEqual(before, after) || after.calls[""].ws != ws[0] || after.calls[""].writeRefused {
			t.Errorf("before %+v\n after %+v", before, after)
		}
	})
}

// An identity an older binary recorded on this database has no committed flag
// (the migration that sets it does not run again). It is still an identity the
// connection saw: a connection two conversations used comes back shared.
func TestAnIdentityAnOlderBinaryRecordedIsCountedAfterARestart(t *testing.T) {
	store, ss := newOriginStore(t)
	ws := gitRoots(t, 1)
	first := newPersistSession(t, store, ss, edgeProxy)
	pinConnAs(t, first, "conv-a", ws[0])
	first.close()
	deleteRows(t, fmt.Sprintf(`INSERT INTO logical_agent (proxy_session_id, logical_agent_id, updated_at) VALUES ('%s','conv-b',%d)`, edgeProxy, time.Now().UnixMilli()))
	second := restartOn(t, first, ss, "")
	if n := second.logicalAgents.count(); n != 2 {
		t.Errorf("identities restored = %d, want 2 (conv-a and conv-b)", n)
	}
	got := observeRouting(second, []string{""})
	if c := got.calls[""]; !c.writeRefused || c.ws != "" {
		t.Errorf("an anonymous call on a connection two conversations used = %+v, want refused and resolving nowhere", c)
	}
}

// The connection's pin and who chose it are written in one statement. Here the
// row of an anonymous move is written the way a move without its chooser would
// be, and the daemon stops: the moved pin is not one nobody chose, so the one
// conversation on the connection does not adopt it.
func TestAMovedPinWithoutItsChooserIsNotAdoptedAfterARestart(t *testing.T) {
	store, ss := newOriginStore(t)
	ws := gitRoots(t, 2)
	first := newPersistSession(t, store, ss, edgeProxy)
	if _, err := first.repinWorkspace(context.Background(), ws[0], "", false, false); err != nil { // an anonymous caller chooses
		t.Fatal(err)
	}
	first.recordLogicalAgentCall("conv-a")
	if got := first.workspaceFor(ctxOf("conv-a")); got != "" {
		t.Fatalf("precondition: live conv-a resolves %q on an anonymously chosen pin, want nothing", got)
	}
	if err := ss.UpsertConnectionPin(edgeProxy, sessionstate.PinRow{Workspace: ws[1], Source: sessionstate.PinSourceSessionStart}); err != nil {
		t.Fatal(err)
	}
	first.close()
	got := observeRouting(restartOn(t, first, ss, ""), []string{"conv-a"})
	if got.calls["conv-a"].ws == ws[1] {
		t.Errorf("conv-a resolves against %s, which an anonymous caller chose: %+v", ws[1], got)
	}
}

// A live move records its chooser with the pin: there is no write in between
// for a stop to fall into.
func TestALiveMoveRecordsItsChooserWithThePin(t *testing.T) {
	for _, tc := range []struct {
		name string
		ctx  context.Context
		want string
	}{
		{"by a conversation", ctxOf("conv-b"), "conv-b"},
		{"by an anonymous caller", context.Background(), sessionstate.PinChooserAnonymous},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store, ss := newOriginStore(t)
			ws := gitRoots(t, 2)
			s := newPersistSession(t, store, ss, edgeProxy)
			if _, err := s.repinWorkspace(ctxOf("conv-a"), ws[0], "", false, false); err != nil {
				t.Fatal(err)
			}
			s.mutate(func(v *sessionView) {
				if err := s.recordLiveMoveLocked(tc.ctx, v, ws[1], "", sessionstate.PinSourceSessionStart, pinTriggerLive); err != nil {
					t.Fatal(err)
				}
			})
			st, err := ss.LoadRoutingState(edgeProxy)
			if err != nil {
				t.Fatal(err)
			}
			if p := st.ConnectionPin; p == nil || p.Workspace != ws[1] || p.ChosenBy != tc.want {
				t.Errorf("the move's row = %+v, want %s chosen by %q in the same write", p, ws[1], tc.want)
			}
		})
	}
}

// An older binary moves the pin without knowing who chose it, and leaves the
// previous root's chooser in the row. That chooser belongs to the root it was
// recorded for, so conv-a, which chose the old root, is not routed onto the new
// one.
func TestAChooserAnOlderBinaryLeftBehindDoesNotFollowThePin(t *testing.T) {
	store, ss := newOriginStore(t)
	ws := gitRoots(t, 2)
	first := newPersistSession(t, store, ss, edgeProxy)
	pinConnAs(t, first, "conv-a", ws[0])
	first.close()
	// The older binary's statement in effect: it sets workspace, language,
	// source and updated_at, and knows no other column.
	deleteRows(t, fmt.Sprintf(`UPDATE pinned_workspace SET workspace='%s', source='session_start', updated_at=%d WHERE proxy_session_id='%s' AND logical_agent_id=''`,
		ws[1], time.Now().UnixMilli(), edgeProxy))
	got := observeRouting(restartOn(t, first, ss, ""), []string{"conv-a"})
	if got.conn != ws[1] {
		t.Fatalf("precondition: connection restored %q, want the moved pin %q", got.conn, ws[1])
	}
	if got.calls["conv-a"].ws == ws[1] {
		t.Errorf("conv-a resolves against %s, a pin it never chose (chooser cached as %q); it chose %s", ws[1], got.chooser, ws[0])
	}
}

// A serve whose rows were reclaimed comes back with its replay and nothing else.
// The replay says the pin was chosen, not by whom, so it is no conversation's,
// and conv-b, calling first, does not take conv-a's project.
func TestAReclaimedServesReplayIsNoConversationsPin(t *testing.T) {
	first, ss, ws := twoConversations(t)
	if err := ss.BackdateSession(edgeProxy, time.Now().Add(-48*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if err := ss.Prune(time.Now().Add(-24 * time.Hour)); err != nil {
		t.Fatal(err)
	}
	got := observeRouting(restartOn(t, first, ss, ws[0]), []string{"conv-b", "conv-a"})
	if got.calls["conv-b"].ws == ws[0] {
		t.Errorf("conv-b resolves against %s, conv-a's project, on the strength of the serve's replay alone: %+v", ws[0], got)
	}
}

// An anonymous session_start names the root the client's roots already pinned:
// the promotion. Its pin write is the record of who chose the pin, so a daemon
// that stops right after it (before any further write) comes back with the pin
// chosen by an anonymous caller, and the lone conversation does not adopt it.
func TestASameRootPromotionIsNotAdoptedIfTheDaemonStopsAfterItsPinWrite(t *testing.T) {
	store, ss := newOriginStore(t)
	ws := gitRoots(t, 1)
	first := newPersistSession(t, store, ss, edgeProxy)
	first.attachWorkspace(context.Background(), "file://"+ws[0])
	v := first.view()
	if err := first.persistPin(context.Background(), v.proxySessionID, ws[0], v.acquiredLanguage, v.session.PersistState, sessionstate.PinSourceSessionStart, pinTriggerLive); err != nil {
		t.Fatal(err)
	}
	first.close() // the daemon stops before the chooser is written again
	second := restartOn(t, first, ss, "")
	second.recordLogicalAgentCall("conv-a")
	got := observeRouting(second, []string{"conv-a"})
	if got.calls["conv-a"].ws == ws[0] {
		t.Errorf("conv-a adopted a pin an anonymous caller declared: %+v", got)
	}
}

// The unpinned refusal names another conversation only when one is recorded as
// choosing the pin. After a serve's rows were reclaimed, or with no state
// database, the caller may be alone on the connection, and saying another
// conversation pinned it would send it looking for a peer that is not there.
func TestTheUnpinnedRefusalNamesAnotherConversationOnlyWhenOneChoseThePin(t *testing.T) {
	const other = "Another conversation shares this plumb serve"
	t.Run("another conversation chose the pin", func(t *testing.T) {
		store, ss := newOriginStore(t)
		ws := gitRoots(t, 1)
		s := newPersistSession(t, store, ss, edgeProxy)
		pinConnAs(t, s, "conv-a", ws[0])
		s.recordLogicalAgentCall("conv-b")
		err := s.unpinnedAgentErr(ctxOf("conv-b"))
		if err == nil || !strings.Contains(err.Error(), other) || !strings.Contains(err.Error(), "session_start") {
			t.Errorf("refusal = %v, want it to name the other conversation and the session_start remedy", err)
		}
	})
	t.Run("alone after the serve's rows were reclaimed", func(t *testing.T) {
		first, ss, ws := twoConversations(t)
		if err := ss.BackdateSession(edgeProxy, time.Now().Add(-48*time.Hour)); err != nil {
			t.Fatal(err)
		}
		if err := ss.Prune(time.Now().Add(-24 * time.Hour)); err != nil {
			t.Fatal(err)
		}
		s := restartOn(t, first, ss, ws[0])
		s.recordLogicalAgentCall("conv-a")
		err := s.unpinnedAgentErr(ctxOf("conv-a"))
		if err == nil {
			t.Fatal("precondition: conv-a should be refused as unpinned on a replay nobody is recorded as choosing")
		}
		if strings.Contains(err.Error(), other) || !strings.Contains(err.Error(), "session_start") {
			t.Errorf("refusal = %v, want the session_start remedy and no claim that another conversation is here", err)
		}
	})
}
