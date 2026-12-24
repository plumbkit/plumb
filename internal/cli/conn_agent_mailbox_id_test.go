package cli

// conn_agent_mailbox_id_test.go — one mailbox ID per logical agent.
//
// The owner of a shared connection that pins its own shard off the connection's
// root is listed there under a roster row of its own, with a fresh session ID.
// Mail must not split along that line: a note addressed to the owner by either
// name binds to the connection's session ID, and the owner claims under it
// wherever it is pinned, reading the row's ID only as an alias.

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/plumbkit/plumb/internal/collab"
	"github.com/plumbkit/plumb/internal/session"
	"github.com/plumbkit/plumb/internal/testkit"
)

func TestOwnerMailboxIDIsTheConnectionsAcrossAShardRepin(t *testing.T) {
	w := newIdentityWorld(t)
	ws := identityRepo(t)
	worktree := filepath.Join(ws, "worktree")
	if err := os.MkdirAll(worktree, 0o755); err != nil {
		t.Fatal(err)
	}
	testkit.GitDir(t, worktree)
	parent, peer := w.conn(""), w.conn("")
	const conv, sub = "conv-1", "conv-1/agent-7"

	parent.start(conv, ws, conv, nil)
	parent.start(sub, "", sub, nil) // the connection is now shared
	parent.start(conv, worktree, conv, nil)
	owner, subCtx := stampedCtx(conv), stampedCtx(sub)
	connID := parent.s.sessionID()

	sh := parent.s.shardFor(owner)
	sh.mu.RLock()
	rowName, rowID := sh.rosterName, sh.rosterID
	sh.mu.RUnlock()
	if rowID == "" || rowID == connID {
		t.Fatalf("precondition: the owner should hold a roster row of its own off the connection's root, got %q (connection %q)", rowID, connID)
	}

	if got := parent.s.mailboxIDFor(owner); got != connID {
		t.Errorf("the owner's mailbox ID = %q, want the connection's %q", got, connID)
	}
	if got := parent.s.mailboxAliasesFor(owner); len(got) != 1 || got[0] != rowID {
		t.Errorf("the owner's mailbox aliases = %v, want only its row %q", got, rowID)
	}
	// The subagent is somebody else: its mailbox is its own row, never the
	// connection's, and it holds no alias of the owner's.
	subID := parent.s.sessionIDFor(subCtx)
	if got := parent.s.mailboxIDFor(subCtx); got == connID || got != subID {
		t.Errorf("the subagent's mailbox ID = %q, want its own row %q", got, subID)
	}
	if got := parent.s.mailboxAliasesFor(subCtx); len(got) != 0 {
		t.Errorf("the subagent was handed aliases %v", got)
	}

	// The owner's row tells a peer which identity to bind to.
	var row session.Info
	rows, err := session.List()
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range rows {
		if r.ID == rowID {
			row = r
		}
	}
	if row.MailboxID != connID {
		t.Fatalf("the owner's row carries MailboxID %q, want %q", row.MailboxID, connID)
	}
	if got := mailClaimant(row); got.ID != connID || len(got.InheritedIDs) != 1 || got.InheritedIDs[0] != rowID {
		t.Errorf("`plumb mail` reads the owner's row as %+v", got)
	}

	// A peer in the worktree addresses the name the roster lists: the note binds
	// to the connection's ID, not the row's.
	peer.call("", "session_start", map[string]any{"workspace": worktree})
	if p, ok := peer.s.resolvePeer(rowName); !ok || p.ID != connID {
		t.Fatalf("resolvePeer(%q) = %+v, %v; want the connection's ID %q", rowName, p, ok, connID)
	}
	out, isErr := peer.call("", "leave_note", map[string]any{"to": rowName, "body": "bound to the mailbox"})
	if isErr {
		t.Fatalf("peer leave_note: %s", out)
	}
	if got := storedAddresseeIDs(t, w, worktree, conversationOfSend(t, out), "bound to the mailbox"); len(got) != 1 || got[0] != connID {
		t.Errorf("the note is bound to %v, want the connection's ID %q", got, connID)
	}
	if out, _ := parent.call(conv, "check_messages", nil); !strings.Contains(out, "bound to the mailbox") {
		t.Errorf("the owner did not receive mail bound to its mailbox ID: %q", out)
	}
}

// storedAddresseeIDs finds a note by body in the workspace's own store and the
// daemon-level one, wherever routing put it, and returns the IDs it is bound to.
func storedAddresseeIDs(t *testing.T, w *identityWorld, ws, convID, body string) []string {
	t.Helper()
	ctx, now := context.Background(), time.Now()
	var ids []string
	for _, s := range []*collab.Store{w.pool.get(ws), w.pool.getGlobal()} {
		if s == nil {
			continue
		}
		rows, err := s.Conversation(ctx, convID, now)
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range rows {
			if r.Body == body {
				ids = append(ids, r.AddresseeID)
			}
		}
	}
	return ids
}

// conversationOfSend extracts the thread id leave_note's receipt prints.
func conversationOfSend(t *testing.T, receipt string) string {
	t.Helper()
	for _, l := range strings.Split(receipt, "\n") {
		if rest, ok := strings.CutPrefix(strings.TrimSpace(l), "conversation:"); ok {
			if f := strings.Fields(rest); len(f) > 0 {
				return f[0]
			}
		}
	}
	t.Fatalf("no conversation id in the receipt %q", receipt)
	return ""
}
