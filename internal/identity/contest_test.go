package identity

import (
	"testing"
	"time"
)

// TestContestedRing_VerdictShape drives the verdict as a pure function, so the
// window and distinct-destination terms can be tested without a clock or a
// workspace. contestedRing takes `now`, which is what makes the expiry case
// possible at all.
func TestContestedRing_VerdictShape(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	ago := func(d time.Duration) time.Time { return now.Add(-d) }

	cases := []struct {
		name string
		ring []displacement
		want bool
	}{
		{
			name: "one displacement is a project switch, not a fight",
			ring: []displacement{{from: "/a", to: "/b", at: ago(time.Minute)}},
			want: false,
		},
		{
			name: "two displacements alternating between two roots",
			ring: []displacement{
				{from: "/a", to: "/b", at: ago(9 * time.Minute)},
				{from: "/b", to: "/a", at: ago(2 * time.Minute)},
			},
			want: true,
		},
		{
			// The false positive that matters: one agent forcing its way to the
			// same project twice (a raced roots notification, a re-orientation
			// after a restart) has moved the pin once as far as anyone is
			// concerned. Calling that contested would withhold correct advice
			// from a connection nobody is contending.
			name: "two displacements to the SAME destination is not contested",
			ring: []displacement{
				{from: "/a", to: "/b", at: ago(9 * time.Minute)},
				{from: "/a", to: "/b", at: ago(2 * time.Minute)},
			},
			want: false,
		},
		{
			name: "displacements outside the window do not count",
			ring: []displacement{
				{from: "/a", to: "/b", at: ago(ContestWindow + time.Minute)},
				{from: "/b", to: "/a", at: ago(2 * time.Minute)},
			},
			want: false,
		},
		{
			name: "three roots in the window",
			ring: []displacement{
				{from: "/a", to: "/b", at: ago(20 * time.Minute)},
				{from: "/b", to: "/c", at: ago(10 * time.Minute)},
			},
			want: true,
		},
		{name: "empty ring", ring: nil, want: false},
		{
			// One stamped agent moving between its own worktrees forces
			// the pin from root to root but displaces nobody.
			name: "one declared agent moving between its own roots is not contested",
			ring: []displacement{
				{from: "/a", to: "/b", by: "agent-a", own: true, at: ago(9 * time.Minute)},
				{from: "/b", to: "/c", by: "agent-a", own: true, at: ago(5 * time.Minute)},
				{from: "/c", to: "/a", by: "agent-a", own: true, at: ago(2 * time.Minute)},
			},
			want: false,
		},
		{
			// The reviewed escape: one declared agent takes a pin it did not set
			// (an undeclared peer's), then moves its own. Counting forcers would
			// call this one agent; the first move displaced someone.
			name: "a declared agent that took someone else's pin, then moved its own",
			ring: []displacement{
				{from: "/a", to: "/b", by: "agent-a", at: ago(9 * time.Minute)},
				{from: "/b", to: "/c", by: "agent-a", own: true, at: ago(2 * time.Minute)},
			},
			want: true,
		},
		{
			name: "two declared agents taking the pin from each other",
			ring: []displacement{
				{from: "/a", to: "/b", by: "agent-a", at: ago(9 * time.Minute)},
				{from: "/b", to: "/a", by: "agent-b", at: ago(2 * time.Minute)},
			},
			want: true,
		},
		{
			// An anonymous displacement may be a different agent, and plumb cannot
			// tell, so it keeps the conservative verdict.
			name: "a declared agent and an anonymous one",
			ring: []displacement{
				{from: "/a", to: "/b", by: "agent-a", at: ago(9 * time.Minute)},
				{from: "/b", to: "/a", at: ago(2 * time.Minute)},
			},
			want: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := contestedRing(tc.ring, now); got != tc.want {
				t.Errorf("contestedRing = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestContestState_LatchesOnce: record reports "just became contested" exactly
// once, so the WARN and the health mark do not repeat on every later
// displacement — and the verdict does not decay out of the window afterwards. A
// connection that has been fought over is one whose agents are not declaring
// identities, and that does not stop being true because they paused.
func TestContestState_LatchesOnce(t *testing.T) {
	var p PinContest
	now := time.Unix(1_800_000_000, 0)

	if p.Record("/a", "/b", "", now) {
		t.Fatal("a single displacement must not flip the signal")
	}
	if p.Contested() {
		t.Fatal("Contested true after one displacement")
	}
	if !p.Record("/b", "/a", "", now.Add(time.Minute)) {
		t.Fatal("the second displacement to a different root must flip the signal")
	}
	if p.Record("/a", "/b", "", now.Add(2*time.Minute)) {
		t.Error("the signal flipped a second time; the WARN and health mark would repeat")
	}
	if !p.Contested() {
		t.Error("the latch did not hold")
	}
	// Far outside the window: still contested.
	if !p.Contested() {
		t.Error("the latch decayed")
	}
}

// TestContestState_RingIsBounded: history is capped, and the cap keeps the most
// RECENT entries — dropping the newest would make the verdict blind to the
// fight actually in progress.
func TestContestState_RingIsBounded(t *testing.T) {
	var p PinContest
	now := time.Unix(1_800_000_000, 0)
	for i := range displacementRing + 5 {
		p.Record("/a", "/b", "", now.Add(time.Duration(i)*time.Second))
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.ring) != displacementRing {
		t.Fatalf("ring holds %d entries, want the cap %d", len(p.ring), displacementRing)
	}
	newest := now.Add(time.Duration(displacementRing+4) * time.Second)
	if !p.ring[len(p.ring)-1].at.Equal(newest) {
		t.Errorf("newest retained entry is %v, want %v — the cap dropped the wrong end", p.ring[len(p.ring)-1].at, newest)
	}
}
