package cli

// stats_collisions_classify.go — the arithmetic behind `plumb stats collisions`:
// which recorded refusals were a file changing under an agent, and who changed it.
//
// Two questions are asked of each stale refusal, and the report keeps both
// because they disagree in a way that is the point of the command:
//
//  1. The windowed question, the one the plan's baseline used: in the six hours
//     before the refusal, did history.db record a write to that file by another
//     agent, only by this agent, or by nobody? It is cheap and needs only the
//     refusal's time, but it is a guess about WHEN, not about WHAT: a formatter,
//     git or an editor changes a file without leaving a row, so "only the agent's
//     own writes" overstates self-inflicted staleness.
//  2. The chain question: does the file's current content (the sha256 the
//     refusal text recorded) equal what the NEWEST recorded write left behind?
//     If so a plumb write produced it, and the row says whose. If not, something
//     plumb did not record changed the file after that write: outside plumb.
//     This is the live classifier's test (internal/tools/stale_chain.go) run
//     after the fact, with one difference: an old refusal does not say which
//     version the agent had read, so the chain is checked from the current
//     content back one step, not all the way to the agent's read.
//
// A refusal history cannot speak for (before its first row, or with no history
// at all) is "unknown", never "outside plumb".

import (
	"encoding/hex"
	"regexp"
	"slices"
	"time"

	"github.com/plumbkit/plumb/internal/history"
	"github.com/plumbkit/plumb/internal/stats"
)

const (
	// collisionWindow is the "prior six hours" of the plan's baseline.
	collisionWindow = 6 * time.Hour
	// collisionPageLimit bounds the rows read for one refusal's window. A window
	// that fills it is counted in collisionReport.Truncated rather than trusted.
	collisionPageLimit = 2000
)

// The refusal texts the classifier reads. They are matched against the text as
// it was RECORDED, so every wording plumb has used for these refusals stays
// listed: an old row must keep classifying after the wording moves.
var (
	// "has not been read in this daemon session" is the strict-mode wording; "never
	// read" an older one. "changed since you read" also matches "content has changed
	// since you read" (the sha wording) and strict mode's "has changed since you read".
	unreadRefusal = regexp.MustCompile(`has not been read|never read`)
	staleRefusal  = regexp.MustCompile(`modified since you read|changed on disk since you read|changed since you read`)
	refusalPath   = regexp.MustCompile(`"(/[^"]+)"`)
	refusalSHA    = regexp.MustCompile(`current\s+sha256:\s*([0-9a-f]{64})`)
	// recordedCause is the stable line the guards add since attribution shipped
	// ("  cause: peer — …"). Refusals recorded before that carry none. "touched" is
	// no longer written (a rewrite of the same bytes is accepted now) but stays
	// here, so the rows that carry it are still tallied.
	recordedCause = regexp.MustCompile(`(?m)^\s*cause: (peer|self|outside plumb|touched|unknown)\b`)
)

type staleMsgKind int

const (
	msgOther  staleMsgKind = iota // an unread_or_stale row in neither wording
	msgStale                      // the file changed after the agent read it
	msgUnread                     // strict mode: the agent never read it
)

func classifyStaleMsg(msg string) staleMsgKind {
	switch {
	case unreadRefusal.MatchString(msg):
		return msgUnread
	case staleRefusal.MatchString(msg):
		return msgStale
	}
	return msgOther
}

// windowGroup is the windowed answer to "who changed it".
type windowGroup int

const (
	groupPeer      windowGroup = iota // another agent's recorded write in the prior window
	groupOwn                          // recorded writes in the window, all the agent's own
	groupNone                         // no recorded write in the window
	groupNoHistory                    // history does not reach this refusal at all
	numGroups
)

// chainVerdict is the answer from the sha chain.
type chainVerdict int

const (
	verdictSelf     chainVerdict = iota // the agent's own recorded write is what is on disk
	verdictOutside                      // what is on disk is no recorded write's result
	verdictPeer                         // another agent's recorded write is what is on disk
	verdictUnproven                     // the refusal text carries no current sha256
	verdictUnknown                      // history cannot vouch for that moment
	numVerdicts
)

// collisionHistory is the slice of history.Reader the report reads, so a test can
// give it any history it likes. A nil *history.Reader satisfies it as an empty
// history.
type collisionHistory interface {
	Coverage() (history.Coverage, error)
	List(history.Filter) ([]history.Entry, error)
}

// peerDetail describes the peer-caused refusals, for the plan's breakdown.
type peerDetail struct {
	OtherConnection int // a write from a different plumb connection
	SameConnection  int // a parent or sub-agent on the refused agent's own connection
	Days            int // distinct UTC days with at least one
	MedianAge       time.Duration
	MaxAge          time.Duration
	ages            []time.Duration
	days            map[int64]struct{}
}

// collisionReport is everything the command prints.
type collisionReport struct {
	Since       time.Time // zero: every recorded refusal
	Coverage    history.Coverage
	Total       int
	Stale       int
	Unread      int
	Other       int
	PassedToken int // stale refusals whose call carried expected_mtime or expected_sha
	Truncated   int // stale refusals whose window filled collisionPageLimit
	// Cells counts each stale refusal once, by windowed group and chain verdict.
	Cells    [numGroups][numVerdicts]int
	Peer     peerDetail
	Recorded map[string]int // the cause line stamped at refusal time, since attribution shipped
}

// GroupTotal is the stale refusals in one windowed group.
func (r *collisionReport) GroupTotal(g windowGroup) int {
	n := 0
	for _, c := range r.Cells[g] {
		n += c
	}
	return n
}

// actorOf is the identity both sides of the comparison use: the logical agent
// when plumb stamped one (a shared connection), else the connection's session.
func actorOf(logicalAgent, sessionID string) string {
	if logicalAgent != "" {
		return logicalAgent
	}
	return sessionID
}

// buildCollisionReport classifies every refusal. An unreadable history aborts
// the report: a half-classified one would read as a measurement.
func buildCollisionReport(refs []stats.StaleRefusal, hist collisionHistory) (collisionReport, error) {
	cov, err := hist.Coverage()
	if err != nil {
		return collisionReport{}, err
	}
	rep := collisionReport{Coverage: cov, Recorded: map[string]int{}}
	rep.Peer.days = map[int64]struct{}{}
	for _, ref := range refs {
		rep.Total++
		if m := recordedCause.FindStringSubmatch(ref.Message); m != nil {
			rep.Recorded[m[1]]++
		}
		switch classifyStaleMsg(ref.Message) {
		case msgUnread:
			rep.Unread++
		case msgStale:
			rep.Stale++
			if ref.PassedToken {
				rep.PassedToken++
			}
			if err := rep.addStale(ref, hist); err != nil {
				return collisionReport{}, err
			}
		default:
			rep.Other++
		}
	}
	rep.Peer.finish()
	return rep, nil
}

// covers reports whether history.db has rows at or before at, the least it must
// have to say "nothing was recorded" about that moment.
func (r *collisionReport) covers(at time.Time) bool {
	return !r.Coverage.Empty() && !at.Before(r.Coverage.First)
}

func firstSubmatch(re *regexp.Regexp, s string) string {
	if m := re.FindStringSubmatch(s); m != nil {
		return m[1]
	}
	return ""
}

func (r *collisionReport) addStale(ref stats.StaleRefusal, hist collisionHistory) error {
	path, cur := firstSubmatch(refusalPath, ref.Message), firstSubmatch(refusalSHA, ref.Message)
	if !r.covers(ref.At) {
		r.Cells[groupNoHistory][verdictUnknown]++
		return nil
	}
	if path == "" {
		// The plan's baseline counted a refusal naming no path as "no recorded
		// write"; keep that, but the chain cannot be checked.
		r.Cells[groupNone][verdictUnproven]++
		return nil
	}
	window, newest, truncated, err := rowsAround(hist, path, ref.At)
	if err != nil {
		return err
	}
	if truncated {
		r.Truncated++
	}
	group, others := windowedGroup(ref, window)
	if group == groupPeer {
		r.Peer.add(ref, others)
	}
	verdict := chainVerdictFor(cur, newest, r.Coverage, ref.At, actorOf(ref.LogicalAgent, ref.SessionID))
	if verdict == verdictOutside && newest == nil {
		// No write to this path was ever recorded. That is "outside plumb" only if
		// history was recording this workspace at all; a project with history off
		// looks exactly the same, and must not be called an outsider's work. A refusal
		// that names no workspace cannot be checked, so it is unknown too.
		seen := false
		if ref.Workspace != "" {
			var err error
			if seen, err = workspaceRecorded(hist, ref.Workspace, ref.At); err != nil {
				return err
			}
		}
		if !seen {
			verdict = verdictUnknown
		}
	}
	r.Cells[group][verdict]++
	return nil
}

// workspaceRecorded reports whether history.db holds any row for the workspace at
// or before at.
func workspaceRecorded(hist collisionHistory, workspace string, at time.Time) (bool, error) {
	rows, err := hist.List(history.Filter{Workspace: workspace, Until: at.Add(time.Millisecond), Limit: 1})
	return len(rows) > 0, err
}

// rowsAround reads, for one path and one moment, the rows in the window before it
// (newest first) and the newest row at or before it, which is the window's first
// row when the window has one. truncated reports a window that filled the page.
func rowsAround(hist collisionHistory, path string, at time.Time) (window []history.Entry, newest *history.Entry, truncated bool, err error) {
	until := at.Add(time.Millisecond) // Filter.Until is exclusive; a row stamped at the refusal's own millisecond counts
	window, err = hist.List(history.Filter{All: true, File: path, Since: at.Add(-collisionWindow), Until: until, Limit: collisionPageLimit})
	if err != nil {
		return nil, nil, false, err
	}
	if len(window) > 0 {
		return window, &window[0], len(window) >= collisionPageLimit, nil
	}
	older, err := hist.List(history.Filter{All: true, File: path, Until: until, Limit: 1})
	if err != nil {
		return nil, nil, false, err
	}
	if len(older) > 0 {
		newest = &older[0]
	}
	return nil, newest, false, nil
}

// windowedGroup is the plan's definition. others are the window's rows by someone
// other than the refused agent, newest first.
func windowedGroup(ref stats.StaleRefusal, window []history.Entry) (g windowGroup, others []history.Entry) {
	me := actorOf(ref.LogicalAgent, ref.SessionID)
	for _, e := range window {
		if actorOf(e.LogicalAgent, e.SessionID) != me {
			others = append(others, e)
		}
	}
	switch {
	case len(others) > 0:
		return groupPeer, others
	case len(window) > 0:
		return groupOwn, nil
	}
	return groupNone, nil
}

// chainVerdictFor is the chain question for one refusal. newest is the newest
// recorded write to the path at or before the refusal (nil: none); cur is the
// sha256 the refusal recorded for the file as it then was.
func chainVerdictFor(cur string, newest *history.Entry, cov history.Coverage, at time.Time, me string) chainVerdict {
	if cov.Empty() || at.Before(cov.First) {
		return verdictUnknown
	}
	if cur == "" {
		return verdictUnproven
	}
	// A write the history dropped between the newest row and the refusal could be
	// what is on disk, so a mismatch proves nothing then. Only the latest drop is
	// recorded, so this catches that one and no earlier one. A history that never
	// dropped has the zero time, which sorts before every floor and so never counts.
	floor := cov.First
	if newest != nil {
		floor = newest.At
	}
	if !cov.LastDrop.Before(floor) && !cov.LastDrop.After(at) {
		return verdictUnknown
	}
	if newest == nil || hex.EncodeToString(newest.AfterSHA) != cur {
		return verdictOutside
	}
	if actorOf(newest.LogicalAgent, newest.SessionID) == me {
		return verdictSelf
	}
	return verdictPeer
}

// add records one peer-caused refusal: how old the newest peer write was, and
// whether the peer shared the refused agent's connection (a parent or sub-agent)
// or was on another.
func (p *peerDetail) add(ref stats.StaleRefusal, others []history.Entry) {
	p.ages = append(p.ages, ref.At.Sub(others[0].At))
	p.days[ref.At.UnixMilli()/86_400_000] = struct{}{}
	if slices.ContainsFunc(others, func(e history.Entry) bool { return e.SessionID != ref.SessionID }) {
		p.OtherConnection++
	} else {
		p.SameConnection++
	}
}

func (p *peerDetail) finish() {
	p.Days = len(p.days)
	if len(p.ages) == 0 {
		return
	}
	sorted := slices.Clone(p.ages)
	slices.Sort(sorted)
	p.MaxAge = sorted[len(sorted)-1]
	mid := len(sorted) / 2
	if len(sorted)%2 == 1 {
		p.MedianAge = sorted[mid]
	} else {
		p.MedianAge = (sorted[mid-1] + sorted[mid]) / 2
	}
}
