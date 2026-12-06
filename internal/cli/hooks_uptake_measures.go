package cli

// hooks_uptake_measures.go — the holdout's outcome comparison and verdict in
// `plumb hooks uptake` (PLAN-573). The measures and the rule live in
// internal/contexthints; this file feeds them from stats.db and lays them out.

import (
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/plumbkit/plumb/internal/contexthints"
	"github.com/plumbkit/plumb/internal/stats"
)

// statsMeasureSource feeds the outcome measures from the stats database. The
// two session types are converted, not copied field by field, so a field added
// to one and not the other fails to compile instead of arriving as a zero.
func statsMeasureSource(db *stats.DB) contexthints.MeasureSource {
	return func(sessions []string, from time.Time) (map[string]contexthints.SessionMeasure, error) {
		got, err := db.SessionOutcomes(sessions, from)
		if err != nil {
			return nil, err
		}
		out := make(map[string]contexthints.SessionMeasure, len(got))
		for id, o := range got {
			out[id] = contexthints.SessionMeasure(o)
		}
		return out, nil
	}
}

const (
	measureLabelWidth = 34
	measureCellWidth  = 14
)

// renderMeasures lays the two arms side by side and ends on the verdict. A
// measure an arm has no sample for prints "-", never a zero that reads as a
// result.
func renderMeasures(m contexthints.Measures, d contexthints.Decision) string {
	var b strings.Builder
	row := func(label, hint, holdout string) {
		fmt.Fprintf(&b, "    %-*s %*s %*s\n", measureLabelWidth, label, measureCellWidth, hint, measureCellWidth, holdout)
	}
	h, o := m.Hint, m.Holdout
	b.WriteString("\n  Outcomes, hint arm against holdout arm (each session's own plumb calls from the window's start):\n")
	row("", "hint", "holdout")
	row("sessions with a composed hint", strconv.Itoa(h.Sessions), strconv.Itoa(o.Sessions))
	row("measured (had an attributable call)", strconv.Itoa(h.Measured), strconv.Itoa(o.Measured))
	row("with a successful edit", strconv.Itoa(h.WithEdit), strconv.Itoa(o.WithEdit))
	row("reads before first edit (median)", armCell(h.WithEdit, fmt.Sprintf("%g", h.MedianReadsBeforeEdit)), armCell(o.WithEdit, fmt.Sprintf("%g", o.MedianReadsBeforeEdit)))
	row("failed edits per attempt", failedCell(h), failedCell(o))
	row("time to first edit (median)", armCell(h.WithEdit, medianTime(h.MedianSecondsToEdit)), armCell(o.WithEdit, medianTime(o.MedianSecondsToEdit)))
	if o.Sessions == 0 {
		b.WriteString("    No holdout sessions: set [context] holdout_percent to run the experiment.\n")
	}
	if m.Mixed > 0 {
		fmt.Fprintf(&b, "    %d session(s) were in both arms (holdout_percent changed mid-window) and are left out.\n", m.Mixed)
	}
	fmt.Fprintf(&b, "\n  Verdict: %s\n    %s\n", d.Headline, d.Detail)
	return b.String()
}

// armCell is a median, or "-" when no session in the arm had an edit to take it over.
func armCell(withEdit int, v string) string {
	if withEdit == 0 {
		return "-"
	}
	return v
}

// failedCell is the failed share of edit attempts and the counts behind it.
func failedCell(a contexthints.ArmMeasures) string {
	if a.EditAttempts == 0 {
		return "-"
	}
	return fmt.Sprintf("%.1f%% (%d/%d)", 100*a.FailedPerEdit, a.FailedEdits, a.EditAttempts)
}

// medianTime renders a median in seconds to the whole second: 45s, 2m00s, 1h02m.
func medianTime(seconds float64) string {
	d := time.Duration(seconds * float64(time.Second)).Round(time.Second)
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%ds", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%dm%02ds", int(d.Minutes()), int(d.Seconds())%60)
	}
	return fmt.Sprintf("%dh%02dm", int(d.Hours()), int(d.Minutes())%60)
}
