package tools

// session_start_episodic.go — the "Last session" block, attributed.
//
// The summary shown is the caller's own newest when it has one: each agent on a
// connection several agents share idles into a summary of its own, and a
// conversation's subagents are summarised with it. Failing that it is the newest
// any other session left in the workspace. It is the caller's own only when the
// agent that produced it is the caller or a session the caller provably resumed.
// Saying "your" for anything else told a brand-new conversation that another
// session's three-week-old, uncommitted work was its own.

import (
	"context"
	"fmt"
	"strings"
	"time"
)

// EpisodicSummary is one session's generated activity summary as session_start
// shows it.
type EpisodicSummary struct {
	// Activity is what the session did, as a predicate with no subject:
	// "modified `a.go` (1 write) and looked at `Foo`."
	Activity string
	// SessionName is the producing session's display name; "" when unknown.
	SessionName string
	// At is when the summary was generated; zero when unknown.
	At time.Time
	// Mine reports that the producing session is the caller itself or one it
	// provably resumed. Only then is the summary worded as the caller's own.
	Mine bool
}

// WithEpisodic wires a per-caller accessor for the most recent episodic summary
// of a workspace, surfaced as a "Last session" block. fn receives the call's
// ctx, so it can decide whether the summary is the caller's own. Nil-safe:
// unset, or returning ok=false, omits the block.
func (t *SessionStart) WithEpisodic(fn func(ctx context.Context, ws string) (EpisodicSummary, bool)) *SessionStart {
	t.episodicFor = fn
	return t
}

// bindEpisodic binds the episodic accessor on a per-call copy to the caller in
// ctx. Run from forCall only, with the PER-CALL ctx, like the self accessors and
// the mailbox: whether a summary is "yours" is an identity claim, and a
// session_id the call merely typed is not an identity (see execute).
func (t *SessionStart) bindEpisodic(ctx context.Context) {
	if fn := t.episodicFor; fn != nil {
		t.episodicFn = func(ws string) (EpisodicSummary, bool) { return fn(ctx, ws) }
	}
}

// writeSessionEpisodic appends a compact "Last session" block summarising the
// most recent idle session's activity in the workspace, when one is available.
func (t *SessionStart) writeSessionEpisodic(sb *strings.Builder, ws string) {
	if t.episodicFn == nil {
		return
	}
	e, ok := t.episodicFn(ws)
	if !ok || e.Activity == "" {
		return
	}
	caller := ""
	if t.selfName != nil {
		caller = t.selfName()
	}
	sb.WriteString("\n## Last session\n\n")
	sb.WriteString(renderEpisodicSummary(e, caller, time.Now()))
	sb.WriteString("\n")
}

// renderEpisodicSummary words a summary for the caller named caller. Only the
// caller's own session is "your"; another is named, with its age, so the agent
// does not take that session's work (often uncommitted files) for its own.
//
// A session that shares the caller's name without being provably the caller's
// is said to be exactly that. A conversation that comes back after a daemon
// restart can keep its name but not its session ID, so a matching name is a
// strong hint, yet names are display labels and recur, so it is not proof.
func renderEpisodicSummary(e EpisodicSummary, caller string, now time.Time) string {
	age := episodicAge(e.At, now)
	if e.Mine {
		if age == "" {
			return "In your last session you " + e.Activity
		}
		return fmt.Sprintf("In your last session, %s, you %s", age, e.Activity)
	}
	when := ""
	if age != "" {
		when = " (" + age + ")"
	}
	switch {
	case e.SessionName != "" && e.SessionName == caller:
		return fmt.Sprintf("A session also named %s%s %s It may have been you, but plumb cannot confirm it.",
			e.SessionName, when, e.Activity)
	case e.SessionName != "":
		return fmt.Sprintf("Session %s%s, not you, %s", e.SessionName, when, e.Activity)
	default:
		return fmt.Sprintf("Another session%s, not you, %s", when, e.Activity)
	}
}

// episodicAge is a coarse "N units ago" for t, or "" when t is unknown.
func episodicAge(t, now time.Time) string {
	if t.IsZero() {
		return ""
	}
	d := now.Sub(t)
	switch {
	case d < time.Minute:
		return "just now"
	case d < time.Hour:
		return agoUnit(int(d/time.Minute), "minute")
	case d < 48*time.Hour:
		return agoUnit(int(d/time.Hour), "hour")
	default:
		return agoUnit(int(d/(24*time.Hour)), "day")
	}
}

func agoUnit(n int, unit string) string {
	if n == 1 {
		return "1 " + unit + " ago"
	}
	return fmt.Sprintf("%d %ss ago", n, unit)
}
