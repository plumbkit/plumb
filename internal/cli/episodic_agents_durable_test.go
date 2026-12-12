package cli

// episodic_agents_durable_test.go — whose work a summary describes once the
// connection's live state is gone: after a daemon restart, which drops the agent
// shards, and after the eviction that tears the connection down, which retires the
// agents' roster rows. The summary is made when the connection goes idle, which is
// often after one of them.

import (
	"strings"
	"testing"
	"time"

	"github.com/plumbkit/plumb/internal/stats"
)

// durableProxy is the serve proxy's credential, which the connection's identity and
// each agent's roster identity are recorded under.
const durableProxy = "proxy-episodic"

// durableEpisodic is a connection two conversations share under one proxy session,
// each of which has done some work.
type durableEpisodic struct {
	w          *identityWorld
	ws         string // the workspace the connection is pinned to
	first      *identityConn
	owner, you string // the producers: convA's, which is the connection's, and convB's own
}

func newDurableEpisodic(t *testing.T) *durableEpisodic {
	t.Helper()
	w := newIdentityWorld(t).withState()
	ws := identityRepo(t)
	first := w.conn(durableProxy)
	first.s.statsStore = newStatsStore()
	first.start(convA, ws, convA, nil)
	first.start(convB, ws, convB, nil)
	f := &durableEpisodic{
		w: w, ws: first.s.view().acquiredRoot, first: first,
		owner: first.s.mailboxIDFor(stampedCtx(convA)), you: first.s.mailboxIDFor(stampedCtx(convB)),
	}
	if f.owner != first.s.sessionID() || f.you == "" || f.you == f.owner {
		t.Fatalf("control: the conversations answer to %q (connection %q) and %q, want the connection's and one of its own", f.owner, first.s.sessionID(), f.you)
	}
	// After the session_starts above, as they would be: the connection turned shared
	// when the second conversation called, and the rows seeded are later than that.
	now := time.Now()
	seedCalls(t,
		editCall(first.s, f.ws, convA, "a_work.go", now),
		editCall(first.s, f.ws, convB, "b_work.go", now))
	return f
}

// reconnect is the same proxy coming back to a new daemon. The connection's identity,
// linkage and pin come back with it (the pin is the proxy's replay, which the harness
// does not make), and nothing else does until an agent calls: the other conversation
// holds no shard.
func (f *durableEpisodic) reconnect(t *testing.T) *identityConn {
	t.Helper()
	c := f.w.conn(durableProxy)
	c.s.statsStore = newStatsStore()
	c.s.mutate(func(v *sessionView) { v.acquiredRoot = f.ws })
	if c.s.sessionID() != f.first.s.sessionID() || c.s.externalID() != convA {
		t.Fatalf("control: the connection came back as %q linked to %q, want %q linked to %q",
			c.s.sessionID(), c.s.externalID(), f.first.s.sessionID(), convA)
	}
	if c.s.knownShard(convB) != nil {
		t.Fatal("control: the other conversation already has live state, so nothing below needs the record of it")
	}
	return c
}

// newest is the newest summary in the workspace, whoever it is the work of.
func (f *durableEpisodic) newest(t *testing.T) stats.Episodic {
	t.Helper()
	ro, err := stats.SharedReadOnly()
	if err != nil || ro == nil {
		t.Fatalf("SharedReadOnly: %v", err)
	}
	e, _, err := ro.LatestEpisodic(f.ws, "")
	if err != nil {
		t.Fatalf("LatestEpisodic: %v", err)
	}
	return e
}

// unattributed is whether a summary was left that no conversation can claim.
func (f *durableEpisodic) unattributed(t *testing.T) bool {
	t.Helper()
	for name := range episodicMemories(t, f.ws) {
		if strings.HasSuffix(name, "-unattributed") {
			return true
		}
	}
	return false
}

// After a restart the conversation that was not the first to call has no live
// state, and its work is still its own: nothing is summarised again, and what it
// does next is summarised under the identity it held before.
func TestGenerateEpisodicSummary_ARestartDoesNotRefileAnAgentsWork(t *testing.T) {
	f := newDurableEpisodic(t)
	idle(t, f.first.s)
	before, memories := f.newest(t), episodicMemories(t, f.ws)
	f.first.s.close()
	c := f.reconnect(t)

	idle(t, c.s)
	if after := f.newest(t); !after.GeneratedAt.Equal(before.GeneratedAt) {
		t.Errorf("a summary was written after the restart, with nothing new to say: %+v, after %+v", after, before)
	}
	if f.unattributed(t) {
		t.Errorf("the restart filed work as nobody's: %v", episodicMemories(t, f.ws))
	}
	if now := episodicMemories(t, f.ws); len(now) != len(memories) {
		t.Errorf("memories went from %v to %v", memories, now)
	}

	// It does something new, and comes back as itself.
	seedCalls(t, editCall(c.s, f.ws, convB, "b_more.go", time.Now().Add(time.Minute)))
	c.start(convB, f.ws, convB, nil)
	if got := c.s.mailboxIDFor(stampedCtx(convB)); got != f.you {
		t.Fatalf("control: the conversation came back as %q, want the identity it held, %q", got, f.you)
	}
	idle(t, c.s)
	got, ok := c.s.latestEpisodic(stampedCtx(convB), f.ws)
	if !ok || !got.Mine || !strings.Contains(got.Activity, "b_more.go") {
		t.Errorf("the conversation's last session after the restart is %+v (ok=%v), want its own, with b_more.go", got, ok)
	}
	if f.unattributed(t) {
		t.Errorf("the conversation's new work was filed as nobody's: %v", episodicMemories(t, f.ws))
	}
}

// The summary of an evicted connection can be made after its teardown, which retired
// the roster row of every conversation but the owner. It is still each one's own.
func TestGenerateEpisodicSummary_AfterTeardownEachAgentKeepsItsOwn(t *testing.T) {
	f := newDurableEpisodic(t)
	f.first.s.close()
	sh := f.first.s.knownShard(convB)
	if sh == nil {
		t.Fatal("control: the other conversation had no shard to retire a row from")
	}
	sh.mu.RLock()
	retired := sh.rosterID == ""
	sh.mu.RUnlock()
	if !retired {
		t.Fatal("control: teardown did not retire the other conversation's row")
	}
	idle(t, f.first.s) // the summary goroutine, which evictIdle starts before it cancels and which can finish after

	c := f.reconnect(t)
	c.start(convB, f.ws, convB, nil)
	for _, tc := range []struct{ agent, wants, never string }{
		{convA, "a_work.go", "b_work.go"},
		{convB, "b_work.go", "a_work.go"},
	} {
		got, ok := c.s.latestEpisodic(stampedCtx(tc.agent), f.ws)
		if !ok || !got.Mine || !strings.Contains(got.Activity, tc.wants) || strings.Contains(got.Activity, tc.never) {
			t.Errorf("%s's last session after the teardown is %+v (ok=%v), want its own work (%s) said to be its own", tc.agent, got, ok, tc.wants)
		}
	}
	if f.unattributed(t) {
		t.Errorf("teardown left work as nobody's: %v", episodicMemories(t, f.ws))
	}
}

// An identity that cannot be read is not evidence there is none: the summaries are
// left for the next idle spell rather than filed as nobody's, or under whoever is
// left. With the record readable the same pass writes the owner's new work, so the
// silence is the unreadable record's.
func TestGenerateEpisodicSummary_AnUnreadableIdentityLeavesNoSummary(t *testing.T) {
	for _, tc := range []struct {
		name       string
		unreadable bool
	}{
		{"the control: a readable record", false},
		{"an unreadable record", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newDurableEpisodic(t)
			idle(t, f.first.s)
			before := f.newest(t)
			f.first.s.close()
			c := f.reconnect(t)
			seedCalls(t, editCall(c.s, f.ws, convA, "a_more.go", time.Now().Add(time.Minute)))
			if tc.unreadable {
				f.w.ss.Close()
			}
			idle(t, c.s)

			written := !f.newest(t).GeneratedAt.Equal(before.GeneratedAt)
			if written == tc.unreadable {
				t.Errorf("a summary was written = %v, want %v", written, !tc.unreadable)
			}
			if f.unattributed(t) {
				t.Errorf("work was filed as nobody's: %v", episodicMemories(t, f.ws))
			}
		})
	}
}
