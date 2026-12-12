package cli

// episodic_agents_gating_test.go — when an author is summarised again: not for work
// already summarised, not for another connection's, not for a call that landed
// mid-pass, and not blind when the check itself cannot be made.

import (
	"database/sql"
	"strings"
	"testing"
	"time"

	"github.com/plumbkit/plumb/internal/stats"
)

// unattributedMentioning is whether some summary of work nobody could be named for
// mentions file.
func unattributedMentioning(t *testing.T, ws, file string) bool {
	t.Helper()
	for name, body := range episodicMemories(t, ws) {
		if unattributedMemory(name) && strings.Contains(body, file) {
			return true
		}
	}
	return false
}

// Two connections share a workspace, and each did work nobody can be named for. The
// first to idle writes a summary of its own; the second has still not summarised
// its, and a summary it never wrote is no reason to skip it. The control is the
// second connection idling alone.
func TestGenerateEpisodicSummary_AnotherConnectionsUnattributedWorkIsNotThisOnes(t *testing.T) {
	for _, tc := range []struct {
		name            string
		otherIdlesFirst bool
	}{
		{"the control: this connection idles alone", false},
		{"another connection idled first", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newIdentityWorld(t)
			ws := identityRepo(t)
			x, y := w.conn(""), w.conn("")
			for _, c := range []*identityConn{x, y} {
				c.s.statsStore = newStatsStore()
			}
			x.start(convA, ws, convA, nil)
			x.start(convB, ws, convB, nil)
			y.start("conv-C", ws, "conv-C", nil)
			y.start("conv-D", ws, "conv-D", nil)
			root := x.s.view().acquiredRoot
			if y.s.sessionID() == x.s.sessionID() {
				t.Fatal("control: the two connections share a session ID")
			}
			// Each turned shared, then did something no conversation can be named for;
			// this one's is the older.
			now := time.Now()
			seedCalls(t,
				editCall(y.s, root, "conv-D", "y_d.go", now.Add(-6*time.Second)),
				editCall(y.s, root, "", "y.go", now.Add(-5*time.Second)),
				editCall(x.s, root, convB, "x_b.go", now.Add(-4*time.Second)),
				editCall(x.s, root, "", "x.go", now.Add(-3*time.Second)))

			if tc.otherIdlesFirst {
				idle(t, x.s)
				if !unattributedMentioning(t, root, "x.go") {
					t.Fatalf("control: the first connection's unattributed work was not summarised: %v", episodicMemories(t, root))
				}
			}
			idle(t, y.s)

			if !unattributedMentioning(t, root, "y.go") {
				t.Errorf("this connection's unattributed work was not summarised: %v", episodicMemories(t, root))
			}
		})
	}
}

// A call that lands while a pass is running, after it read the calls and before it
// wrote its summary, is in neither: the summary is stamped with when the pass
// began, so the next pass finds the call newer than it and summarises it. Stamped
// with when it was written, the call would look older than a summary that never
// held it, and be skipped for good.
func TestGenerateEpisodicSummary_ACallThatLandedMidPassIsSummarisedNext(t *testing.T) {
	f := newSharedEpisodic(t)
	passStart := time.Now().Add(-10 * time.Minute) // a pass that took ten minutes
	seedCalls(t, f.edit("conv", "early.go", passStart.Add(-time.Minute)))
	if !f.s.generateEpisodicSummaryAt(passStart, f.s.pruneEpisodicMemories) {
		t.Fatal("control: the pass did not settle")
	}
	settle(f.s)

	seedCalls(t, f.edit("conv", "late.go", passStart.Add(time.Minute))) // after the pass read, before it wrote
	idle(t, f.s)

	got := f.lastSession(t, f.owner)
	if !got.Mine || !strings.Contains(got.Activity, "late.go") {
		t.Errorf("the owner's last session is %+v, want its own, with the call that landed mid-pass", got)
	}
}

// A summary that cannot be looked up is not a summary that does not exist: the
// check answers with an error and no, never a yes that would write blind.
func TestNeedsEpisodic_ALookupThatFailsIsNotAYes(t *testing.T) {
	f := newSharedEpisodic(t)
	b := episodicBatch{author: f.s.connectionAuthor(), calls: []stats.Call{f.edit("conv", "a.go", time.Now())}}

	readable, err := stats.Open()
	if err != nil {
		t.Fatalf("stats.Open: %v", err)
	}
	defer readable.Close()
	if needed, err := f.s.needsEpisodic(readable, f.ws, b); err != nil || !needed {
		t.Fatalf("control: an author with no summary needs one: needed=%v err=%v", needed, err)
	}

	unreadable, err := stats.Open()
	if err != nil {
		t.Fatalf("stats.Open: %v", err)
	}
	unreadable.Close()
	if needed, err := f.s.needsEpisodic(unreadable, f.ws, b); err == nil || needed {
		t.Errorf("a lookup that failed answered needed=%v err=%v, want an error and no", needed, err)
	}
}

// The same through a whole pass: with the summaries, or the calls, unable to be
// read, nothing is written and the pass is not settled, so the reaper asks again.
func TestGenerateEpisodicSummary_AStoreThatCannotBeReadWritesNothing(t *testing.T) {
	for _, tc := range []struct{ name, drop string }{
		{"the control: a readable store", ""},
		{"a store whose summaries cannot be read", "episodic_memories"},
		{"a store whose calls cannot be read", "tool_calls"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			broken := tc.drop != ""
			f := newSharedEpisodic(t)
			seedCalls(t, f.edit("conv", "owner.go", time.Now().Add(-time.Second)))
			if broken {
				dropTable(t, tc.drop)
			}
			settled := idle(t, f.s)
			if settled == broken {
				t.Errorf("the pass settled = %v, want %v", settled, !broken)
			}
			if wrote := len(episodicMemories(t, f.ws)) > 0; wrote == broken {
				t.Errorf("a memory was written = %v, want %v", wrote, !broken)
			}
		})
	}
}

// dropTable takes a table out from under the daemon's stats database, so a read of
// it fails while the rest is still readable.
func dropTable(t *testing.T, table string) {
	t.Helper()
	db, err := sql.Open("sqlite", stats.DBPathFor())
	if err != nil {
		t.Fatalf("open the stats database: %v", err)
	}
	defer db.Close()
	if _, err := db.Exec(`DROP TABLE ` + table); err != nil {
		t.Fatalf("drop %s: %v", table, err)
	}
}
