package lsp

import (
	"encoding/json"
	"slices"
	"testing"
	"time"

	"github.com/plumbkit/plumb/internal/lsp/protocol"
)

// fakeClock is a hand-wound clock for a ProgressTracker, so the staleness bound is
// tested without sleeping two minutes.
type fakeClock struct{ t time.Time }

func (c *fakeClock) now() time.Time          { return c.t }
func (c *fakeClock) advance(d time.Duration) { c.t = c.t.Add(d) }

// staleTracker returns a tracker on a fake clock.
func staleTracker() (*ProgressTracker, *fakeClock) {
	c := &fakeClock{t: time.Date(2026, 12, 13, 9, 0, 0, 0, time.UTC)}
	return &ProgressTracker{now: c.now}, c
}

// send delivers one work-done notification for the string token to the tracker.
func send(p *ProgressTracker, token, kind, title string) {
	value, err := json.Marshal(protocol.WorkDoneProgressValue{Kind: kind, Title: title})
	if err != nil {
		panic(err)
	}
	params, err := json.Marshal(protocol.ProgressParams{Token: json.RawMessage(`"` + token + `"`), Value: value})
	if err != nil {
		panic(err)
	}
	p.Handle(protocol.MethodProgress, params)
}

func wantStaleTitles(t *testing.T, p *ProgressTracker, when string, want ...string) {
	t.Helper()
	if got := p.Titles(); !slices.Equal(got, want) {
		t.Errorf("%s: Titles() = %q, want %q", when, got, want)
	}
}

// Work a server began and then went silent about stops counting once
// progressStaleAfter has passed, and not a moment before: a banner must not go on
// saying a server is indexing because it once began something it never ended.
func TestProgressTracker_WorkWithNoReportGoesStale(t *testing.T) {
	p, clock := staleTracker()
	send(p, "idx", protocol.WorkDoneProgressBegin, "Indexing")

	clock.advance(progressStaleAfter - time.Nanosecond)
	wantStaleTitles(t, p, "just inside the bound", "Indexing")

	clock.advance(time.Nanosecond)
	wantStaleTitles(t, p, "at the bound")
	if got := p.Active(); len(got) != 0 {
		t.Errorf("Active() = %v, want none once the work is stale", got)
	}
}

// Every report is a sign of life: a server that keeps reporting is never stale,
// however long its work runs, and the clock restarts from the latest report.
func TestProgressTracker_AReportRestartsTheClock(t *testing.T) {
	p, clock := staleTracker()
	send(p, "idx", protocol.WorkDoneProgressBegin, "Indexing")

	for range 5 {
		clock.advance(progressStaleAfter - time.Second)
		wantStaleTitles(t, p, "between reports", "Indexing")
		send(p, "idx", protocol.WorkDoneProgressReport, "")
	}

	clock.advance(progressStaleAfter)
	wantStaleTitles(t, p, "after the reports stop")
}

// Silence is not an end: stale work that the server reports on again counts
// again, with the title it began with, and an end still forgets it.
func TestProgressTracker_AReportRevivesStaleWork(t *testing.T) {
	p, clock := staleTracker()
	send(p, "idx", protocol.WorkDoneProgressBegin, "Indexing")
	clock.advance(10 * progressStaleAfter)
	wantStaleTitles(t, p, "long silent")

	send(p, "idx", protocol.WorkDoneProgressReport, "")
	wantStaleTitles(t, p, "reported again", "Indexing")

	send(p, "idx", protocol.WorkDoneProgressEnd, "")
	wantStaleTitles(t, p, "ended")
}

// Staleness is per token: one server can hold fresh work beside abandoned work,
// and only the fresh work is named.
func TestProgressTracker_OnlyTheSilentWorkGoesStale(t *testing.T) {
	p, clock := staleTracker()
	send(p, "old", protocol.WorkDoneProgressBegin, "Roots Scanned")
	clock.advance(progressStaleAfter - time.Second)
	send(p, "new", protocol.WorkDoneProgressBegin, "Indexing")

	clock.advance(time.Second)
	wantStaleTitles(t, p, "old work gone silent", "Indexing")
}

// A begin for a token already tracked restarts it, so its clock restarts too.
func TestProgressTracker_ABeginRestartsTheClock(t *testing.T) {
	p, clock := staleTracker()
	send(p, "idx", protocol.WorkDoneProgressBegin, "Indexing")
	clock.advance(progressStaleAfter - time.Second)
	send(p, "idx", protocol.WorkDoneProgressBegin, "Indexing again")

	clock.advance(progressStaleAfter - time.Second)
	wantStaleTitles(t, p, "after the restart", "Indexing again")
}

// The zero value reads the real clock, so a tracker nobody gave a clock to still
// counts fresh work.
func TestProgressTracker_ZeroValueUsesTheRealClock(t *testing.T) {
	var p ProgressTracker
	send(&p, "idx", protocol.WorkDoneProgressBegin, "Indexing")
	wantStaleTitles(t, &p, "just begun", "Indexing")
}
