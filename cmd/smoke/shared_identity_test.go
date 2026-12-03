//go:build integration

package smoke_test

// shared_identity_test.go — PLAN-563 item 5: the shared-client identity check.
//
// identity_recovery_test.go proves a serve that holds ONE agent comes back as
// itself after a daemon restart. A shared client is the other shape: Claude
// Code runs a conversation and its subagents over one `plumb serve`, and the
// identity hook stamps every call with the calling agent's id in the
// argument-carried key (mcp.ArgLogicalAgentKey). Each stamped agent is a roster
// session of its own, with its own name and its own mail. This test keeps one
// shared serve alive across a daemon restart and asserts, over the wire, that
// the conversation comes back under the same name, that the note a peer left
// for it before the restart is still delivered to it, and that its subagent on
// the same connection is not handed that note.

import (
	"context"
	"strings"
	"testing"
	"time"
)

// argLogicalAgent is mcp.ArgLogicalAgentKey, spelled literally: the smoke tests
// speak the wire, not the package.
const argLogicalAgent = "dev.plumbkit/logical-agent"

func stamped(agent string, args map[string]any) map[string]any {
	out := map[string]any{argLogicalAgent: agent}
	for k, v := range args {
		out[k] = v
	}
	return out
}

func TestSmoke_SharedClientIdentityAndMailSurviveARestart(t *testing.T) {
	plumbBin := buildPlumb(t)
	fixture := makeFixture(t)
	tmpHome := mkTmpHome(t)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	shared := newMCPClient(t, ctx, plumbBin, tmpHome, fixture)
	shared.initialize(t, fixture)

	const conv, sub = "smoke-conv-563", "smoke-conv-563/sub-1"
	parent := parseSelfIdentity(shared.call(t, "session_start",
		stamped(conv, map[string]any{"workspace": fixture, "session_id": conv}), sessionStartTimeout))
	child := parseSelfIdentity(shared.call(t, "session_start",
		stamped(sub, map[string]any{"session_id": sub, "detail": "brief"}), toolTimeout))
	if parent.name == "" || child.name == "" || parent.name == child.name {
		t.Fatalf("the shared connection did not give each stamped agent a name of its own: parent %+v, child %+v", parent, child)
	}

	peer := newMCPClient(t, ctx, plumbBin, tmpHome, fixture)
	peer.initialize(t, fixture)
	peer.call(t, "session_start", map[string]any{"workspace": fixture, "session_id": "smoke-peer-563"}, sessionStartTimeout)
	// Positive control: with no restart, a note to the parent's name reaches the
	// parent's stamped check_messages. Without it a lost note below could be this
	// test addressing mail wrongly rather than a restart losing it.
	const control = "control-note-563"
	t.Log(peer.call(t, "leave_note", map[string]any{"to": parent.name, "body": control}, toolTimeout))
	if inbox := shared.call(t, "check_messages", stamped(conv, map[string]any{}), toolTimeout); !strings.Contains(inbox, control) {
		t.Fatalf("control: a note to %s was not delivered to its stamped check_messages before any restart:\n%s", parent.name, inbox)
	}
	const body = "note-for-the-parent-563"
	t.Log(peer.call(t, "leave_note", map[string]any{"to": parent.name, "body": body}, toolTimeout))

	pid := waitForPID(t, tmpHome, 15*time.Second)
	stopDaemon(t, tmpHome)

	// The parent's first call after the restart is a stamped bare session_start,
	// as the identity hook would send it: no workspace, nothing re-linking. It
	// asks for a mail PREVIEW: a plain session_start hands waiting mail over in
	// its own packet, and this test reads delivery through check_messages.
	var packet string
	deadline := time.Now().Add(60 * time.Second)
	for {
		txt, ok := shared.callAllowError("session_start", stamped(conv, map[string]any{"mail": "preview"}), toolTimeout)
		if ok {
			packet = txt
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the shared serve did not recover: a stamped session_start still fails after the restart")
		}
		time.Sleep(500 * time.Millisecond)
	}
	if newPID := waitForNewPID(t, tmpHome, pid, 20*time.Second); newPID == pid {
		t.Fatalf("the daemon pid did not change (%s); nothing was restarted, so this proves nothing", pid)
	}
	if got := parseSelfIdentity(packet); got.name != parent.name || got.id != parent.id {
		t.Fatalf("after the restart the parent came back as %+v, want %+v; a note addressed to its "+
			"name before the restart is orphaned", got, parent)
	}

	// The child is asked first: if mail were the connection's rather than the
	// agent's, this is where the parent's note would leak.
	if inbox := shared.call(t, "check_messages", stamped(sub, map[string]any{}), toolTimeout); strings.Contains(inbox, body) {
		t.Fatalf("the subagent on the shared connection was handed its parent's note:\n%s", inbox)
	}
	inbox := shared.call(t, "check_messages", stamped(conv, map[string]any{}), toolTimeout)
	if !strings.Contains(inbox, body) {
		t.Fatalf("the parent's note did not survive the restart; check_messages after recovery:\n%s", inbox)
	}
	assertNoCredentialLeak(t, "post-restart session_start", packet)
}
