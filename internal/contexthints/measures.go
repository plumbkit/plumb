package contexthints

// measures.go — the outcome half of the holdout experiment, and the decision
// rule it exists to serve (PLAN-573).
//
// Follow-through (uptake.go) says whether an agent named what a hint named. It
// cannot say whether the hint helped, and the owner's rule for keeping the hint
// path needs both:
//
//	If under 20% of emitted hints are followed AND the hint arm shows no gain on
//	the outcome measures, drop the hint path and unpin context_for_task.
//
// A session is in the hint arm when it was sent a composed hint and in the
// holdout arm when its hints were composed and withheld. The arm is fixed by the
// session id, so a session in both (holdout_percent changed mid-window) is
// mixed and counts in neither. Three measures compare the arms, each over the
// session's own tool calls from the window's start (stats.SessionOutcomes):
//
//   - reads before its first successful edit, median, over sessions that edited;
//   - failed edits per edit attempt, pooled over every measured session;
//   - wall time from its first call to its first successful edit, median, over
//     sessions that edited.
//
// The hint arm GAINS on a measure when it is strictly better than the holdout
// arm: fewer reads, a lower failure rate, a shorter time. A tie is no gain, and
// so is a measure one arm cannot supply.

import (
	"fmt"
	"slices"
	"sort"
	"time"
)

// The decision rule's constants. They are part of the rule, so they are
// constants, not configuration: a threshold that moves with the data it judges
// decides nothing.
const (
	// MinSessionsPerArm is the least evidence the medians need: each arm needs
	// this many sessions that made a successful edit. Below it the verdict is
	// "not enough data", whatever the figures say.
	MinSessionsPerArm = 20
	// MinAttributableHints is the least evidence follow-through needs: this many
	// emitted hints with an attributable later call to judge them by.
	MinAttributableHints = 20
	// FollowThroughFloorPercent is the follow-through the rule reads as use: fewer
	// than this share of attributable emitted hints followed is "under 20%".
	FollowThroughFloorPercent = 20
	// MinGainedMeasures is how many of the three measures the hint arm must win for
	// the rule to read it as a gain; with fewer there is "no gain".
	MinGainedMeasures = 2
	// MeasureCount is the number of outcome measures.
	MeasureCount = 3
)

// SessionMeasure is what one session's attributable tool calls say about its
// work, as stats.SessionOutcome measures it. Redeclared here so this package
// takes its calls from an injected source and never imports the stats store.
type SessionMeasure struct {
	FirstCall time.Time
	// FirstEdit is the first successful, non-preview edit; the zero time when
	// the session made none, and ReadsBeforeEdit is meaningful only when set.
	FirstEdit       time.Time
	ReadsBeforeEdit int
	// EditAttempts counts edit calls that errored or really edited, FailedEdits
	// the errored ones.
	EditAttempts int
	FailedEdits  int
}

// MeasureSource returns the measures of each session in sessions (a
// conversation id each) from the window's start, keyed by session. A session
// with no attributable call is absent.
type MeasureSource func(sessions []string, from time.Time) (map[string]SessionMeasure, error)

// ArmMeasures is one arm's outcome measures. Measures, ArmMeasures and
// Decision are plain values: safe to copy, never shared.
type ArmMeasures struct {
	// Sessions had a composed hint in this arm; Measured of them had an
	// attributable call, and WithEdit of those made a successful edit. A session
	// with no attributable call is unmeasured, never a session that did nothing.
	Sessions int `json:"sessions"`
	Measured int `json:"measured"`
	WithEdit int `json:"with_edit"`
	// MedianReadsBeforeEdit and MedianSecondsToEdit are over the WithEdit
	// sessions and are zero when there are none.
	MedianReadsBeforeEdit float64 `json:"median_reads_before_edit"`
	MedianSecondsToEdit   float64 `json:"median_seconds_to_edit"`
	// EditAttempts and FailedEdits are pooled over every measured session;
	// FailedPerEdit is their ratio, zero when there were no attempts.
	EditAttempts  int     `json:"edit_attempts"`
	FailedEdits   int     `json:"failed_edits"`
	FailedPerEdit float64 `json:"failed_per_edit"`
}

// Measures is both arms side by side.
type Measures struct {
	Hint    ArmMeasures `json:"hint"`
	Holdout ArmMeasures `json:"holdout"`
	// Mixed is sessions in both arms, counted in neither.
	Mixed int `json:"mixed"`
}

// ComputeMeasures assigns every session with a composed hint since the window's
// start to its arm and measures each through source, which may be nil (no
// session is then measured). Observations with no session id are skipped: such a
// session is never held out and could not be attributed a call.
func ComputeMeasures(obs []Observation, since time.Time, source MeasureSource) (Measures, error) {
	arm := map[string]*armSeen{}
	for _, o := range obs {
		if !o.Outcome.Composed() || o.SessionID == "" {
			continue
		}
		a := arm[o.SessionID]
		if a == nil {
			a = &armSeen{}
			arm[o.SessionID] = a
		}
		if o.Outcome == OutcomeWithheld {
			a.holdout = true
		} else {
			a.hint = true
		}
	}
	sessions := make([]string, 0, len(arm))
	for id := range arm {
		sessions = append(sessions, id)
	}
	sort.Strings(sessions)
	var measured map[string]SessionMeasure
	if source != nil && len(sessions) > 0 {
		var err error
		if measured, err = source(sessions, since); err != nil {
			return Measures{}, err
		}
	}
	var hint, holdout armFold
	var out Measures
	for _, id := range sessions {
		a := arm[id]
		var fold *armFold
		switch {
		case a.hint && a.holdout:
			out.Mixed++
			continue
		case a.hint:
			fold = &hint
		default:
			fold = &holdout
		}
		m, ok := measured[id]
		fold.add(m, ok)
	}
	out.Hint, out.Holdout = hint.result(), holdout.result()
	return out, nil
}

// armSeen is which arms a session's composed hints put it in.
type armSeen struct{ hint, holdout bool }

// armFold accumulates one arm's sessions.
type armFold struct {
	sessions, measured, withEdit int
	reads, seconds               []float64
	attempts, failed             int
}

func (f *armFold) add(m SessionMeasure, measured bool) {
	f.sessions++
	if !measured {
		return
	}
	f.measured++
	f.attempts += m.EditAttempts
	f.failed += m.FailedEdits
	if m.FirstEdit.IsZero() {
		return
	}
	f.withEdit++
	f.reads = append(f.reads, float64(m.ReadsBeforeEdit))
	f.seconds = append(f.seconds, m.FirstEdit.Sub(m.FirstCall).Seconds())
}

func (f *armFold) result() ArmMeasures {
	r := ArmMeasures{
		Sessions: f.sessions, Measured: f.measured, WithEdit: f.withEdit,
		MedianReadsBeforeEdit: median(f.reads), MedianSecondsToEdit: median(f.seconds),
		EditAttempts: f.attempts, FailedEdits: f.failed,
	}
	if f.attempts > 0 {
		r.FailedPerEdit = float64(f.failed) / float64(f.attempts)
	}
	return r
}

// median is the middle value, or the mean of the two middle ones; 0 for none.
func median(xs []float64) float64 {
	if len(xs) == 0 {
		return 0
	}
	s := slices.Clone(xs)
	slices.Sort(s)
	if n := len(s); n%2 == 0 {
		return (s[n/2-1] + s[n/2]) / 2
	}
	return s[len(s)/2]
}

// Verdict is what the decision rule concludes.
type Verdict string

const (
	VerdictKeep         Verdict = "keep"
	VerdictDrop         Verdict = "drop"
	VerdictInsufficient Verdict = "insufficient"
)

// Decision is the decision rule applied to one report.
type Decision struct {
	Verdict Verdict `json:"verdict"`
	// Headline is the verdict as one line; Detail is the figures behind it.
	Headline string `json:"headline"`
	Detail   string `json:"detail"`
	// Followed and Attributable are the hint arm's pooled follow-through: emitted
	// hints a later call named, of those with an attributable call to judge by.
	Followed     int `json:"followed"`
	Attributable int `json:"attributable"`
	// Gained is how many of the MeasureCount measures the hint arm won.
	Gained int `json:"gained"`
}

// Gains reports how many of the three measures the hint arm wins against the
// holdout arm. A measure counts only when both arms have the sample it is over,
// and only when the hint arm is strictly better.
func (m Measures) Gains() int {
	n := 0
	h, o := m.Hint, m.Holdout
	if h.WithEdit > 0 && o.WithEdit > 0 {
		if h.MedianReadsBeforeEdit < o.MedianReadsBeforeEdit {
			n++
		}
		if h.MedianSecondsToEdit < o.MedianSecondsToEdit {
			n++
		}
	}
	if h.EditAttempts > 0 && o.EditAttempts > 0 && h.FailedPerEdit < o.FailedPerEdit {
		n++
	}
	return n
}

// HintFollowThrough pools the emitted arm's consumption proxy over every host:
// the hints a later call named, and those with attributable calls to judge by.
// Unattributed and rule-only hints are evidence about nothing and are left out.
func (u Uptake) HintFollowThrough() (followed, attributable int) {
	for _, h := range u.Hosts {
		followed += h.Consumed
		attributable += h.Consumed + h.Unconsumed
	}
	return followed, attributable
}

// Decide applies the rule to a report's measures and pooled follow-through:
//
//   - not enough data when either arm has fewer than MinSessionsPerArm sessions
//     with a successful edit, or fewer than MinAttributableHints attributable
//     hints were sent: whatever the figures say, the rule does not act on them;
//   - otherwise drop when fewer than FollowThroughFloorPercent of attributable
//     hints were followed AND the hint arm won fewer than MinGainedMeasures of
//     the MeasureCount measures (Gains);
//   - otherwise keep.
func Decide(m Measures, followed, attributable int) Decision {
	d := Decision{Followed: followed, Attributable: attributable, Gained: m.Gains()}
	if m.Hint.WithEdit < MinSessionsPerArm || m.Holdout.WithEdit < MinSessionsPerArm || attributable < MinAttributableHints {
		d.Verdict = VerdictInsufficient
		d.Headline = fmt.Sprintf("not enough data (n<%d per arm)", MinSessionsPerArm)
		d.Detail = fmt.Sprintf("sessions with a successful edit: hint %d, holdout %d (each needs %d); attributable hints: %d (needs %d)",
			m.Hint.WithEdit, m.Holdout.WithEdit, MinSessionsPerArm, attributable, MinAttributableHints)
		return d
	}
	// Integer arithmetic, so a follow-through of exactly the floor is not under it.
	low := followed*100 < attributable*FollowThroughFloorPercent
	d.Detail = fmt.Sprintf("follow-through %d of %d attributable hints (%.1f%%; floor %d%%); hint arm better on %d of %d measures (needs %d)",
		followed, attributable, 100*float64(followed)/float64(attributable), FollowThroughFloorPercent, d.Gained, MeasureCount, MinGainedMeasures)
	if low && d.Gained < MinGainedMeasures {
		d.Verdict = VerdictDrop
		d.Headline = fmt.Sprintf("drop the hint path (rule: follow-through <%d%% and no outcome gain)", FollowThroughFloorPercent)
		return d
	}
	d.Verdict = VerdictKeep
	d.Headline = "keep hints"
	return d
}
