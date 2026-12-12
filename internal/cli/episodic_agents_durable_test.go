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

	"github.com/plumbkit/plumb/internal/sessionstate"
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
		if unattributedMemory(name) {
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

// An identity that cannot be read is not evidence there is none: that conversation's
// work is left for a later pass rather than filed as nobody's, or under whoever is
// left, and only its work. The owner, which needs no record, is summarised all the
// same, and the pass says it did not settle, so the reaper tries it again. With the
// record readable the same pass summarises both, and once it is, so does the retry.
func TestGenerateEpisodicSummary_AnUnreadableIdentitySkipsOnlyThatConversation(t *testing.T) {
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
			f.first.s.close()
			c := f.reconnect(t)
			now := time.Now()
			seedCalls(t,
				editCall(c.s, f.ws, convA, "a_more.go", now),
				editCall(c.s, f.ws, convB, "b_more.go", now))
			if tc.unreadable {
				f.w.ss.Close()
			}

			if settled := idle(t, c.s); settled == tc.unreadable {
				t.Errorf("the pass settled = %v, want %v", settled, !tc.unreadable)
			}
			if got, ok := c.s.latestEpisodic(stampedCtx(convA), f.ws); !ok || !got.Mine || !strings.Contains(got.Activity, "a_more.go") {
				t.Errorf("the owner, which needs no record, was held back: %+v (ok=%v)", got, ok)
			}
			filed := f.filed(t, "b_more.go")
			if filed == tc.unreadable {
				t.Errorf("the other conversation's new work was filed = %v, want %v: %v", filed, !tc.unreadable, episodicMemories(t, f.ws))
			}
			if f.unattributed(t) {
				t.Errorf("work was filed as nobody's: %v", episodicMemories(t, f.ws))
			}
			if !tc.unreadable {
				return
			}

			// The record is readable again, as at the next sweep.
			ownerAt := f.lastAt(t, f.owner)
			repaired, err := sessionstate.Open()
			if err != nil {
				t.Fatalf("sessionstate.Open: %v", err)
			}
			t.Cleanup(repaired.Close)
			c.s.sessionState = repaired
			if settled := idle(t, c.s); !settled {
				t.Fatal("the retry did not settle with the record readable")
			}
			c.start(convB, f.ws, convB, nil)
			got, ok := c.s.latestEpisodic(stampedCtx(convB), f.ws)
			if !ok || !got.Mine || !strings.Contains(got.Activity, "b_more.go") {
				t.Errorf("after the retry the other conversation's last session is %+v (ok=%v), want its own, with b_more.go", got, ok)
			}
			if f.unattributed(t) {
				t.Errorf("the retry filed work as nobody's: %v", episodicMemories(t, f.ws))
			}
			if again := f.lastAt(t, f.owner); !again.Equal(ownerAt) {
				t.Errorf("the retry summarised the owner again, though it had done nothing since: %v then %v", ownerAt, again)
			}
		})
	}
}

// lastAt is when the newest summary filed under producer was generated.
func (f *durableEpisodic) lastAt(t *testing.T, producer string) time.Time {
	t.Helper()
	ro, err := stats.SharedReadOnly()
	if err != nil || ro == nil {
		t.Fatalf("SharedReadOnly: %v", err)
	}
	at, ok, err := ro.LastEpisodicAt(f.ws, "", producer)
	if err != nil || !ok {
		t.Fatalf("no summary under %q: ok=%v err=%v", producer, ok, err)
	}
	return at
}

// filed is whether any summary in the workspace mentions file.
func (f *durableEpisodic) filed(t *testing.T, file string) bool {
	t.Helper()
	for _, body := range episodicMemories(t, f.ws) {
		if strings.Contains(body, file) {
			return true
		}
	}
	return false
}
