package cli

// episodic_agents_test.go — a connection several agents share idles into one
// summary per agent, each filed under that agent's own identity.

import (
	"context"
	"fmt"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/plumbkit/plumb/internal/memory"
	"github.com/plumbkit/plumb/internal/session"
	"github.com/plumbkit/plumb/internal/stats"
	"github.com/plumbkit/plumb/internal/tools"
)

// sharedEpisodic is a connection two conversations share. "conv" is the one it is
// linked to, its owner; "conv-2" is another, with a roster row of its own.
type sharedEpisodic struct {
	s            *connSession
	ws           string
	owner, other context.Context
}

func newSharedEpisodic(t *testing.T) *sharedEpisodic {
	t.Helper()
	s, ws := episodicSession(t)
	session.SetExternalID(s.sessionID(), "conv")
	s.recordLogicalAgentCall("conv")
	s.recordLogicalAgentCall("conv-2")
	f := &sharedEpisodic{s: s, ws: ws, owner: stampedCtx("conv"), other: stampedCtx("conv-2")}
	// Controls: the second conversation has an identity of its own, and the
	// connection has a name; without both nothing below could tell one agent's
	// summary from the other's.
	if id := s.sessionIDFor(f.other); id == "" || id == s.sessionID() {
		t.Fatalf("control: the second conversation's session ID is %q, want one of its own", id)
	}
	if s.sessionName() == "" || s.sessionNameFor(f.other) == s.sessionName() {
		t.Fatalf("control: the conversations answer to %q and %q, want two names", s.sessionName(), s.sessionNameFor(f.other))
	}
	return f
}

// edit is a successful edit of file by agent ("" for a call that carried none),
// recorded under the connection's session as the after-tool hook records it.
func (f *sharedEpisodic) edit(agent, file string, at time.Time) stats.Call {
	return editCall(f.s, f.ws, agent, file, at)
}

func editCall(s *connSession, ws, agent, file string, at time.Time) stats.Call {
	return stats.Call{
		Workspace: ws, SessionID: s.sessionID(), Tool: "edit_file", CalledAt: at, Success: true,
		LogicalAgent: agent, InputJSON: fmt.Sprintf(`{"file_path":%q}`, filepath.Join(ws, file)),
	}
}

// seedCalls records calls synchronously, then closes the handle so only the stats
// writer touches the database while the summaries are generated.
func seedCalls(t *testing.T, calls ...stats.Call) {
	t.Helper()
	db, err := stats.Open()
	if err != nil {
		t.Fatalf("stats.Open: %v", err)
	}
	defer db.Close()
	for _, c := range calls {
		if err := db.Record(c); err != nil {
			t.Fatalf("Record: %v", err)
		}
	}
}

// idle is the connection going idle: summaries generated, then the stats writer
// drained, so the rows can be read back without polling.
func idle(t *testing.T, s *connSession) {
	t.Helper()
	s.generateEpisodicSummary()
	s.statsStore.Close()
}

// lastSession is what session_start's "Last session" block is built from for the
// caller in ctx.
func (f *sharedEpisodic) lastSession(t *testing.T, ctx context.Context) tools.EpisodicSummary {
	t.Helper()
	got, ok := f.s.latestEpisodic(ctx, f.ws)
	if !ok {
		t.Fatal("the caller has no \"Last session\" summary at all")
	}
	return got
}

// episodicMemories is the generated memories in ws: name to body.
func episodicMemories(t *testing.T, ws string) map[string]string {
	t.Helper()
	mems, err := memory.List(ws)
	if err != nil {
		t.Fatalf("memory.List: %v", err)
	}
	out := map[string]string{}
	for _, m := range mems {
		body, err := memory.ReadBody(ws, m.Name)
		if err != nil {
			t.Fatalf("ReadBody(%s): %v", m.Name, err)
		}
		out[m.Name] = body
	}
	return out
}

// The reported case: the owner and a second conversation each write a file on one
// connection. Each is told its own work in its own words, not the other's, and
// not that the other did the work it did itself.
func TestGenerateEpisodicSummary_EachAgentOnASharedConnectionGetsItsOwn(t *testing.T) {
	f := newSharedEpisodic(t)
	now := time.Now()
	seedCalls(t,
		f.edit("conv", "owner.go", now.Add(-3*time.Second)),
		f.edit("conv-2", "other.go", now.Add(-2*time.Second)))
	idle(t, f.s)

	for _, c := range []struct {
		name         string
		ctx          context.Context
		wants, never string
		sessionName  string
	}{
		{"the owner", f.owner, "owner.go", "other.go", f.s.sessionName()},
		{"the second conversation", f.other, "other.go", "owner.go", f.s.sessionNameFor(f.other)},
	} {
		got := f.lastSession(t, c.ctx)
		if !got.Mine {
			t.Errorf("%s was told its own work is another session's: %+v", c.name, got)
		}
		if !strings.Contains(got.Activity, c.wants) || strings.Contains(got.Activity, c.never) {
			t.Errorf("%s's summary is %q, want only %s", c.name, got.Activity, c.wants)
		}
		if got.SessionName != c.sessionName {
			t.Errorf("%s's summary names session %q, want %q", c.name, got.SessionName, c.sessionName)
		}
	}
}

// The control for the test above, and the case that must not change: one agent on
// a connection nobody shares is summarised as it always was: one summary, under
// the connection's ID and name, in a memory named as it always was.
func TestGenerateEpisodicSummary_AnUnsharedAgentIsUnchanged(t *testing.T) {
	s, ws := episodicSession(t)
	now := time.Now()
	seedCalls(t,
		editCall(s, ws, "", "a.go", now.Add(-2*time.Second)),
		stats.Call{Workspace: ws, SessionID: s.sessionID(), Tool: "read_file", CalledAt: now.Add(-time.Second), Success: true, InputJSON: `{}`})
	idle(t, s)

	got, ok := s.latestEpisodic(context.Background(), ws)
	if !ok || !got.Mine {
		t.Fatalf("the only agent has no summary of its own: ok=%v %+v", ok, got)
	}
	if got.SessionName != s.sessionName() || got.Activity != "modified `a.go` (1 write)." {
		t.Errorf("summary = %+v, want the connection's name and its one edit", got)
	}
	ro, _ := stats.SharedReadOnly()
	if e, ok, _ := ro.LatestEpisodic(ws, ""); !ok || e.SessionID != s.sessionID() || e.ReadCount != 1 || e.WriteCount != 1 {
		t.Errorf("stored row = %+v, want the connection's session ID and both calls", e)
	}
	mems := episodicMemories(t, ws)
	if len(mems) != 1 {
		t.Fatalf("want one memory, got %v", mems)
	}
	singleAgentName := regexp.MustCompile(`^episodic-\d{8}-\d{6}-` + regexp.QuoteMeta(shortSessionID(s.sessionID())) + `$`)
	for name, body := range mems {
		if !singleAgentName.MatchString(name) {
			t.Errorf("memory is named %q, want the single-agent name", name)
		}
		if !strings.HasPrefix(body, "Session "+s.sessionName()+" modified ") {
			t.Errorf("memory body = %q", body)
		}
	}
}

// Calls that carry no agent id once the connection is shared cannot be told from
// any agent's, so no agent is given them. They are not lost: peers still see that
// someone did them, in a summary no caller is told is its own.
func TestGenerateEpisodicSummary_AnonymousCallsAreNobodys(t *testing.T) {
	f := newSharedEpisodic(t)
	now := time.Now()
	seedCalls(t,
		f.edit("conv", "owner.go", now.Add(-4*time.Second)),
		f.edit("conv-2", "other.go", now.Add(-3*time.Second)),
		f.edit("", "anon.go", now.Add(-2*time.Second)))
	idle(t, f.s)

	for name, ctx := range map[string]context.Context{"the owner": f.owner, "the second conversation": f.other} {
		if got := f.lastSession(t, ctx); strings.Contains(got.Activity, "anon.go") {
			t.Errorf("%s was handed an anonymous call as its own work: %q", name, got.Activity)
		}
	}
	// An anonymous caller is nobody, so it owns no summary, the unattributed one least.
	if got, ok := f.s.latestEpisodic(stampedCtx(""), f.ws); ok && got.Mine {
		t.Errorf("an anonymous caller was handed a summary as its own: %+v", got)
	}
	mems := episodicMemories(t, f.ws)
	if len(mems) != 3 {
		t.Fatalf("want a memory for each of the owner, the second conversation and the unattributed calls, got %v", mems)
	}
	var found bool
	for name, body := range mems {
		if strings.HasSuffix(name, "-unattributed") {
			found = true
			if !strings.HasPrefix(body, "A session modified `anon.go`") {
				t.Errorf("the unattributed memory names a session or the wrong work: %q", body)
			}
			continue
		}
		if strings.Contains(body, "anon.go") {
			t.Errorf("memory %s holds the anonymous call: %q", name, body)
		}
	}
	if !found {
		t.Errorf("the anonymous call left no summary at all: %v", mems)
	}
}

// Until the connection turned shared its one agent recorded no id, though it was
// the owner: those calls are the owner's, not anonymous, or an owner that later
// spawns a subagent would lose all it had done before.
func TestGenerateEpisodicSummary_CallsBeforeTheConnectionTurnedSharedAreTheOwners(t *testing.T) {
	f := newSharedEpisodic(t)
	now := time.Now()
	seedCalls(t,
		f.edit("", "before.go", now.Add(-10*time.Second)),
		f.edit("conv", "owner.go", now.Add(-5*time.Second)),
		f.edit("conv-2", "other.go", now.Add(-4*time.Second)),
		f.edit("", "anon.go", now.Add(-3*time.Second)))
	idle(t, f.s)

	owner := f.lastSession(t, f.owner)
	if !strings.Contains(owner.Activity, "before.go") || !strings.Contains(owner.Activity, "owner.go") {
		t.Errorf("the owner's summary %q lost the work it did before the connection turned shared", owner.Activity)
	}
	for _, never := range []string{"other.go", "anon.go"} {
		if strings.Contains(owner.Activity, never) {
			t.Errorf("the owner's summary %q holds %s", owner.Activity, never)
		}
	}
	if other := f.lastSession(t, f.other); strings.Contains(other.Activity, "before.go") {
		t.Errorf("the second conversation was handed the owner's earlier work: %q", other.Activity)
	}
}

// Each agent's generated memory is its own file, so no agent's summary overwrites
// or hides another's, and one written before this change is left alone.
func TestGenerateEpisodicSummary_EachAgentGetsItsOwnMemory(t *testing.T) {
	f := newSharedEpisodic(t)
	const legacy = "episodic-20260101-000000-legacy01"
	if err := memory.WriteGenerated(nil, f.ws, legacy, "old", "In your last session you modified `x.go`.\n", memory.Provenance{SourceSession: "legacy"}); err != nil {
		t.Fatalf("seed legacy memory: %v", err)
	}
	before := episodicMemories(t, f.ws)[legacy]
	now := time.Now()
	seedCalls(t,
		f.edit("conv", "owner.go", now.Add(-3*time.Second)),
		f.edit("conv-2", "other.go", now.Add(-2*time.Second)))
	idle(t, f.s)

	mems := episodicMemories(t, f.ws)
	if len(mems) != 3 {
		t.Fatalf("want the legacy memory and one per agent, got %v", mems)
	}
	if mems[legacy] != before {
		t.Errorf("the memory written before this change was rewritten:\n%q\nwas\n%q", mems[legacy], before)
	}
	ownerName := "Session " + f.s.sessionName() + " modified `owner.go`"
	otherName := "Session " + f.s.sessionNameFor(f.other) + " modified `other.go`"
	var gotOwner, gotOther bool
	for name, body := range mems {
		switch {
		case name == legacy:
		case strings.HasPrefix(body, ownerName):
			gotOwner = !strings.Contains(body, "other.go")
		case strings.HasPrefix(body, otherName):
			gotOther = !strings.Contains(body, "owner.go")
			if !strings.HasSuffix(name, "-"+f.s.sessionIDFor(f.other)) {
				t.Errorf("the second conversation's memory %q is not named for its own ID", name)
			}
		default:
			t.Errorf("memory %s names no agent's work: %q", name, body)
		}
	}
	if !gotOwner || !gotOther {
		t.Errorf("each agent's memory must open with its own session and hold only its own file: %v", mems)
	}
}

// A subagent that never needed a roster row has no identity to file its summary
// under, and registering one here would put a finished agent in the live roster.
// Its work is nobody's: not its parent's, and not claimable by a later row.
func TestGenerateEpisodicSummary_ASubagentWithNoRowIsNotItsParents(t *testing.T) {
	f := newSharedEpisodic(t)
	f.s.recordLogicalAgentCall("conv/agent-1")
	shards := func() int {
		f.s.shardsMu.Lock()
		defer f.s.shardsMu.Unlock()
		return len(f.s.shards)
	}
	before := shards()
	seedCalls(t,
		f.edit("conv", "owner.go", time.Now().Add(-3*time.Second)),
		f.edit("conv/agent-1", "sub.go", time.Now().Add(-2*time.Second)))
	idle(t, f.s)
	if after := shards(); after != before {
		t.Errorf("generating the summaries created %d agent shard(s)", after-before)
	}

	if got := f.lastSession(t, f.owner); strings.Contains(got.Activity, "sub.go") || !strings.Contains(got.Activity, "owner.go") {
		t.Errorf("the owner's summary is %q, want its own work without its subagent's", got.Activity)
	}
	if mem := fmt.Sprint(episodicMemories(t, f.ws)); !strings.Contains(mem, "sub.go") {
		t.Errorf("the subagent's work was dropped, not just kept apart: %s", mem)
	}
}

// lastSessionBlock is the "## Last session" section of a session_start reply.
func lastSessionBlock(out string) string {
	_, rest, ok := strings.Cut(out, "## Last session")
	if !ok {
		return ""
	}
	block, _, _ := strings.Cut(rest, "\n## ")
	return block
}

// End to end, through the tool: two conversations on one serve each work in a
// file of their own and go idle. Each one's next session_start orients it with its
// own session, said to be its own, and never the other's.
func TestSessionStart_EachConversationOnOneServeSeesItsOwnLastSession(t *testing.T) {
	w := newIdentityWorld(t)
	ws := identityRepo(t)
	c := w.conn("")
	c.s.statsStore = newStatsStore()
	c.start(convA, ws, convA, nil)
	c.start(convB, ws, convB, nil)
	root := c.s.view().acquiredRoot
	now := time.Now()
	seedCalls(t,
		editCall(c.s, root, convA, "a_work.go", now.Add(-3*time.Second)),
		editCall(c.s, root, convB, "b_work.go", now.Add(-2*time.Second)))
	idle(t, c.s)

	for _, tc := range []struct{ agent, wants, never string }{
		{convA, "a_work.go", "b_work.go"},
		{convB, "b_work.go", "a_work.go"},
	} {
		block := lastSessionBlock(c.start(tc.agent, "", tc.agent, nil))
		if !strings.Contains(block, "In your last session") || !strings.Contains(block, tc.wants) {
			t.Errorf("%s's \"Last session\" is %q, want its own work (%s) said to be its own", tc.agent, block, tc.wants)
		}
		if strings.Contains(block, tc.never) || strings.Contains(block, "not you") {
			t.Errorf("%s's \"Last session\" is %q, which describes the other conversation", tc.agent, block)
		}
	}
}

// A second conversation that did not idle last still reads its own summary: the
// block is the caller's last session, not the workspace's newest summary.
func TestLatestEpisodic_PrefersTheCallersOwnOverANewerPeers(t *testing.T) {
	s, ws := episodicSession(t)
	recordEpisodic(t, stats.Episodic{Workspace: ws, SessionID: s.sessionID(), SessionName: "me", Summary: "modified `mine.go` (1 write).", GeneratedAt: time.Now().Add(-2 * time.Hour)})
	recordEpisodic(t, stats.Episodic{Workspace: ws, SessionID: "peer-id", SessionName: "peer", Summary: "modified `theirs.go` (1 write).", GeneratedAt: time.Now()})

	got, ok := s.latestEpisodic(context.Background(), ws)
	if !ok || !got.Mine || got.Activity != "modified `mine.go` (1 write)." {
		t.Fatalf("the caller was shown %+v (ok=%v), want its own older summary", got, ok)
	}
	// A caller with none of its own is shown the newest, as another's.
	stranger := stampedCtx("conv-9")
	s.recordLogicalAgentCall("conv-9")
	s.recordLogicalAgentCall("conv-10")
	if got, ok := s.latestEpisodic(stranger, ws); !ok || got.Mine || got.SessionName != "peer" {
		t.Errorf("a caller with no summary of its own was shown %+v (ok=%v), want the newest, as another's", got, ok)
	}
}
