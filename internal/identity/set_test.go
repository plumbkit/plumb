package identity

import (
	"testing"
	"time"

	"github.com/plumbkit/plumb/internal/sessionstate"
)

// TestSet_RecordLatchesSharedTransition pins the first half: Record reports
// the TRANSITION to shared separately from the shared STATE. The transition
// drives the announcement, which the operator needs once; the state drives the
// health note, which must stay true for as long as the condition holds. Before
// the split, Record returned only len(seen) > 1 and the announcement re-fired
// on every peer call carrying an identity.
func TestSet_RecordLatchesSharedTransition(t *testing.T) {
	var l Set
	if shared, transition := l.Record("A"); shared || transition {
		t.Fatalf("the first identity must be neither shared nor a transition: shared=%v transition=%v", shared, transition)
	}
	if shared, transition := l.Record("B"); !shared || !transition {
		t.Fatalf("the second distinct identity is the transition into shared: shared=%v transition=%v", shared, transition)
	}
	// Every later declaration still reports SHARED — that is what keeps the
	// health note re-assertable — but never again a transition, which is what
	// keeps the announcement to one.
	if shared, transition := l.Record("C"); !shared || transition {
		t.Errorf("a third identity: shared=%v transition=%v, want shared with no transition", shared, transition)
	}
	if shared, transition := l.Record("B"); !shared || transition {
		t.Errorf("a repeated identity: shared=%v transition=%v, want shared with no transition", shared, transition)
	}
}

// The restore only ADDS: a connection that has already observed more than its
// rows say keeps what it observed, and blank ids are never a second identity.
func TestSet_RestoreCannotUnseeOrInventAnIdentity(t *testing.T) {
	var l Set
	l.Record("a")
	l.Record("b")
	l.Restore(sessionstate.RoutingState{Agents: map[string]sessionstate.AgentRouting{"a": {Committed: true}}})
	if got := l.Count(); got != 2 {
		t.Errorf("restoring a narrower view left %d identities, want 2: seen must only grow", got)
	}

	var one Set
	one.Record("a")
	one.Restore(sessionstate.RoutingState{Agents: map[string]sessionstate.AgentRouting{
		"":   {Committed: true},
		"  ": {Committed: true},
	}})
	if got := one.Count(); got != 1 {
		t.Errorf("blank rows were restored as identities: %d, want 1", got)
	}
	if one.Refusal("") != RefusalNone {
		t.Error("restoring nothing real armed the gate")
	}

	// A row without the committed flag (an older binary wrote it, or it carries
	// only a roster name) is still an agent the connection saw.
	one.Restore(sessionstate.RoutingState{Agents: map[string]sessionstate.AgentRouting{"r": {}}})
	if got := one.Count(); got != 2 {
		t.Errorf("a recorded agent without the committed flag was not restored: %d identities, want 2", got)
	}
}

func TestSet_BlankRow(t *testing.T) {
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
		l := Set{first: tc.first, from: tc.from, sharedAt: tc.sharedAt}
		for _, who := range []struct {
			id    string
			owner bool
			want  string
		}{{"me", true, tc.main}, {"me/1", false, tc.sub}} {
			got := theirs
			if isMine, isUnclear := l.BlankRow(tc.at, tc.firstID, []string{who.id}, who.owner); isMine {
				got = mine
			} else if isUnclear {
				got = unclear
			}
			if got != who.want {
				t.Errorf("%s, asked by %s: %s, want %s", name, who.id, got, who.want)
			}
		}
	}
	var l Set
	l.Record("a")
	l.Record("a")
	if l.first != "a" || l.from.IsZero() || !l.sharedAt.IsZero() {
		t.Error("one identity, twice: not shared")
	}
	from := l.from
	l.Record("b")
	shared := l.sharedAt
	l.Record("c")
	if l.first != "a" || l.from != from || shared.IsZero() || l.sharedAt != shared {
		t.Error("the second identity sets the time, and no later one moves it")
	}
}
