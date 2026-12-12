package cli

// episodic_agents_unit_test.go — the pieces episodic_agents.go splits a
// connection's calls with, one rule at a time.

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/plumbkit/plumb/internal/stats"
)

// Each summary is filed under the ID its agent's mailbox answers to, which is what
// a reader's identity is compared with.
func TestGenerateEpisodicSummary_FilesEachSummaryUnderItsAgentsMailboxID(t *testing.T) {
	f := newSharedEpisodic(t)
	now := time.Now()
	seedCalls(t,
		f.edit("conv", "owner.go", now.Add(-3*time.Second)),
		f.edit("conv-2", "other.go", now.Add(-2*time.Second)))
	idle(t, f.s)

	ro, err := stats.SharedReadOnly()
	if err != nil || ro == nil {
		t.Fatalf("SharedReadOnly: %v", err)
	}
	for name, ctx := range map[string]context.Context{"owner": f.owner, "second conversation": f.other} {
		want := f.s.mailboxIDFor(ctx)
		e, ok, err := ro.LatestEpisodicBy(f.ws, "", []string{want})
		if err != nil || !ok {
			t.Errorf("the %s has no summary under its mailbox ID %q: ok=%v err=%v", name, want, ok, err)
			continue
		}
		if e.SessionID != want {
			t.Errorf("the %s's summary is filed under %q, want %q", name, e.SessionID, want)
		}
	}
}

// The partition itself: who each call is attributed to, and which authors share a
// batch.
func TestEpisodicBatches(t *testing.T) {
	f := newSharedEpisodic(t)
	f.s.recordLogicalAgentCall("conv/agent-1") // a subagent with no row
	at := func(sec int64) time.Time { return time.UnixMilli(sec * 1000) }
	call := func(sec int64, agent string) stats.Call {
		return stats.Call{Tool: "edit_file", CalledAt: at(sec), LogicalAgent: agent}
	}
	calls := []stats.Call{
		call(1, ""), call(5, "conv"), call(6, "conv-2"), call(7, "conv/agent-1"), call(8, ""), call(9, "conv"),
	}
	owner := episodicAuthor{producer: f.s.sessionID(), name: f.s.sessionName()}
	other := episodicAuthor{producer: f.s.sessionIDFor(f.other), name: f.s.sessionNameFor(f.other)}

	for _, c := range []struct {
		name        string
		sharedSince time.Time
		want        []episodicBatch
	}{
		{"shared from the fifth second", at(5), []episodicBatch{
			{owner, []stats.Call{calls[0], calls[1], calls[5]}}, // the owner's calls from before and after the connection turned shared
			{other, []stats.Call{calls[2]}},
			{episodicAuthor{}, []stats.Call{calls[3], calls[4]}}, // the rowless subagent's and the anonymous call
		}},
		{"never shared: every call without an id is the connection's own", time.Time{}, []episodicBatch{
			{owner, []stats.Call{calls[0], calls[1], calls[4], calls[5]}},
			{other, []stats.Call{calls[2]}},
			{episodicAuthor{}, []stats.Call{calls[3]}},
		}},
	} {
		got := f.s.episodicBatches(calls, c.sharedSince)
		if len(got) != len(c.want) {
			t.Fatalf("%s: %d batches, want %d: %+v", c.name, len(got), len(c.want), got)
		}
		for i, w := range c.want {
			if got[i].author != w.author || fmt.Sprint(got[i].calls) != fmt.Sprint(w.calls) {
				t.Errorf("%s: batch %d = {%+v %v}, want {%+v %v}", c.name, i, got[i].author, got[i].calls, w.author, w.calls)
			}
		}
	}
}

func TestEpisodicMemoryName(t *testing.T) {
	at := time.Date(2026, 12, 12, 9, 30, 5, 0, time.UTC)
	const conn = "19b1c2d3e4f5-a1b2c3d4"
	for _, c := range []struct{ name, producer, want string }{
		{"the connection's own author keeps the single-agent name", conn, "episodic-20261212-093005-19b1c2d3"},
		{"another agent's is suffixed with its full ID", "19b1c2d3e500-ffeeddcc", "episodic-20261212-093005-19b1c2d3-19b1c2d3e500-ffeeddcc"},
		{"nobody's says so", "", "episodic-20261212-093005-19b1c2d3-unattributed"},
	} {
		if got := episodicMemoryName(at, conn, c.producer); got != c.want {
			t.Errorf("%s: %q, want %q", c.name, got, c.want)
		}
	}
	// Two agents whose IDs were minted within the same instant share the first
	// eight characters, which is all the short form keeps: they must still differ.
	a, b := episodicMemoryName(at, conn, "19b1c2d3e500-00000001"), episodicMemoryName(at, conn, "19b1c2d3e501-00000002")
	if a == b {
		t.Errorf("two agents idling in one second were given one memory name: %q", a)
	}
}
