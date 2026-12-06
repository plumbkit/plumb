package contexthints

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"time"
)

func measure(t0 time.Time, readsBefore int, secondsToEdit int, attempts, failed int) SessionMeasure {
	m := SessionMeasure{FirstCall: t0, ReadsBeforeEdit: readsBefore, EditAttempts: attempts, FailedEdits: failed}
	if secondsToEdit >= 0 {
		m.FirstEdit = t0.Add(time.Duration(secondsToEdit) * time.Second)
	}
	return m
}

// Sessions are split into arms by what their hints did, measured through the
// source, and each arm's three measures are folded: medians over the sessions
// that edited, the failure rate pooled over every measured session.
func TestComputeMeasures(t *testing.T) {
	t0 := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	since := t0.Add(-time.Hour)
	emit := func(sid, agent string) Observation {
		return Observation{At: t0, SessionID: sid, AgentID: agent, Outcome: OutcomeEmitted, Emitted: []string{"X.Y"}}
	}
	held := func(sid string) Observation {
		return Observation{At: t0, SessionID: sid, Outcome: OutcomeWithheld, Emitted: []string{"X.Y"}}
	}
	obs := []Observation{
		emit("h1", ""), emit("h1", "sub"), // one session, however many of its hints
		emit("h2", ""), emit("h3", ""), emit("silent", ""),
		held("o1"), held("o2"), held("o3"),
		emit("both", ""), held("both"), // holdout_percent changed mid-window
		{At: t0, SessionID: "idle", Outcome: OutcomeNoop, Detail: "no-seeds"},
		{At: t0, SessionID: "idle", Outcome: OutcomeThrottled, Detail: "budget"},
		emit("", ""), // no session id: never held out, never attributable
	}
	var asked []string
	source := func(sessions []string, from time.Time) (map[string]SessionMeasure, error) {
		asked = sessions
		if !from.Equal(since) {
			t.Errorf("source asked from %v, want the window's start %v", from, since)
		}
		return map[string]SessionMeasure{
			"h1": measure(t0, 2, 60, 3, 1),
			"h2": measure(t0, 5, 120, 2, 0),
			"h3": measure(t0, 0, -1, 1, 1), // measured, never edited
			"o1": measure(t0, 4, 100, 2, 1),
			"o2": measure(t0, 9, 300, 4, 3),
			"o3": measure(t0, 6, 200, 1, 0),
			// silent and both: no entry. idle and "" were never asked about.
			"both": measure(t0, 1, 1, 1, 0),
		}, nil
	}
	got, err := ComputeMeasures(obs, since, source)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"both", "h1", "h2", "h3", "o1", "o2", "o3", "silent"}; !slices.Equal(asked, want) {
		t.Errorf("source asked about %v, want %v (composed hints only, one entry per session)", asked, want)
	}
	wantHint := ArmMeasures{
		Sessions: 4, Measured: 3, WithEdit: 2, // silent is unmeasured, h3 never edited
		MedianReadsBeforeEdit: 3.5, MedianSecondsToEdit: 90, // medians of {2,5} and {60,120}
		EditAttempts: 6, FailedEdits: 2, FailedPerEdit: 2.0 / 6, // h3's failure counts though it never succeeded
	}
	wantHoldout := ArmMeasures{
		Sessions: 3, Measured: 3, WithEdit: 3,
		MedianReadsBeforeEdit: 6, MedianSecondsToEdit: 200,
		EditAttempts: 7, FailedEdits: 4, FailedPerEdit: 4.0 / 7,
	}
	if got.Hint != wantHint {
		t.Errorf("hint arm:\n got %+v\nwant %+v", got.Hint, wantHint)
	}
	if got.Holdout != wantHoldout {
		t.Errorf("holdout arm:\n got %+v\nwant %+v", got.Holdout, wantHoldout)
	}
	if got.Mixed != 1 {
		t.Errorf("mixed = %d, want the one session in both arms, counted in neither", got.Mixed)
	}
}

func TestComputeMeasures_NoSourceOrNoSessions(t *testing.T) {
	obs := []Observation{{SessionID: "h", Outcome: OutcomeEmitted, Emitted: []string{"X.Y"}}}
	got, err := ComputeMeasures(obs, time.Time{}, nil)
	if err != nil || got.Hint.Sessions != 1 || got.Hint.Measured != 0 || got.Hint.EditAttempts != 0 {
		t.Errorf("no source = %+v, %v; want the session counted and unmeasured", got, err)
	}
	called := false
	_, err = ComputeMeasures([]Observation{{SessionID: "n", Outcome: OutcomeNoop}}, time.Time{},
		func([]string, time.Time) (map[string]SessionMeasure, error) { called = true; return nil, nil })
	if err != nil || called {
		t.Errorf("asked the source about no sessions (called=%v, err=%v)", called, err)
	}
}

func TestComputeMeasures_SourceErrorSurfaces(t *testing.T) {
	boom := errors.New("boom")
	_, err := ComputeMeasures([]Observation{{SessionID: "h", Outcome: OutcomeEmitted}}, time.Time{},
		func([]string, time.Time) (map[string]SessionMeasure, error) { return nil, boom })
	if !errors.Is(err, boom) {
		t.Fatalf("err = %v, want the source's error", err)
	}
}

func TestMedian(t *testing.T) {
	for _, c := range []struct {
		in   []float64
		want float64
	}{
		{nil, 0}, {[]float64{7}, 7}, {[]float64{9, 1, 5}, 5}, {[]float64{4, 1, 3, 2}, 2.5},
	} {
		in := slices.Clone(c.in)
		if got := median(c.in); got != c.want {
			t.Errorf("median(%v) = %v, want %v", in, got, c.want)
		}
		if !slices.Equal(in, c.in) {
			t.Errorf("median reordered its input: %v became %v", in, c.in)
		}
	}
}

// An arm built so that the hint arm wins every measure by default, so each case
// spoils exactly one.
func gainsFixture(mutate func(hint, holdout *ArmMeasures)) Measures {
	m := Measures{
		Hint:    ArmMeasures{WithEdit: 25, MedianReadsBeforeEdit: 3, MedianSecondsToEdit: 60, EditAttempts: 40, FailedPerEdit: 0.1},
		Holdout: ArmMeasures{WithEdit: 25, MedianReadsBeforeEdit: 5, MedianSecondsToEdit: 100, EditAttempts: 40, FailedPerEdit: 0.2},
	}
	if mutate != nil {
		mutate(&m.Hint, &m.Holdout)
	}
	return m
}

func TestMeasures_Gains(t *testing.T) {
	for _, c := range []struct {
		name   string
		mutate func(hint, holdout *ArmMeasures)
		want   int
	}{
		{"hint better on all three", nil, 3},
		{"a tie in reads is no gain", func(h, o *ArmMeasures) { h.MedianReadsBeforeEdit = o.MedianReadsBeforeEdit }, 2},
		{"more reads is no gain", func(h, o *ArmMeasures) { h.MedianReadsBeforeEdit = 6 }, 2},
		{"a tie in time is no gain", func(h, o *ArmMeasures) { h.MedianSecondsToEdit = o.MedianSecondsToEdit }, 2},
		{"slower is no gain", func(h, o *ArmMeasures) { h.MedianSecondsToEdit = 101 }, 2},
		{"a tie in failures is no gain", func(h, o *ArmMeasures) { h.FailedPerEdit = o.FailedPerEdit }, 2},
		{"more failures is no gain", func(h, o *ArmMeasures) { h.FailedPerEdit = 0.3 }, 2},
		{"no edits in the hint arm leaves reads and time undefined", func(h, o *ArmMeasures) { h.WithEdit = 0 }, 1},
		{"no edits in the holdout arm leaves reads and time undefined", func(h, o *ArmMeasures) { o.WithEdit = 0 }, 1},
		{"no attempts in the hint arm leaves failures undefined", func(h, o *ArmMeasures) { h.EditAttempts, h.FailedPerEdit = 0, 0 }, 2},
		{"no attempts in the holdout arm leaves failures undefined", func(h, o *ArmMeasures) { o.EditAttempts, o.FailedPerEdit = 0, 0 }, 2},
		{"worse on everything", func(h, o *ArmMeasures) {
			h.MedianReadsBeforeEdit, h.MedianSecondsToEdit, h.FailedPerEdit = 9, 900, 0.9
		}, 0},
	} {
		if got := gainsFixture(c.mutate).Gains(); got != c.want {
			t.Errorf("%s: gains = %d, want %d", c.name, got, c.want)
		}
	}
}

// The rule, branch by branch and at each threshold's edge. Every case starts from
// a hint arm that wins no measure and follows 10 of 100 hints, so each is one
// change away from the verdict it names.
func TestDecide(t *testing.T) {
	losing := func(mutate func(hint, holdout *ArmMeasures)) Measures {
		return gainsFixture(func(h, o *ArmMeasures) {
			h.MedianReadsBeforeEdit, h.MedianSecondsToEdit, h.FailedPerEdit = 9, 900, 0.9
			if mutate != nil {
				mutate(h, o)
			}
		})
	}
	for _, c := range []struct {
		name         string
		m            Measures
		followed     int
		attributable int
		want         Verdict
		headline     string
	}{
		{
			"low follow-through and no gain: drop", losing(nil), 10, 100, VerdictDrop,
			"drop the hint path (rule: follow-through <20% and no outcome gain)",
		},
		{"follow-through of exactly 20% is not under it", losing(nil), 20, 100, VerdictKeep, "keep hints"},
		{
			"follow-through of 19 of 100 is under it", losing(nil), 19, 100, VerdictDrop,
			"drop the hint path (rule: follow-through <20% and no outcome gain)",
		},
		{"the floor is a share, not a count", losing(nil), 4, 20, VerdictKeep, "keep hints"},
		{
			"just under the floor on the smallest sample", losing(nil), 3, 20, VerdictDrop,
			"drop the hint path (rule: follow-through <20% and no outcome gain)",
		},
		{"high follow-through keeps the hints whatever the outcomes", losing(nil), 90, 100, VerdictKeep, "keep hints"},
		{
			"low follow-through with a gain on one measure is still no gain", losing(func(h, o *ArmMeasures) { h.MedianReadsBeforeEdit = 1 }),
			10, 100, VerdictDrop, "drop the hint path (rule: follow-through <20% and no outcome gain)",
		},
		{"low follow-through with a gain on two measures keeps the hints", losing(func(h, o *ArmMeasures) {
			h.MedianReadsBeforeEdit, h.FailedPerEdit = 1, 0.05
		}), 10, 100, VerdictKeep, "keep hints"},
		{"a gain on all three keeps them", gainsFixture(nil), 10, 100, VerdictKeep, "keep hints"},
		{
			"19 sessions with an edit in the hint arm is not enough", losing(func(h, o *ArmMeasures) { h.WithEdit = 19 }),
			10, 100, VerdictInsufficient, "not enough data (n<20 per arm)",
		},
		{
			"19 sessions with an edit in the holdout arm is not enough", losing(func(h, o *ArmMeasures) { o.WithEdit = 19 }),
			10, 100, VerdictInsufficient, "not enough data (n<20 per arm)",
		},
		{
			"20 in each arm is enough", losing(func(h, o *ArmMeasures) { h.WithEdit, o.WithEdit = 20, 20 }),
			10, 100, VerdictDrop, "drop the hint path (rule: follow-through <20% and no outcome gain)",
		},
		{"19 attributable hints is not enough", losing(nil), 0, 19, VerdictInsufficient, "not enough data (n<20 per arm)"},
		{
			"20 attributable hints is enough", losing(nil), 0, 20, VerdictDrop,
			"drop the hint path (rule: follow-through <20% and no outcome gain)",
		},
		{"no attributable hints at all", losing(nil), 0, 0, VerdictInsufficient, "not enough data (n<20 per arm)"},
		{"no sessions at all", Measures{}, 0, 0, VerdictInsufficient, "not enough data (n<20 per arm)"},
	} {
		d := Decide(c.m, c.followed, c.attributable)
		if d.Verdict != c.want || d.Headline != c.headline {
			t.Errorf("%s: %q (%s), want %q (%s)\n%s", c.name, d.Headline, d.Verdict, c.headline, c.want, d.Detail)
		}
		if d.Followed != c.followed || d.Attributable != c.attributable || d.Gained != c.m.Gains() {
			t.Errorf("%s: figures %+v do not echo the inputs", c.name, d)
		}
	}
}

// The detail line carries the figures a reader checks the verdict against, and the
// not-enough-data branch says what it was short of.
func TestDecide_Detail(t *testing.T) {
	d := Decide(gainsFixture(nil), 10, 100)
	for _, want := range []string{"follow-through 10 of 100 attributable hints (10.0%; floor 20%)", "better on 3 of 3 measures (needs 2)"} {
		if !strings.Contains(d.Detail, want) {
			t.Errorf("detail lacks %q: %s", want, d.Detail)
		}
	}
	d = Decide(gainsFixture(func(h, o *ArmMeasures) { h.WithEdit = 7 }), 10, 100)
	if want := "sessions with a successful edit: hint 7, holdout 25 (each needs 20); attributable hints: 100 (needs 20)"; d.Detail != want {
		t.Errorf("insufficient detail = %q, want %q", d.Detail, want)
	}
	// Just under the floor must not print as the floor itself: 39 of 200 is
	// 19.5%, which "%.0f" rounded to "20%" beside a "drop (<20%)" verdict.
	d = Decide(gainsFixture(func(h, o *ArmMeasures) { *h, *o = *o, *h }), 39, 200)
	if !strings.Contains(d.Detail, "(19.5%; floor 20%)") || d.Verdict != VerdictDrop {
		t.Errorf("39 of 200 must read 19.5%% and drop: %s (%s)", d.Detail, d.Verdict)
	}
}

// Follow-through is pooled over hosts, and only hints with an attributable call
// to judge by count either way.
func TestUptake_HintFollowThrough(t *testing.T) {
	u := Uptake{Hosts: []HostUptake{
		{
			Host: "claude-code", FollowThrough: FollowThrough{Consumed: 3, Unconsumed: 7, Unattributed: 5, RuleOnly: 2},
			Withheld: FollowThrough{Consumed: 9, Unconsumed: 1},
		},
		{Host: "codex", FollowThrough: FollowThrough{Consumed: 1, Unconsumed: 4, Unattributed: 9}},
	}}
	if followed, attributable := u.HintFollowThrough(); followed != 4 || attributable != 15 {
		t.Errorf("pooled = %d of %d, want 4 of 15 (the holdout arm is not the hint arm's)", followed, attributable)
	}
}
