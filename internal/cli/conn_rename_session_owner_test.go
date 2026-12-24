package cli

// conn_rename_session_owner_test.go — rename_session renames the connection's
// own session, and only the agent the connection belongs to may ask; the same
// goes for the purpose tag session_start sets on it. The integration suite pins
// the rename guarantee against a hand-built connection; this one goes through
// registerAllTools and the server, so it also catches a rename_session wired to
// the unguarded renameSession, or a purpose wired to the unguarded setPurpose.

import (
	"strings"
	"testing"
)

func TestRenameSession_OnlyTheConnectionsOwnerRenamesItsSession(t *testing.T) {
	w := newIdentityWorld(t)
	root := identityRepo(t)
	conn := w.conn("")
	const owner, sub = "conv-1", "conv-1/agent-7"

	conn.start(owner, root, owner, nil)
	conn.start(sub, "", sub, nil) // the connection is now shared
	before := conn.s.sessionName()

	for _, tc := range []struct{ name, caller string }{
		{"a subagent", sub},
		{"an unstamped call", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, isErr := conn.call(tc.caller, "rename_session", map[string]any{"name": "usurper"})
			if !isErr {
				t.Errorf("a rename by %s on a shared connection was not refused: %s", tc.name, out)
			}
			if got := conn.s.sessionName(); got != before {
				t.Errorf("a rename by %s changed the connection's session from %q to %q", tc.name, before, got)
			}
		})
	}

	// Positive control: the refusals above are the owner check, not a
	// rename_session that cannot rename on this connection at all.
	if out, isErr := conn.call(owner, "rename_session", map[string]any{"name": "owner-renamed"}); isErr {
		t.Fatalf("control: the owner could not rename its own session: %s", out)
	}
	if got := conn.s.sessionName(); got != "owner-renamed" {
		t.Errorf("control: the owner's rename left the name %q", got)
	}
}

// The purpose tag labels the connection's one session, so another agent's
// session_start must not relabel the owner's: the tag is persisted to the
// session file and stamped on every stats row. The call itself still works, and
// says the tag was left off.
func TestSessionStartPurpose_OnlyTheConnectionsOwnerTagsItsSession(t *testing.T) {
	w := newIdentityWorld(t)
	root := identityRepo(t)
	conn := w.conn("")
	const owner, sub = "conv-1", "conv-1/agent-7"
	const note = "Purpose not recorded"

	ownerOut := conn.start(owner, root, owner, map[string]any{"purpose": "owner-task"})
	// Positive control: the owner's tag lands and is not announced as refused.
	if got := conn.s.sessionPurpose(); got != "owner-task" {
		t.Fatalf("control: the owner's purpose was %q, want owner-task", got)
	}
	if strings.Contains(ownerOut, note) {
		t.Errorf("control: the owner was told its purpose was not recorded:\n%s", ownerOut)
	}

	subOut := conn.start(sub, "", sub, map[string]any{"purpose": "sub-hijack"})
	if got := conn.s.sessionPurpose(); got != "owner-task" {
		t.Errorf("a subagent's session_start relabelled the connection's session %q, want owner-task", got)
	}
	if !strings.Contains(subOut, note) {
		t.Errorf("the subagent was not told its purpose was left off:\n%s", subOut)
	}
	if !strings.HasPrefix(subOut, "# Workspace: ") {
		t.Errorf("the declined purpose should not displace the packet's header:\n%s", subOut)
	}

	// A subagent that sets no purpose is told nothing.
	if out := conn.start(sub, "", sub, nil); strings.Contains(out, note) {
		t.Errorf("a call with no purpose was told one was not recorded:\n%s", out)
	}
}

// An unstamped call types its session_id, so who it is has two readings: who it
// arrived as (nobody) and who it says it is. The purpose is held to both.
//
// Judged on the first alone, an unstamped first contact that types a subagent's
// id passes: the subagent is not recorded until session_start has linked it, so
// the connection is not yet shared and the anonymous call is taken for its only
// agent. Judged on the second alone, an unstamped call that types the owner's id
// passes on a connection that is shared, though any agent could have typed it.
func TestSessionStartPurpose_AnUnstampedCallIsJudgedOnWhoItTypedAndWhoItCarried(t *testing.T) {
	const owner, sub = "conv-1", "conv-1/agent-7"
	const note = "Purpose not recorded"

	t.Run("first contact that types a subagent's id", func(t *testing.T) {
		w := newIdentityWorld(t)
		root := identityRepo(t)
		conn := w.conn("")
		conn.start(owner, root, owner, map[string]any{"purpose": "owner-task"})
		if conn.s.logicalAgents.SharedWith("") {
			t.Fatal("control: the connection is already shared, so this is not a first contact")
		}

		out, isErr := conn.call("", "session_start", map[string]any{"session_id": sub, "purpose": "sub-hijack"})
		if isErr {
			t.Fatalf("the call itself should still work: %s", out)
		}
		if got := conn.s.sessionPurpose(); got != "owner-task" {
			t.Errorf("an unstamped call that typed a subagent's id relabelled the session %q, want owner-task", got)
		}
		if !strings.Contains(out, note) {
			t.Errorf("the call was not told its purpose was left off:\n%s", out)
		}
	})

	t.Run("owner's id typed on a shared connection", func(t *testing.T) {
		w := newIdentityWorld(t)
		root := identityRepo(t)
		conn := w.conn("")
		conn.start(owner, root, owner, map[string]any{"purpose": "owner-task"})
		conn.start(sub, "", sub, nil) // the connection is now shared

		out, isErr := conn.call("", "session_start", map[string]any{"session_id": owner, "purpose": "typed-as-owner"})
		if isErr {
			t.Fatalf("the call itself should still work: %s", out)
		}
		if got := conn.s.sessionPurpose(); got != "owner-task" {
			t.Errorf("an unstamped call that typed the owner's id relabelled the session %q, want owner-task", got)
		}
		// It may be the owner, so the note must not say it is another agent.
		if !strings.Contains(out, note) || !strings.Contains(out, "no agent identity on a connection several agents share") {
			t.Errorf("the call was not told why its purpose was left off:\n%s", out)
		}

		// Control: the owner, stamped, tags its session on this same shared
		// connection, so the refusal above is the missing stamp.
		conn.start(owner, "", owner, map[string]any{"purpose": "owner-again"})
		if got := conn.s.sessionPurpose(); got != "owner-again" {
			t.Errorf("control: the stamped owner's purpose was %q, want owner-again", got)
		}
	})

	t.Run("owner's id typed on a connection nobody shares", func(t *testing.T) {
		w := newIdentityWorld(t)
		root := identityRepo(t)
		conn := w.conn("")

		// Control: with no stamp at all, an owner alone on its connection still
		// tags its session; the two readings agree and neither refuses.
		out, isErr := conn.call("", "session_start", map[string]any{"session_id": owner, "workspace": root, "purpose": "solo"})
		if isErr {
			t.Fatalf("the call itself should work: %s", out)
		}
		if got := conn.s.sessionPurpose(); got != "solo" {
			t.Errorf("control: an unstamped owner alone on its connection tagged %q, want solo", got)
		}
		if strings.Contains(out, note) {
			t.Errorf("control: the owner was told its purpose was not recorded:\n%s", out)
		}
	})
}
