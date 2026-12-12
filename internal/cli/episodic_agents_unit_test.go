package cli

// episodic_agents_unit_test.go — the pieces episodic_agents.go splits a
// connection's calls with, one rule at a time.

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/plumbkit/plumb/internal/config"
	"github.com/plumbkit/plumb/internal/memory"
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
	for _, sub := range []string{"conv/agent-1", "conv-2/agent-9"} {
		f.s.recordLogicalAgentCall(sub) // subagents with no row
	}
	at := func(sec int64) time.Time { return time.UnixMilli(sec * 1000) }
	call := func(sec int64, agent string) stats.Call {
		return stats.Call{Tool: "edit_file", CalledAt: at(sec), LogicalAgent: agent}
	}
	calls := []stats.Call{
		call(1, ""), call(5, "conv"), call(6, "conv-2"), call(7, "conv/agent-1"), call(8, ""),
		call(9, "conv"), call(10, "conv-2/agent-9"), call(11, "stranger"),
	}
	owner := episodicAuthor{producer: f.s.sessionID(), name: f.s.sessionName()}
	other := episodicAuthor{producer: f.s.sessionIDFor(f.other), name: f.s.sessionNameFor(f.other)}
	nobody := f.s.nobodyAuthor()
	pick := func(i ...int) []stats.Call {
		out := make([]stats.Call, 0, len(i))
		for _, n := range i {
			out = append(out, calls[n])
		}
		return out
	}

	for _, c := range []struct {
		name        string
		sharedSince time.Time
		want        []episodicBatch
	}{
		{"shared from the fifth second", at(5), []episodicBatch{
			{owner, pick(0, 1, 3, 5)}, // its own calls from before and after the connection turned shared, and its subagent's
			{other, pick(2, 6)},       // its own and its subagent's, which has no row
			{nobody, pick(4, 7)},      // the anonymous call, and a conversation that never held an identity
		}},
		{"never shared: every call without an id is the connection's own", time.Time{}, []episodicBatch{
			{owner, pick(0, 1, 3, 4, 5)},
			{other, pick(2, 6)},
			{nobody, pick(7)},
		}},
	} {
		got, err := f.s.episodicBatches(calls, c.sharedSince)
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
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

// Whom a conversation answers to when its live state is gone: its recorded roster
// identity, and nobody's when it has neither. An unreadable record is an error, not
// "nobody's": the owner, which needs no record, is unaffected.
func TestAgentAuthor(t *testing.T) {
	f := newDurableEpisodic(t)
	live := f.first.s
	youName := live.sessionNameFor(stampedCtx(convB))
	owner := episodicAuthor{producer: live.sessionID(), name: live.sessionName()}
	you := episodicAuthor{producer: f.you, name: youName}
	if got, err := live.agentAuthor(convB); err != nil || got != you {
		t.Errorf("the live row: %+v, %v, want %+v", got, err, you)
	}

	live.close() // its rows are retired
	c := f.reconnect(t)
	for _, tc := range []struct {
		agent string
		want  episodicAuthor
	}{
		{convA, owner},
		{convB, you}, // from the record: there is no shard
		{"stranger", c.s.nobodyAuthor()},
	} {
		if got, err := c.s.agentAuthor(tc.agent); err != nil || got != tc.want {
			t.Errorf("%s with only the record: %+v, %v, want %+v", tc.agent, got, err, tc.want)
		}
	}
	if sh := c.s.knownShard(convB); sh != nil {
		t.Error("resolving an agent's author gave it a shard")
	}

	f.w.ss.Close()
	if _, err := c.s.agentAuthor(convB); err == nil {
		t.Error("an unreadable record was answered as if the agent had none")
	}
	if got, err := c.s.agentAuthor(convA); err != nil || got != owner {
		t.Errorf("the owner, which needs no record: %+v, %v, want %+v", got, err, owner)
	}
}

// Pruning is once for all the memories an idle spell wrote, by its caller: writing
// one agent's memory does not prune, and the pass does.
func TestGenerateEpisodicSummary_PrunesOncePerIdleSpell(t *testing.T) {
	f := newSharedEpisodic(t)
	f.s.mutate(func(v *sessionView) { v.memory.GeneratedMemoryKeep = 2 })
	for i := range 3 {
		old := fmt.Sprintf("episodic-2026010%d-000000-old%d", i+1, i)
		err := memory.WriteGenerated(nil, f.ws, old, "old", "A session modified `x.go`.\n", memory.Provenance{
			Confidence: memory.ConfidenceGenerated, SourceSession: "old", CreatedAt: time.Date(2026, 1, i+1, 0, 0, 0, 0, time.UTC),
		})
		if err != nil {
			t.Fatalf("seed an old memory: %v", err)
		}
	}
	now := time.Now()
	calls := []stats.Call{f.edit("conv", "owner.go", now.Add(-3*time.Second)), f.edit("conv-2", "other.go", now.Add(-2*time.Second))}

	mcfg := config.Defaults().Memory
	mcfg.GeneratedMemoryKeep = 2
	one := episodicBatch{author: episodicAuthor{producer: "bystander", name: "quiet-otter"}, calls: calls[:1]}
	if !f.s.recordEpisodicBatch(f.ws, mcfg, one, now) {
		t.Fatal("control: the batch wrote no memory")
	}
	if got := len(episodicMemories(t, f.ws)); got != 4 {
		t.Errorf("writing one agent's memory left %d memories, want 3 old and 1 new, unpruned", got)
	}

	seedCalls(t, calls...)
	var prunes int
	f.s.generateEpisodicSummaryAt(time.Now(), func(ws string, mcfg config.MemoryConfig) {
		prunes++
		f.s.pruneEpisodicMemories(ws, mcfg)
	})
	settle(f.s)
	if prunes != 1 {
		t.Errorf("the pass pruned %d times for the 2 memories it wrote, want once", prunes)
	}
	if got := episodicMemories(t, f.ws); len(got) != 2 {
		t.Errorf("the idle spell left %d memories, want the 2 newest: %v", len(got), got)
	}
	if got := f.lastSession(t, f.owner); !got.Mine {
		t.Errorf("control: the pass did not summarise the owner as well as the other conversation: %+v", got)
	}

	// A pass that writes nothing has nothing to prune after.
	prunes = 0
	f.s.generateEpisodicSummaryAt(time.Now(), func(string, config.MemoryConfig) { prunes++ })
	settle(f.s)
	if prunes != 0 {
		t.Errorf("a pass that wrote nothing pruned %d times", prunes)
	}
}

func TestEpisodicMemoryName(t *testing.T) {
	at := time.Date(2026, 12, 12, 9, 30, 5, 0, time.UTC)
	const conn = "19b1c2d3e4f5-a1b2c3d4"
	for _, c := range []struct{ name, producer, want string }{
		{"the connection's own author keeps the single-agent name", conn, "episodic-20261212-093005-19b1c2d3"},
		{"another agent's is suffixed with its full ID", "19b1c2d3e500-ffeeddcc", "episodic-20261212-093005-19b1c2d3-19b1c2d3e500-ffeeddcc"},
		{"nobody's says so", unattributedProducerPrefix + conn, "episodic-20261212-093005-19b1c2d3-unattributed-" + conn},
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
	// So do two connections minted together, each with work nobody can be named for.
	other := "19b1c2d3e502-0badcafe"
	a, b = episodicMemoryName(at, conn, unattributedProducerPrefix+conn), episodicMemoryName(at, other, unattributedProducerPrefix+other)
	if a == b {
		t.Errorf("two connections idling in one second were given one unattributed memory name: %q", a)
	}
}
