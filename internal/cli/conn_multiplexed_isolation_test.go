package cli

// conn_multiplexed_isolation_test.go — three ways around the shared-connection
// isolation, each driven through the real registerAllTools + registerHooks
// wiring (conn_agent_identity_harness_test.go), and the controls that keep the
// legitimate uses working:
//
//   - a /clear in another Claude desktop conversation handed the connection, and
//     with it a pin someone else chose, to the conversation the /clear began;
//   - a caller with no identity on a shared connection learned the pinned root
//     from a refusal and read it by absolute path;
//   - on Claude desktop, with one identity seen, a chat with no identity was
//     oriented on, read and wrote a pin a conversation chose.

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/plumbkit/plumb/internal/session"
	"github.com/plumbkit/plumb/internal/sessionstate"
	"github.com/plumbkit/plumb/internal/testkit"
)

// desktopIdentityConn is a connection whose client is Claude desktop's connector, the
// client that runs every desktop conversation, chat and Code tab, over one serve.
func desktopIdentityConn(w *identityWorld) *identityConn {
	c := w.conn("proxy-desktop")
	c.s.onClientInfo(localAgentModeClientPrefix+"plumb", "1.0.0")
	return c
}

// seedSecret writes marker into ws/secret.txt.
func seedSecret(t *testing.T, ws, marker string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(ws, "secret.txt"), []byte(marker+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
}

// TestDesktopClearHandsNoConversationAnotherOnesPin: on Claude desktop a /clear
// marker can come from any of the conversations the connector serves, so it is no
// evidence that the conversation it begins is the connection's. The connection
// is not handed over, and the conversation the /clear began works on nothing
// until it names its project: not on a pin a chat chose, nor on one another
// conversation chose. Control: the conversation that chose its project still
// works in it.
func TestDesktopClearHandsNoConversationAnotherOnesPin(t *testing.T) {
	for _, tc := range []struct {
		name string
		pin  func(c *identityConn, wsA, wsC string) // leaves the connection pinned to the returned root
		on   func(wsA, wsC string) string
	}{
		{"a chat's pin", func(c *identityConn, wsA, wsC string) {
			if out, isErr := c.call("", "session_start", map[string]any{"workspace": wsC}); isErr {
				t.Fatalf("chat pin: %s", out)
			}
			c.start("conv-a", wsA, "conv-a", nil)
		}, func(_, wsC string) string { return wsC }},
		{"a conversation's pin", func(c *identityConn, wsA, _ string) {
			c.start("conv-a", wsA, "conv-a", map[string]any{"scope": "connection"})
		}, func(wsA, _ string) string { return wsA }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newIdentityWorld(t).withState()
			c := desktopIdentityConn(w)
			wsA, wsC := identityRepo(t), identityRepo(t)
			seedSecret(t, wsA, "ALPHA")
			seedSecret(t, wsC, "CHARLIE")
			tc.pin(c, wsA, wsC)
			pinned := tc.on(wsA, wsC)
			if got := c.s.workspace(); got != pinned {
				t.Fatalf("precondition: connection pin %q, want %q", got, pinned)
			}
			if out, _ := c.call("conv-a", "read_file", map[string]any{"file_path": "secret.txt"}); !strings.Contains(out, "ALPHA") {
				t.Fatalf("control: conv-a cannot read its own project: %.200s", out)
			}

			w.registry.clears.mark("conv-b2")
			out, isErr := c.call("conv-b2", "read_file", map[string]any{"file_path": "secret.txt"})
			if strings.Contains(out, "ALPHA") || strings.Contains(out, "CHARLIE") || !isErr {
				t.Errorf("conv-b2, begun by a /clear, read by a relative path in a project it never named (isError=%v): %.200s", isErr, out)
			}
			out, isErr = c.call("conv-b2", "write_file", map[string]any{"file_path": "b2.txt", "content": "x\n"})
			if testkit.FileExists(filepath.Join(wsA, "b2.txt")) || testkit.FileExists(filepath.Join(wsC, "b2.txt")) {
				t.Errorf("conv-b2's relative write landed in a project it never named (isError=%v): %.200s", isErr, out)
			}
			if got := c.s.externalID(); got != "conv-a" {
				t.Errorf("a /clear marker handed a desktop connection from conv-a to %q", got)
			}
			if out, _ := c.call("conv-a", "read_file", map[string]any{"file_path": "secret.txt"}); !strings.Contains(out, "ALPHA") {
				t.Errorf("control: after the /clear conv-a cannot read its own project: %.200s", out)
			}
		})
	}
}

// TestAnonymousCallerOnASharedConnectionCannotReachThePinByAbsolutePath: a call
// with no identity on a shared connection resolves against no workspace, so it
// must not be able to name one either. A refusal used to tell it the pinned root
// ("this connection is pinned to /…/A"), and an absolute path into that root was
// then judged by the connection's policy and admitted. Now every path-bearing
// call from it is refused with the remedy, naming no root. Controls: the
// conversation that chose the pin reads by absolute path, and an anonymous call
// before the connection is shared is judged as before.
func TestAnonymousCallerOnASharedConnectionCannotReachThePinByAbsolutePath(t *testing.T) {
	w := newIdentityWorld(t)
	c := w.conn("")
	wsA, wsB := identityRepo(t), identityRepo(t)
	seedSecret(t, wsA, "ALPHA")
	abs := filepath.Join(wsA, "secret.txt")
	c.start("conv-a", wsA, "conv-a", nil)
	if out, _ := c.call("", "read_file", map[string]any{"file_path": abs}); !strings.Contains(out, "ALPHA") {
		t.Fatalf("control: before the connection is shared an anonymous absolute read is judged by the pin: %.200s", out)
	}
	c.start("conv-b", wsB, "conv-b", nil)
	if !c.s.logicalAgents.SharedWith("") {
		t.Fatal("precondition: the connection should be shared")
	}

	for _, call := range []struct {
		tool string
		args map[string]any
	}{
		{"find_files", map[string]any{}},
		{"find_files", map[string]any{"path": wsA}},
		{"read_file", map[string]any{"file_path": abs}},
		{"search_in_files", map[string]any{"pattern": "ALPHA", "path": wsA}},
		{"write_file", map[string]any{"file_path": filepath.Join(wsA, "anon.txt"), "content": "x\n"}},
	} {
		out, isErr := c.call("", call.tool, call.args)
		if strings.Contains(out, "ALPHA") || strings.Contains(out, wsA) || strings.Contains(out, filepath.Base(wsA)) {
			t.Errorf("anonymous %s %v on a shared connection reached or named conv-a's project (isError=%v): %.300s", call.tool, call.args, isErr, out)
		}
		if !isErr {
			t.Errorf("anonymous %s %v on a shared connection was not refused: %.200s", call.tool, call.args, out)
		}
	}
	if testkit.FileExists(filepath.Join(wsA, "anon.txt")) {
		t.Error("an anonymous absolute write landed in conv-a's project")
	}
	if out, _ := c.call("conv-a", "read_file", map[string]any{"file_path": abs}); !strings.Contains(out, "ALPHA") {
		t.Errorf("control: conv-a cannot read its own project by absolute path: %.200s", out)
	}
}

// TestDesktopChatIsNotOrientedOnAConversationsPin: on Claude desktop every chat
// and Code tab shares the connection, so a pin a conversation chose (scope:
// "connection") is that conversation's even while it is the only identity seen,
// and a chat with no identity is shown, read and written none of it. Control: a
// chat that chose the pin itself still works in it while a Code-tab conversation
// works in its own project.
func TestDesktopChatIsNotOrientedOnAConversationsPin(t *testing.T) {
	t.Run("a conversation's pin", func(t *testing.T) {
		w := newIdentityWorld(t)
		c := desktopIdentityConn(w)
		wsA := identityRepo(t)
		seedSecret(t, wsA, "ALPHA")
		c.start("conv-a", wsA, "conv-a", map[string]any{"scope": "connection"})
		if got := c.s.workspace(); got != wsA {
			t.Fatalf("precondition: connection pin %q, want %q", got, wsA)
		}
		out, isErr := c.call("", "session_start", nil)
		if strings.Contains(out, wsA) || !isErr || !strings.Contains(out, "session_id") {
			t.Errorf("an anonymous desktop chat was oriented on the project conv-a chose, or not told the remedy (isError=%v): %.300s", isErr, out)
		}
		if out, _ = c.call("", "read_file", map[string]any{"file_path": "secret.txt"}); strings.Contains(out, "ALPHA") {
			t.Error("an anonymous desktop chat read conv-a's file by a relative path")
		}
		out, isErr = c.call("", "write_file", map[string]any{"file_path": "anon.txt", "content": "x\n"})
		if testkit.FileExists(filepath.Join(wsA, "anon.txt")) {
			t.Errorf("an anonymous desktop chat's relative write landed in conv-a's project (isError=%v): %.200s", isErr, out)
		}
		if out, _ = c.call("conv-a", "read_file", map[string]any{"file_path": "secret.txt"}); !strings.Contains(out, "ALPHA") {
			t.Errorf("control: conv-a cannot read its own project: %.200s", out)
		}
	})
	t.Run("control: a chat's own pin", func(t *testing.T) {
		w := newIdentityWorld(t)
		c := desktopIdentityConn(w)
		wsA, wsC := identityRepo(t), identityRepo(t)
		seedSecret(t, wsC, "CHARLIE")
		if out, isErr := c.call("", "session_start", map[string]any{"workspace": wsC}); isErr {
			t.Fatalf("chat pin: %s", out)
		}
		c.start("conv-a", wsA, "conv-a", nil)
		if out, isErr := c.call("", "session_start", nil); isErr || !strings.Contains(out, wsC) {
			t.Errorf("a desktop chat is not oriented on the pin it chose itself (isError=%v): %.300s", isErr, out)
		}
		if out, _ := c.call("", "read_file", map[string]any{"file_path": "secret.txt"}); !strings.Contains(out, "CHARLIE") {
			t.Errorf("a desktop chat cannot read the project it chose: %.200s", out)
		}
	})
}

// TestDesktopUnstampedSessionStartKeepsTheLinkage: on Claude desktop a
// session_start whose stamp did not arrive can come from any conversation, so
// the session_id it declares does not take the connection's linkage (and with
// it the linked conversation's mail and name) from the conversation that holds
// it. Control: on a client that runs one conversation per serve the unstamped
// relink still moves the linkage, as a /clear without the hook needs.
func TestDesktopUnstampedSessionStartKeepsTheLinkage(t *testing.T) {
	for _, desktop := range []bool{true, false} {
		w := newIdentityWorld(t)
		c := w.conn("")
		if desktop {
			c = desktopIdentityConn(w)
		}
		wsA, wsB := identityRepo(t), identityRepo(t)
		c.start("conv-a", wsA, "conv-a", nil)
		c.call("", "session_start", map[string]any{"session_id": "conv-x", "workspace": wsB})
		got := c.s.externalID()
		if desktop && got != "conv-a" {
			t.Errorf("desktop: an unstamped session_start moved the linkage from conv-a to %q", got)
		}
		if !desktop && got != "conv-x" {
			t.Errorf("control: on a one-conversation client the unstamped relink left the linkage at %q, want conv-x", got)
		}
	}
}

// TestFirstStampedSessionStartDecidesItsShardBeforeItLinks pins an ordering in
// session_start (tools/session_start.go execute): the caller's shard is created,
// and whether it starts on the connection's pin decided, BEFORE the call links
// the connection to the caller's conversation. Linked first, a conversation
// whose first session_start names its own project would already count as the
// connection's, inherit a pin a chat chose, and be refused its own project by
// the sticky guard. Then, when the link lands, seedShardOnLink gives a shard on
// the connection's own root the connection's reads; it gives none to a shard on
// another root.
func TestFirstStampedSessionStartDecidesItsShardBeforeItLinks(t *testing.T) {
	t.Run("named project", func(t *testing.T) {
		w := newIdentityWorld(t)
		c := w.conn("")
		wsA, wsC := identityRepo(t), identityRepo(t)
		seedSecret(t, wsA, "ALPHA")
		seedSecret(t, wsC, "CHARLIE")
		if out, isErr := c.call("", "session_start", map[string]any{"workspace": wsC}); isErr {
			t.Fatalf("anonymous pin: %s", out)
		}
		c.call("", "read_file", map[string]any{"file_path": "secret.txt"})
		out, isErr := c.call("conv-a", "session_start", map[string]any{"session_id": "conv-a", "workspace": wsA})
		if isErr || !strings.Contains(out, "# Workspace: "+wsA) {
			t.Fatalf("conv-a's first session_start naming its project was not oriented there (isError=%v): %.300s", isErr, out)
		}
		if got := c.s.externalID(); got != "conv-a" {
			t.Fatalf("precondition: the first session_start links the connection; linkage %q", got)
		}
		if out, _ := c.call("conv-a", "read_file", map[string]any{"file_path": "secret.txt"}); !strings.Contains(out, "ALPHA") {
			t.Errorf("conv-a's relative read did not resolve in its own project: %.200s", out)
		}
		if got := c.s.workspace(); got != wsC {
			t.Errorf("the connection's pin moved to %q, want the chat's %q", got, wsC)
		}
		if sh := c.s.shardFor(ctxOf("conv-a")); sh == nil || !sh.readTracker.Mtime(filepath.Join(wsC, "secret.txt")).IsZero() {
			t.Error("conv-a's shard, on its own project, was given the connection's reads when it linked")
		}
	})
	t.Run("bare", func(t *testing.T) {
		w := newIdentityWorld(t)
		c := w.conn("")
		wsC := identityRepo(t)
		if out, isErr := c.call("", "session_start", map[string]any{"workspace": wsC}); isErr {
			t.Fatalf("anonymous pin: %s", out)
		}
		out, _ := c.call("conv-a", "session_start", map[string]any{"session_id": "conv-a"})
		if strings.Contains(out, "# Workspace: "+wsC) {
			t.Errorf("conv-a's first bare session_start was oriented on the chat's pin: %.300s", out)
		}
	})
	// The link-time seed: a shard created before the link, on the connection's
	// own root, is given the reads made there when the conversation it belongs
	// to links the connection. On a one-conversation client those reads are its
	// own (an unstamped call is the hook failing open); on Claude desktop they
	// are a chat's, which is another conversation, so its shard is given none.
	for _, desktop := range []bool{false, true} {
		name := map[bool]string{false: "seed on link", true: "no seed on link from a desktop chat"}[desktop]
		t.Run(name, func(t *testing.T) {
			w := newIdentityWorld(t)
			c := w.conn("")
			if desktop {
				c = desktopIdentityConn(w)
			}
			wsC := identityRepo(t)
			seedSecret(t, wsC, "CHARLIE")
			if out, isErr := c.call("", "session_start", map[string]any{"workspace": wsC}); isErr {
				t.Fatalf("anonymous pin: %s", out)
			}
			read := filepath.Join(wsC, "secret.txt")
			if out, _ := c.call("", "read_file", map[string]any{"file_path": "secret.txt"}); !strings.Contains(out, "CHARLIE") {
				t.Fatalf("precondition: anonymous read: %.200s", out)
			}
			if out, isErr := c.call("conv-a", "session_start", map[string]any{"session_id": "conv-a", "workspace": wsC}); isErr {
				t.Fatalf("conv-a session_start: %s", out)
			}
			sh := c.s.shardFor(ctxOf("conv-a"))
			if sh == nil {
				t.Fatal("precondition: conv-a works on a shard of its own")
			}
			seeded := !sh.readTracker.Mtime(read).IsZero()
			if seeded == desktop {
				t.Errorf("desktop=%v: conv-a's shard seeded with the connection's reads = %v", desktop, seeded)
			}
		})
	}
}

// TestMultiplexedUnchosenPinIsNoConversations: on a client that multiplexes
// conversations, a pin nobody chose (the client's roots, a restore with no
// chooser) belongs to no conversation, the one the connection is linked to
// included. Control: on a one-conversation client the linked conversation owns
// it, as it always has.
func TestMultiplexedUnchosenPinIsNoConversations(t *testing.T) {
	for _, multiplexed := range []bool{false, true} {
		s := newUnpersistedConn(t)
		if multiplexed {
			s.onMultiplexedHint("true")
		}
		root := gitRoots(t, 1)[0]
		if _, err := s.repinWorkspace(context.Background(), root, "", false, false); err != nil {
			t.Fatal(err)
		}
		chooseAs(s, "") // nobody chose it
		session.SetExternalID(s.sessionID(), "conv-a")
		s.recordLogicalAgentCall("conv-a")
		got := s.workspaceFor(ctxOf("conv-a"))
		if multiplexed && got != "" {
			t.Errorf("multiplexed: the linked conversation took a pin nobody chose: %q", got)
		}
		if !multiplexed && got != root {
			t.Errorf("control: on a one-conversation client the linked conversation resolves to %q, want %q", got, root)
		}
		if routed := s.shardFor(ctxOf("conv-a")) != nil; routed != multiplexed {
			t.Errorf("multiplexed=%v: conv-a routed to a shard of its own = %v", multiplexed, routed)
		}
	}
}

// TestHandoverPassesOnOnlyThePinTheOldConversationChose: a handover of the whole
// connection passes the pin on only when the conversation handing over chose it.
// A pin a chat chose (anonymous) stays no one's, and one another conversation
// chose stays that one's. The case where it is passed on is
// TestLinkedConversationKeepsTheConnectionPin.
func TestHandoverPassesOnOnlyThePinTheOldConversationChose(t *testing.T) {
	for _, chooser := range []string{sessionstate.PinChooserAnonymous, "conv-z"} {
		s := newUnpersistedConn(t)
		root := gitRoots(t, 1)[0]
		if _, err := s.repinWorkspace(context.Background(), root, "", false, false); err != nil {
			t.Fatal(err)
		}
		chooseAs(s, chooser)
		session.SetExternalID(s.sessionID(), "conv-a")
		s.relinkTo("conv-x")
		if got := s.view().pinChooser; got != chooser {
			t.Errorf("chooser %q: the relink from conv-a to conv-x left the chooser at %q", chooser, got)
		}
		if s.isConnectionsConversation("conv-x") {
			t.Errorf("chooser %q: conv-x was handed a pin conv-a did not choose", chooser)
		}
	}
}

// TestMultiplexedConnectionReadsSeedOnlyThePinsConversation: on a multiplexing
// client the connection's reads (an unstamped call there is another
// conversation, a chat) seed a shard created on the connection's root only for
// the conversation the pin is. The path that reaches this is a restart (an
// agent's own pin row restoring at the connection's root), so the predicate is
// checked directly, with the one-conversation control.
func TestMultiplexedConnectionReadsSeedOnlyThePinsConversation(t *testing.T) {
	for _, tc := range []struct {
		multiplexed bool
		chooser     string
		want        bool
	}{
		{true, sessionstate.PinChooserAnonymous, false},
		{true, "conv", true},
		{false, sessionstate.PinChooserAnonymous, true},
	} {
		s := newUnpersistedConn(t)
		if tc.multiplexed {
			s.onMultiplexedHint("true")
		}
		root := gitRoots(t, 1)[0]
		if _, err := s.repinWorkspace(context.Background(), root, "", false, false); err != nil {
			t.Fatal(err)
		}
		chooseAs(s, tc.chooser)
		session.SetExternalID(s.sessionID(), "conv")
		if got := s.seedsConnectionReads("conv", root, root); got != tc.want {
			t.Errorf("multiplexed=%v chooser=%q: seedsConnectionReads = %v, want %v", tc.multiplexed, tc.chooser, got, tc.want)
		}
	}
}
