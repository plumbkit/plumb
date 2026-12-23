package cli

import (
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/plumbkit/plumb/internal/history"
	"github.com/plumbkit/plumb/internal/tools"
)

// Two connections, one of them shared by an agent and its subagent, write through the
// real tools and commit their own changes from the real history.
func TestOwnChanges_BetweenConnections(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	w := newIdentityWorld(t)
	ws := identityRepo(t)
	const base = "1\n2\n3\n4\n5\n6\n7\n8\n9\n"
	writeIdentityFile(t, filepath.Join(ws, "go.mod"), "module example.com/m\n")
	for _, f := range []string{"both.txt", "old.txt"} {
		writeIdentityFile(t, filepath.Join(ws, f), base)
	}
	git := func(args ...string) string {
		t.Helper()
		out, err := exec.Command("git", append([]string{"-C", ws}, args...)...).CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return string(out)
	}
	git("add", "-A")
	git("commit", "-qm", "base")

	store := newHistoryStore(nil)
	t.Cleanup(store.Close)
	ann, bob := w.conn(""), w.conn("")
	ann.s.historyStore, bob.s.historyStore = store, store
	ann.start("conv-a", ws, "conv-a", nil)
	bob.start("conv-b", ws, "conv-b", nil)
	const sub = "conv-a/agent-1"
	do := func(c *identityConn, agent, tool string, args map[string]any) string {
		t.Helper()
		out, isErr := c.call(agent, tool, args)
		if isErr {
			t.Fatalf("%s as %s: %s", tool, agent, out)
		}
		return out
	}
	edit := func(c *identityConn, agent, old, repl string) {
		t.Helper()
		do(c, agent, "edit_file", map[string]any{
			"file_path": "both.txt", "dirty_ok": true,
			"edits": []map[string]any{{"old_string": old, "new_string": repl}},
		})
	}
	commit := map[string]any{"subcommand": "commit", "message": "own", "own_changes": true}

	edit(ann, "conv-a", "1\n", "one\n")
	edit(bob, "conv-b", "5\n", "five\n")
	edit(ann, sub, "9\n", "nine\n")
	do(bob, "conv-b", "rename_file", map[string]any{"from": "old.txt", "to": "new.txt"})

	want := base
	for _, step := range []struct {
		c              *identityConn
		agent          string
		old, repl      string
		files, leftOut string
	}{
		{ann, sub, "9\n", "nine\n", "both.txt\n", "same connection"},
		{ann, "conv-a", "1\n", "one\n", "both.txt\n", "part of both.txt"},
		{bob, "conv-b", "5\n", "five\n", "both.txt\nnew.txt\nold.txt\n", ""},
	} {
		out := do(step.c, step.agent, "git", commit)
		want = strings.Replace(want, step.old, step.repl, 1)
		if got := git("show", "HEAD:both.txt"); got != want {
			t.Errorf("%s committed\n%s\nwant\n%s", step.agent, got, want)
		}
		if got := git("show", "--name-only", "--no-renames", "--format=", "HEAD"); got != step.files {
			t.Errorf("%s's commit holds %q, want %q", step.agent, got, step.files)
		}
		if !strings.Contains(out, step.leftOut) {
			t.Errorf("%s was not told what stays (%s):\n%s", step.agent, step.leftOut, out)
		}
	}
	if got := git("status", "--porcelain"); got != "" {
		t.Errorf("all three committed and this is left:\n%s", got)
	}

	ann.s.historyStore = nil
	edit(ann, "conv-a", "2\n", "two\n")
	if out, isErr := ann.call("conv-a", "git", commit); !isErr || !strings.Contains(out, "history is off") {
		t.Errorf("without history: %v %s", isErr, out)
	}
}

func TestRowReader(t *testing.T) {
	joined := time.Unix(1000, 0) // when the second agent came
	reader := func(id string) rowReader {
		return rowReader{sessionID: "s1", ids: []string{id}, blank: func(at time.Time) (bool, bool) {
			return at.Before(joined) && id == "me", !at.Before(joined)
		}}
	}
	main, sub := reader("me"), reader("me/1")
	row := func(edit func(*history.FileWrite)) history.FileWrite {
		w := history.FileWrite{Entry: history.Entry{
			Workspace: "/w", SessionID: "s1", SessionName: "ann", Op: history.OpUpdate, At: joined,
			BeforeExists: true, AfterExists: true, BeforeSHA: []byte{1}, AfterSHA: []byte{2},
		}}
		edit(&w)
		return w
	}
	early := func(w *history.FileWrite) { w.At = joined.Add(-time.Second) }
	for name, tc := range map[string]struct {
		as   rowReader
		row  history.FileWrite
		want func(w tools.RecordedWrite) bool
	}{
		"mine": {
			main, row(func(w *history.FileWrite) { w.LogicalAgent = "me" }),
			func(w tools.RecordedWrite) bool { return w.Self && w.Who == "me" && !w.Unclear },
		},
		"another agent on my connection": {
			main, row(func(w *history.FileWrite) { w.LogicalAgent = "me/1" }),
			func(w tools.RecordedWrite) bool { return !w.Self && w.SameConnection && !w.Unclear },
		},
		"mine from before the other came": {
			main, row(early),
			func(w tools.RecordedWrite) bool { return w.Self && !w.Unclear },
		},
		"the owner's from before I came": {
			sub, row(early),
			func(w tools.RecordedWrite) bool { return !w.Self && w.SameConnection && !w.Unclear },
		},
		"no identity among several": {
			main, row(func(*history.FileWrite) {}),
			func(w tools.RecordedWrite) bool { return !w.Self && w.Unclear },
		},
		"no identity, another connection": {
			main, row(func(w *history.FileWrite) { w.SessionID = "s2" }),
			func(w tools.RecordedWrite) bool { return !w.Self && !w.Unclear && w.Who == "session s2" },
		},
		"moved here": {
			main, row(func(w *history.FileWrite) { w.Op, w.From = history.OpRename, "a" }),
			func(w tools.RecordedWrite) bool {
				return w.Created && w.BeforeSHA == "" && w.MovedFrom == "/w/a" && !w.Removed
			},
		},
		"moved away": {
			main, row(func(w *history.FileWrite) { w.Op, w.From, w.MovedAway = history.OpRename, "a", true }),
			func(w tools.RecordedWrite) bool {
				return w.Removed && w.AfterSHA == "" && !w.Created && w.MovedFrom == ""
			},
		},
		"copied over a file": {
			main, row(func(w *history.FileWrite) { w.Op, w.From = history.OpCopy, "a" }),
			func(w tools.RecordedWrite) bool {
				return !w.Created && w.BeforeSHA == "01" && w.MovedFrom == "" && w.CopiedFrom == "/w/a"
			},
		},
	} {
		if got := tc.as.recorded(tc.row); !tc.want(got) {
			t.Errorf("%s: %+v", name, got)
		}
	}
}

func TestLogicalAgentState_BlankRow(t *testing.T) {
	now := time.Now()
	at := func(s int) time.Time { return now.Add(time.Duration(s) * time.Second) }
	const mine, theirs, unclear = "mine", "theirs", "unclear"
	for name, tc := range map[string]struct {
		first                       string
		from, sharedAt, firstID, at time.Time
		main, sub                   string // what the connection's owner and its subagent are told
	}{
		"I am alone":                       {first: "me", from: at(0), at: at(1), main: mine, sub: theirs},
		"before the subagent came":         {first: "me", from: at(0), sharedAt: at(5), firstID: at(6), at: at(4), main: mine, sub: theirs},
		"the subagent came first":          {first: "me/1", from: at(0), sharedAt: at(5), firstID: at(6), at: at(4), main: theirs, sub: mine},
		"the subagent is the only one":     {first: "me/1", from: at(0), at: at(1), main: theirs, sub: mine},
		"both are here":                    {first: "me", from: at(0), sharedAt: at(5), at: at(6), main: unclear, sub: unclear},
		"before I named myself":            {first: "me", from: at(0), at: at(-4), main: mine, sub: unclear},
		"before the subagent, by whom?":    {first: "me/1", from: at(0), at: at(-4), main: unclear, sub: unclear},
		"before a restart, shared since":   {first: "me", from: at(0), sharedAt: at(5), at: at(-4), main: unclear, sub: unclear},
		"before a restart, shared earlier": {first: "me", from: at(0), firstID: at(-5), at: at(-6), main: unclear, sub: unclear},
		"alone again since the restart":    {first: "me", from: at(0), firstID: at(-5), at: at(1), main: mine, sub: theirs},
		"nobody ever named themselves":     {at: at(1), main: mine, sub: unclear},
	} {
		l := logicalAgentState{first: tc.first, from: tc.from, sharedAt: tc.sharedAt}
		for _, who := range []struct {
			id    string
			owner bool
			want  string
		}{{"me", true, tc.main}, {"me/1", false, tc.sub}} {
			got := theirs
			if isMine, isUnclear := l.blankRow(tc.at, tc.firstID, []string{who.id}, who.owner); isMine {
				got = mine
			} else if isUnclear {
				got = unclear
			}
			if got != who.want {
				t.Errorf("%s, asked by %s: %s, want %s", name, who.id, got, who.want)
			}
		}
	}
	var l logicalAgentState
	l.record("a")
	l.record("a")
	if l.first != "a" || l.from.IsZero() || !l.sharedAt.IsZero() {
		t.Error("one identity, twice: not shared")
	}
	from := l.from
	l.record("b")
	shared := l.sharedAt
	l.record("c")
	if l.first != "a" || l.from != from || shared.IsZero() || l.sharedAt != shared {
		t.Error("the second identity sets the time, and no later one moves it")
	}
}

// A subagent that writes before its main agent's first call is the author of what it wrote.
func TestOwnChanges_SubagentWritesFirst(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	w := newIdentityWorld(t)
	ws := identityRepo(t)
	if out, err := exec.Command("git", "-C", ws, "commit", "-q", "--allow-empty", "-m", "base").CombinedOutput(); err != nil {
		t.Fatalf("%v %s", err, out)
	}
	store := newHistoryStore(nil)
	t.Cleanup(store.Close)
	c := w.conn("")
	c.s.historyStore = store
	const sub = "conv-a/agent-1"
	c.start(sub, ws, sub, nil)
	if out, isErr := c.call(sub, "write_file", map[string]any{"file_path": "f.txt", "content": "x\n"}); isErr {
		t.Fatal(out)
	}
	c.start("conv-a", ws, "conv-a", nil)
	commit := map[string]any{"subcommand": "commit", "message": "own", "own_changes": true}
	if out, isErr := c.call("conv-a", "git", commit); !isErr || !strings.Contains(out, "no uncommitted change of yours") {
		t.Errorf("the main agent was given its subagent's file: %s", out)
	}
	if out, isErr := c.call(sub, "git", commit); isErr {
		t.Errorf("the subagent could not commit its own file: %s", out)
	}
}
