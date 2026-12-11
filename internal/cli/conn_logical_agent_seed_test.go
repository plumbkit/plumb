package cli

import (
	"context"
	"testing"
	"time"

	"github.com/plumbkit/plumb/internal/sessionstate"
)

// logicalAgentState.seen used to live only in memory, so a daemon restart made a
// shared connection read as UNSHARED until two identities happened to re-declare,
// and the anonymous-write gate was open in between. It is now rebuilt from the
// connection's rows (restoreRoutingState) before any call arrives, and a restart
// leaves the gate exactly as the live connection had it: no looser, no tighter.

// Two identities committed under the proxy session arm the gate from the first
// call after the reconnect; newPersistSession fires onProxySession, exactly as
// handleInitialize does.
func TestRestoreArmsTheGateBeforeAnyAgentRedeclares(t *testing.T) {
	store, ss := newOriginStore(t)
	const proxyID = "proxy-restart-arming"
	for _, id := range []string{"coordinator", "subagent"} {
		if err := ss.RecordLogicalAgent(proxyID, id); err != nil {
			t.Fatalf("record %s: %v", id, err)
		}
	}
	if err := ss.RecordDeclaredLinkage(proxyID, "coordinator"); err != nil {
		t.Fatalf("persist coordinator declaration: %v", err)
	}

	s := newPersistSession(t, store, ss, proxyID)

	if err := s.refuseSharedStateChange(context.Background(), "write_file", ""); err == nil {
		t.Error("a reconnecting shared connection admitted an anonymous write before any agent re-declared")
	}
	if err := s.refuseSharedStateChange(context.Background(), "write_file", "coordinator"); err != nil {
		t.Errorf("a declared identity's write must still be admitted: %v", err)
	}
	if err := s.refuseSharedStateChange(context.Background(), "read_file", ""); err != nil {
		t.Errorf("a read must never be refused: %v", err)
	}
}

// The control: one committed identity is not a shared connection, so a
// single-agent client keeps its anonymous writes across a restart.
func TestReconnectWithOneAgentStillAdmitsAnonymousWrites(t *testing.T) {
	store, ss := newOriginStore(t)
	const proxyID = "proxy-restart-single"
	ws := freshTempDir(t)
	if err := ss.UpsertPinForAgent(proxyID, "only", ws, "go", sessionstate.PinSourceSessionStart); err != nil {
		t.Fatalf("persist pin: %v", err)
	}

	s := newPersistSession(t, store, ss, proxyID)

	if got := s.logicalAgents.count(); got != 1 {
		t.Fatalf("restored %d identities, want the one agent with a pin row", got)
	}
	if err := s.refuseSharedStateChange(context.Background(), "write_file", ""); err != nil {
		t.Errorf("a single-agent connection must still admit its own anonymous write: %v", err)
	}
}

// Every way an agent is recorded counts: an identity row (a subagent that only
// ever stamped its calls) and a pin row (a pre-v8 database, or an agent whose
// identity write was lost). Reading one source alone under-counts, which for a
// gate that fails closed means failing open.
func TestRestoreCountsEveryRecordedAgent(t *testing.T) {
	store, ss := newOriginStore(t)
	const proxyID = "proxy-restart-mixed-declaration"
	ws := freshTempDir(t)
	if err := ss.UpsertPinForAgent(proxyID, "coordinator", ws, "go", sessionstate.PinSourceSessionStart); err != nil {
		t.Fatalf("persist coordinator pin: %v", err)
	}
	if err := ss.RecordLogicalAgent(proxyID, "subagent"); err != nil {
		t.Fatalf("record subagent identity: %v", err)
	}

	s := newPersistSession(t, store, ss, proxyID)

	if err := s.refuseSharedStateChange(context.Background(), "write_file", ""); err == nil {
		t.Error("a connection whose agents were recorded by different channels came back disarmed")
	}
}

// End to end through the LIVE path: the identities are committed on a real
// connection, which must write them itself, and the restart must come back armed.
// Without this a persistLogicalAgent that was never wired in would still pass the
// tests above, which write the rows by hand.
func TestDeclarationsMadeOnALiveConnectionSurviveTheRestart(t *testing.T) {
	store, ss := newOriginStore(t)
	const proxyID = "proxy-live-declarations"

	before := newPersistSession(t, store, ss, proxyID)
	before.recordLogicalAgentCall("coordinator")
	before.recordLogicalAgentCall("subagent")
	if err := before.refuseSharedStateChange(context.Background(), "write_file", ""); err == nil {
		t.Fatal("precondition: the live connection should already be refusing anonymous writes")
	}
	before.close()

	after := newPersistSession(t, store, ss, proxyID)

	if err := after.refuseSharedStateChange(context.Background(), "write_file", ""); err == nil {
		t.Error("the reconnecting connection came back disarmed; identities committed on the live connection were not recorded")
	}
}

// A row's age decides nothing. The gate used to arm only on identities declared
// within six hours, so two conversations that had shared the serve read as one
// after a restart once either had been idle that long, and the restart relaxed
// a gate the live connection held. Both the restarted and the live connection
// are measured on the same identities, so the two cannot describe different
// worlds.
func TestRestartArmsTheGateExactlyAsTheLiveConnectionDid(t *testing.T) {
	store, ss := newOriginStore(t)
	const proxyID = "proxy-aged-identities"

	live := newPersistSession(t, store, ss, proxyID)
	live.recordLogicalAgentCall("conv-1")
	live.recordLogicalAgentCall("conv-2")
	liveRefused := live.refuseSharedStateChange(context.Background(), "write_file", "") != nil
	live.close()
	if err := ss.BackdateLogicalAgents(proxyID, time.Now().Add(-30*24*time.Hour)); err != nil {
		t.Fatalf("backdate: %v", err)
	}

	restarted := newPersistSession(t, store, ss, proxyID)
	restartRefused := restarted.refuseSharedStateChange(context.Background(), "write_file", "") != nil

	if !liveRefused {
		t.Fatal("control: the live connection with two identities must refuse an anonymous write")
	}
	if restartRefused != liveRefused {
		t.Errorf("after a restart the gate refuses = %v; the live connection refused = %v", restartRefused, liveRefused)
	}
}

// The restore only ADDS: a connection that has already observed more than its
// rows say keeps what it observed, and blank ids are never a second identity.
func TestRestoreRowsCannotUnseeOrInventAnIdentity(t *testing.T) {
	var l logicalAgentState
	l.recordCall("a")
	l.recordCall("b")
	l.restoreRows(sessionstate.RoutingState{Agents: map[string]sessionstate.AgentRouting{"a": {Committed: true}}})
	if got := l.count(); got != 2 {
		t.Errorf("restoring a narrower view left %d identities, want 2: seen must only grow", got)
	}

	var one logicalAgentState
	one.recordCall("a")
	one.restoreRows(sessionstate.RoutingState{Agents: map[string]sessionstate.AgentRouting{
		"":   {Committed: true},
		"  ": {Committed: true},
	}})
	if got := one.count(); got != 1 {
		t.Errorf("blank rows were restored as identities: %d, want 1", got)
	}
	if one.refuse("") {
		t.Error("restoring nothing real armed the gate")
	}

	// A row without the committed flag (an older binary wrote it, or it carries
	// only a roster name) is still an agent the connection saw.
	one.restoreRows(sessionstate.RoutingState{Agents: map[string]sessionstate.AgentRouting{"r": {}}})
	if got := one.count(); got != 2 {
		t.Errorf("a recorded agent without the committed flag was not restored: %d identities, want 2", got)
	}
}
