package cli

// conn_rename_session_owner_test.go — rename_session renames the connection's
// own session, and only the agent the connection belongs to may ask. The
// integration suite pins the same guarantee against a hand-built connection;
// this one goes through registerAllTools and the server, so it also catches a
// rename_session wired to the unguarded renameSession.

import "testing"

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
