package cli

// conn_changeset_test.go — whose drafts are whose, when several agents share a
// connection or one agent's identity becomes known late.

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/plumbkit/plumb/internal/session"
	"github.com/plumbkit/plumb/internal/testkit"
	"github.com/plumbkit/plumb/internal/tools"
)

func newChangeSetSession(t *testing.T) (s *connSession, root string) {
	t.Helper()
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	store, ss := newOriginStore(t)
	root = testkit.TempDir(t)
	for name, content := range map[string]string{"go.mod": "module example.com/m\n", "a.txt": "disk\n"} {
		if err := os.WriteFile(filepath.Join(root, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.MkdirAll(filepath.Join(root, ".plumb"), 0o700); err != nil {
		t.Fatal(err)
	}
	s = newPersistSession(t, store, ss, "proxy-cs")
	if _, err := s.repinWorkspace(context.Background(), root, "", false, false); err != nil {
		t.Fatal(err)
	}
	return s, root
}

func beginAndDraft(t *testing.T, ctx context.Context, s *connSession, root string) {
	t.Helper()
	if _, err := tools.NewChangeSet(s.buildWriteDeps()).Execute(ctx, connFailClosedJSON(t, map[string]any{"action": "begin"})); err != nil {
		t.Fatalf("begin: %v", err)
	}
	out, err := tools.NewWriteFile(s.buildWriteDeps()).Execute(ctx, connFailClosedJSON(t, map[string]any{
		"file_path": filepath.Join(root, "a.txt"), "content": "draft\n", "dirty_ok": true,
	}))
	if err != nil || !strings.HasPrefix(out, "STAGED") {
		t.Fatalf("the write was not staged: %q, %v", out, err)
	}
}

func seesDraft(t *testing.T, ctx context.Context, s *connSession, root string) bool {
	t.Helper()
	draft, _, err := tools.StagedCopy(s.changeSetCaller(ctx), filepath.Join(root, "a.txt"))
	if err != nil {
		t.Fatal(err)
	}
	return draft != ""
}

func TestChangeSetCaller_AgentsOnOneConnectionKeepTheirOwnDrafts(t *testing.T) {
	s, root := newChangeSetSession(t)
	session.SetExternalID(s.sessionID(), "conv")
	for _, id := range []string{"conv", "conv/agent-1", "conv-2"} {
		s.recordLogicalAgentCall(id)
	}
	for _, id := range []string{"conv", "conv/agent-1", "conv-2"} {
		if _, err := s.repinWorkspace(stampedCtx(id), root, "", false, false); err != nil {
			t.Fatal(err)
		}
	}
	s.logicalAgents.Declare("conv")
	beginAndDraft(t, stampedCtx("conv"), s, root)
	for id, want := range map[string]bool{"conv": true, "conv/agent-1": false, "conv-2": false, "": false} {
		if got := seesDraft(t, stampedCtx(id), s, root); got != want {
			t.Errorf("agent %q sees conv's draft: %v, want %v", id, got, want)
		}
	}
	if err := s.gateTool(stampedCtx("conv"), "delete_file"); err == nil || !strings.Contains(err.Error(), "change set") {
		t.Errorf("the owner's delete_file must be refused while the set is open, got %v", err)
	}
	if note := tools.ChangeSetNote(func() tools.ChangeSetCaller { return s.changeSetCaller(stampedCtx("conv")) }, "run_task"); note == "" {
		t.Error("the owner's build must say that it misses the draft")
	}
	if got, err := os.ReadFile(filepath.Join(root, "a.txt")); err != nil || string(got) != "disk\n" {
		t.Errorf("the disk changed: %q, %v", got, err)
	}
}

func TestChangeSetCaller_ALateIdentityKeepsTheSet(t *testing.T) {
	s, root := newChangeSetSession(t)
	beginAndDraft(t, context.Background(), s, root)
	session.SetExternalID(s.sessionID(), "conv")
	if _, err := s.repinWorkspace(stampedCtx("conv"), root, "", false, false); err != nil { // its session_start
		t.Fatal(err)
	}
	s.recordLogicalAgentCall("conv")
	if !seesDraft(t, stampedCtx("conv"), s, root) {
		t.Error("the only agent on the connection lost its set by declaring itself")
	}
	if seesDraft(t, stampedCtx("conv/agent-1"), s, root) {
		t.Error("its subagent was given the drafts")
	}
}

// The drafts must be found by the next daemon too, which knows only what the client replays.
func TestChangeSetCaller_SurvivesARestart(t *testing.T) {
	s, root := newChangeSetSession(t)
	beginAndDraft(t, context.Background(), s, root)
	next := newPersistSession(t, s.store, s.sessionState, "proxy-cs")
	if _, err := next.repinWorkspace(context.Background(), root, "", false, false); err != nil {
		t.Fatal(err)
	}
	if !seesDraft(t, context.Background(), next, root) {
		t.Error("the set was lost with the daemon")
	}
	other := newPersistSession(t, s.store, s.sessionState, "proxy-other")
	if _, err := other.repinWorkspace(context.Background(), root, "", false, false); err != nil {
		t.Fatal(err)
	}
	if seesDraft(t, context.Background(), other, root) {
		t.Error("another client was given the drafts")
	}
}

// Two connections, end to end: the refusal, the note to the holder, the note back when the
// hold ends, and the setting that switches all of it off.
func TestHolds_BetweenConnections(t *testing.T) {
	for _, minutes := range []int{10, 0} {
		t.Run(fmt.Sprintf("hold_minutes=%d", minutes), func(t *testing.T) {
			t.Setenv("XDG_STATE_HOME", t.TempDir())
			w := newIdentityWorld(t)
			w.cfg.Collab.HoldMinutes = minutes
			ws := identityRepo(t)
			writeIdentityFile(t, filepath.Join(ws, "go.mod"), "module example.com/m\n")
			writeIdentityFile(t, filepath.Join(ws, "a.txt"), "one\ntwo\nthree\n")
			if err := os.MkdirAll(filepath.Join(ws, ".plumb"), 0o700); err != nil {
				t.Fatal(err)
			}
			ann, bob := w.conn(""), w.conn("")
			ann.start("conv-a", ws, "conv-a", nil)
			bob.start("conv-b", ws, "conv-b", nil)
			must := func(c *identityConn, agent, tool string, args map[string]any) string {
				t.Helper()
				out, isErr := c.call(agent, tool, args)
				if isErr {
					t.Fatalf("%s as %s: %s", tool, agent, out)
				}
				return out
			}
			edit := func(newS string) map[string]any {
				return map[string]any{"file_path": "a.txt", "edits": []map[string]any{{"old_string": "two", "new_string": newS}}, "dirty_ok": true}
			}
			// The set is a subagent's, which has a name peers can write to only because
			// staging gives it one.
			const sub = "conv-a/agent-1"
			must(ann, sub, "change_set", map[string]any{"action": "begin"})
			if out := must(ann, sub, "edit_file", edit("2")); !strings.HasPrefix(out, "STAGED") {
				t.Fatalf("not staged: %s", out)
			}
			out, isErr := bob.call("conv-b", "edit_file", edit("II"))
			if minutes == 0 {
				if isErr {
					t.Fatalf("holds are off and the write was refused: %s", out)
				}
				return
			}
			if !isErr || !strings.Contains(out, "is held by") || !strings.Contains(out, "has been told") {
				t.Fatalf("want a hold refusal that says the holder was told, got %v: %s", isErr, out)
			}
			if mail := must(ann, "conv-a", "check_messages", nil); strings.Contains(mail, "waiting to change") {
				t.Errorf("the note went to the main agent, not to the subagent that holds the lines:\n%s", mail)
			}
			if mail := must(ann, sub, "check_messages", nil); !strings.Contains(mail, "waiting to change") {
				t.Errorf("the holder was not told:\n%s", mail)
			}
			must(ann, sub, "change_set", map[string]any{"action": "discard"})
			if mail := must(bob, "conv-b", "check_messages", nil); !strings.Contains(mail, "is free") {
				t.Errorf("the waiting agent was not told that the hold ended:\n%s", mail)
			}
			must(bob, "conv-b", "edit_file", edit("II"))
		})
	}
}
