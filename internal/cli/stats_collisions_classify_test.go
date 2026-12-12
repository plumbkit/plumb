package cli

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/plumbkit/plumb/internal/history"
	"github.com/plumbkit/plumb/internal/stats"
)

// fakeCollisionHistory answers the report's two queries from a fixed row set,
// honouring the Filter fields the report uses exactly as history.Reader does:
// newest first, Since inclusive, Until exclusive, Limit, and File matched by
// absolute path or Workspace by root.
type fakeCollisionHistory struct {
	cov     history.Coverage
	rows    []history.Entry
	covErr  error
	listErr error
	lists   int
}

func (f *fakeCollisionHistory) Coverage() (history.Coverage, error) { return f.cov, f.covErr }

func (f *fakeCollisionHistory) List(fl history.Filter) ([]history.Entry, error) {
	f.lists++
	if f.listErr != nil {
		return nil, f.listErr
	}
	var out []history.Entry
	for _, e := range f.rows {
		switch {
		case fl.File != "" && e.Path != fl.File:
		case fl.Workspace != "" && !fl.All && e.Workspace != fl.Workspace:
		case !fl.Since.IsZero() && e.At.Before(fl.Since):
		case !fl.Until.IsZero() && !e.At.Before(fl.Until):
		default:
			out = append(out, e)
		}
	}
	slices.SortFunc(out, func(a, b history.Entry) int { return b.At.Compare(a.At) })
	if fl.Limit > 0 && len(out) > fl.Limit {
		out = out[:fl.Limit]
	}
	return out, nil
}

const (
	collisionWS   = "/work/proj"
	collisionFile = "/work/proj/main.go"
)

var t0 = time.Date(2026, 10, 15, 12, 0, 0, 0, time.UTC) // the moment of the refusal in these scenarios

func shaBytes(content string) []byte { s := sha256.Sum256([]byte(content)); return s[:] }
func shaHex(content string) string   { return hex.EncodeToString(shaBytes(content)) }

// wrote is one recorded write to collisionFile, ago before t0, by the given
// connection and (optionally) logical agent, leaving content behind.
func wrote(ago time.Duration, session, agent, content string) history.Entry {
	return history.Entry{
		Path: collisionFile, Workspace: collisionWS, At: t0.Add(-ago),
		SessionID: session, LogicalAgent: agent, AfterSHA: shaBytes(content), Tool: "edit_file",
	}
}

// mtimeMsg and shaMsg are the two refusal wordings plumb has recorded for a file
// that changed, each with the current sha256 line.
func mtimeMsg(path, cur string) string {
	return fmt.Sprintf("edit_file: file %q was modified since you read it\n  expected_mtime: 2026-10-15T11:00:00Z\n  current mtime:  2026-10-15T11:59:00Z\n  current sha256: %s\n  Re-read the file and try again\n", path, cur)
}

func shaMsg(path, expected, cur string) string {
	return fmt.Sprintf("edit_file: file %q content has changed since you read it\n  expected sha256: %s\n  current  sha256: %s\n  Re-read the file and try again\n", path, expected, cur)
}

func refusal(session, agent, msg string) stats.StaleRefusal {
	return stats.StaleRefusal{At: t0, SessionID: session, LogicalAgent: agent, Workspace: collisionWS, Tool: "edit_file", Message: msg}
}

// covered is a history that has been recording since long before t0 (and so can
// vouch for the whole of every scenario here).
func covered(rows ...history.Entry) *fakeCollisionHistory {
	return &fakeCollisionHistory{cov: history.Coverage{First: t0.Add(-72 * time.Hour)}, rows: rows}
}

// onlyCell fails unless the report counted exactly one stale refusal, in the
// given cell, so a scenario cannot pass by landing somewhere else too.
func onlyCell(t *testing.T, rep collisionReport, g windowGroup, v chainVerdict) {
	t.Helper()
	total := 0
	for gi := range numGroups {
		for vi := range numVerdicts {
			total += rep.Cells[gi][vi]
		}
	}
	if rep.Cells[g][v] != 1 || total != 1 {
		t.Fatalf("cells = %v, want exactly one refusal at group %d verdict %d", rep.Cells, g, v)
	}
}

func buildReport(t *testing.T, h collisionHistory, refs ...stats.StaleRefusal) collisionReport {
	t.Helper()
	rep, err := buildCollisionReport(refs, h)
	if err != nil {
		t.Fatalf("buildCollisionReport: %v", err)
	}
	return rep
}

func TestClassifyStaleMsg(t *testing.T) {
	for _, tc := range []struct {
		name, msg string
		want      staleMsgKind
	}{
		{"mtime wording", mtimeMsg(collisionFile, shaHex("x")), msgStale},
		{"sha wording", shaMsg(collisionFile, shaHex("a"), shaHex("b")), msgStale},
		{"overwrite guard", `write_file: "/f" changed on disk since you read it this session`, msgStale},
		{"strict, changed", `edit_file: strict mode — "/f" changed since you read it`, msgStale},
		{"strict, never read", `edit_file: strict mode — "/f" has not been read in this daemon session`, msgUnread},
		{"an older never-read wording", `file was never read`, msgUnread},
		{"neither", `something else entirely`, msgOther},
		// The unread wording wins when both could match, as in the plan's script.
		{"both", `has not been read; modified since you read it`, msgUnread},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := classifyStaleMsg(tc.msg); got != tc.want {
				t.Errorf("classifyStaleMsg = %d, want %d", got, tc.want)
			}
		})
	}
}

// Each scenario places one stale refusal and says which cell it must land in.
// The scenarios come in pairs that differ in one fact, so a classifier that
// ignored that fact would fail one of them.
func TestBuildCollisionReport_Scenarios(t *testing.T) {
	cur := shaHex("current")
	for _, tc := range []struct {
		name  string
		hist  *fakeCollisionHistory
		ref   stats.StaleRefusal
		group windowGroup
		verd  chainVerdict
	}{
		{
			name:  "a peer's write in the window that is on disk",
			hist:  covered(wrote(20*time.Minute, "other-conn", "", "current")),
			ref:   refusal("me", "", mtimeMsg(collisionFile, cur)),
			group: groupPeer, verd: verdictPeer,
		},
		{
			name:  "control: the same peer write, then a formatter changed it again",
			hist:  covered(wrote(20*time.Minute, "other-conn", "", "peer content")),
			ref:   refusal("me", "", mtimeMsg(collisionFile, cur)),
			group: groupPeer, verd: verdictOutside,
		},
		{
			name:  "the agent's own write that is on disk",
			hist:  covered(wrote(10*time.Minute, "me", "", "current")),
			ref:   refusal("me", "", mtimeMsg(collisionFile, cur)),
			group: groupOwn, verd: verdictSelf,
		},
		{
			name:  "control: the agent's own write, then git or a formatter changed the file",
			hist:  covered(wrote(10*time.Minute, "me", "", "own content")),
			ref:   refusal("me", "", mtimeMsg(collisionFile, cur)),
			group: groupOwn, verd: verdictOutside,
		},
		{
			name: "no write ever recorded for the path, in a workspace history does record",
			hist: func() *fakeCollisionHistory {
				h := covered()
				h.rows = []history.Entry{{Path: "/work/proj/other.go", Workspace: collisionWS, At: t0.Add(-48 * time.Hour), SessionID: "x"}}
				return h
			}(),
			ref:   refusal("me", "", mtimeMsg(collisionFile, cur)),
			group: groupNone, verd: verdictOutside,
		},
		{
			name:  "control: the same, but history never recorded that workspace (it may have been off)",
			hist:  covered(),
			ref:   refusal("me", "", mtimeMsg(collisionFile, cur)),
			group: groupNone, verd: verdictUnknown,
		},
		{
			name: "control: history recorded only OTHER workspaces, so this one may have been off",
			hist: func() *fakeCollisionHistory {
				h := covered()
				h.rows = []history.Entry{{Path: "/other/proj/x.go", Workspace: "/other/proj", At: t0.Add(-48 * time.Hour), SessionID: "x"}}
				return h
			}(),
			ref:   refusal("me", "", mtimeMsg(collisionFile, cur)),
			group: groupNone, verd: verdictUnknown,
		},
		{
			// The chain reads the NEWEST row, not the oldest the window holds.
			name:  "a peer's older write, then the agent's own newer one that is on disk",
			hist:  covered(wrote(3*time.Hour, "other-conn", "", "older"), wrote(10*time.Minute, "me", "", "current")),
			ref:   refusal("me", "", mtimeMsg(collisionFile, cur)),
			group: groupPeer, verd: verdictSelf,
		},
		{
			name:  "a write stamped at the refusal's own millisecond is in the window",
			hist:  covered(wrote(0, "other-conn", "", "current")),
			ref:   refusal("me", "", mtimeMsg(collisionFile, cur)),
			group: groupPeer, verd: verdictPeer,
		},
		{
			name: "control: the same refusal naming no workspace cannot be checked, so it is unknown",
			hist: func() *fakeCollisionHistory {
				h := covered()
				h.rows = []history.Entry{{Path: "/work/proj/other.go", Workspace: collisionWS, At: t0.Add(-48 * time.Hour), SessionID: "x"}}
				return h
			}(),
			ref: func() stats.StaleRefusal {
				r := refusal("me", "", mtimeMsg(collisionFile, cur))
				r.Workspace = ""
				return r
			}(),
			group: groupNone, verd: verdictUnknown,
		},
		{
			// The path HAS a recorded write, under another root than the refusal's
			// workspace, and it is not what is on disk: the chain is broken whether or
			// not the refusal's own workspace ever recorded anything.
			name:  "a recorded write under another root that is not what is on disk is outside plumb",
			hist:  covered(history.Entry{Path: collisionFile, Workspace: "/elsewhere", At: t0.Add(-10 * time.Minute), SessionID: "me", AfterSHA: shaBytes("own content")}),
			ref:   refusal("me", "", mtimeMsg(collisionFile, cur)),
			group: groupOwn, verd: verdictOutside,
		},
		{
			name:  "a refusal at the very instant of history's first row is covered",
			hist:  &fakeCollisionHistory{cov: history.Coverage{First: t0}, rows: []history.Entry{{Path: "/work/proj/other.go", Workspace: collisionWS, At: t0, SessionID: "x"}}},
			ref:   refusal("me", "", mtimeMsg(collisionFile, cur)),
			group: groupNone, verd: verdictOutside,
		},
		{
			name:  "control: a refusal a millisecond before history's first row is not",
			hist:  &fakeCollisionHistory{cov: history.Coverage{First: t0.Add(time.Millisecond)}, rows: []history.Entry{{Path: "/work/proj/other.go", Workspace: collisionWS, At: t0.Add(time.Millisecond), SessionID: "x"}}},
			ref:   refusal("me", "", mtimeMsg(collisionFile, cur)),
			group: groupNoHistory, verd: verdictUnknown,
		},
		{
			name:  "a peer's write older than the window that is on disk is peer by the chain only",
			hist:  covered(wrote(8*time.Hour, "other-conn", "", "current")),
			ref:   refusal("me", "", mtimeMsg(collisionFile, cur)),
			group: groupNone, verd: verdictPeer,
		},
		{
			name:  "control: the same write inside the window is peer by both",
			hist:  covered(wrote(5*time.Hour, "other-conn", "", "current")),
			ref:   refusal("me", "", mtimeMsg(collisionFile, cur)),
			group: groupPeer, verd: verdictPeer,
		},
		{
			name:  "a refusal text with no current sha cannot be proven either way",
			hist:  covered(wrote(10*time.Minute, "me", "", "current")),
			ref:   refusal("me", "", `edit_file: file "/work/proj/main.go" was modified since you read it`),
			group: groupOwn, verd: verdictUnproven,
		},
		{
			name:  "control: an expected sha256 line is not the current one",
			hist:  covered(wrote(10*time.Minute, "me", "", "current")),
			ref:   refusal("me", "", fmt.Sprintf("edit_file: file %q content has changed since you read it\n  expected sha256: %s\n", collisionFile, cur)),
			group: groupOwn, verd: verdictUnproven,
		},
		{
			name:  "the sha-wording refusal reads its current sha too",
			hist:  covered(wrote(10*time.Minute, "me", "", "current")),
			ref:   refusal("me", "", shaMsg(collisionFile, shaHex("read"), cur)),
			group: groupOwn, verd: verdictSelf,
		},
		{
			name:  "a refusal before history's first row is not classifiable, and not outside plumb",
			hist:  &fakeCollisionHistory{cov: history.Coverage{First: t0.Add(time.Hour)}, rows: []history.Entry{wrote(-time.Hour, "x", "", "later")}},
			ref:   refusal("me", "", mtimeMsg(collisionFile, cur)),
			group: groupNoHistory, verd: verdictUnknown,
		},
		{
			name: "control: the same refusal once history had started",
			hist: &fakeCollisionHistory{cov: history.Coverage{First: t0.Add(-time.Hour)}, rows: []history.Entry{
				{Path: "/work/proj/other.go", Workspace: collisionWS, At: t0.Add(-30 * time.Minute), SessionID: "x"},
			}},
			ref:   refusal("me", "", mtimeMsg(collisionFile, cur)),
			group: groupNone, verd: verdictOutside,
		},
		{
			name:  "an empty history is unknown for every refusal",
			hist:  &fakeCollisionHistory{},
			ref:   refusal("me", "", mtimeMsg(collisionFile, cur)),
			group: groupNoHistory, verd: verdictUnknown,
		},
		{
			name: "a write the history dropped after the newest row makes a mismatch unknown",
			hist: func() *fakeCollisionHistory {
				h := covered(wrote(30*time.Minute, "me", "", "own content"))
				h.cov.LastDrop = t0.Add(-10 * time.Minute)
				return h
			}(),
			ref:   refusal("me", "", mtimeMsg(collisionFile, cur)),
			group: groupOwn, verd: verdictUnknown,
		},
		{
			name: "control: a drop BEFORE the newest row cannot hide the write that is on disk",
			hist: func() *fakeCollisionHistory {
				h := covered(wrote(30*time.Minute, "me", "", "own content"))
				h.cov.LastDrop = t0.Add(-2 * time.Hour)
				return h
			}(),
			ref:   refusal("me", "", mtimeMsg(collisionFile, cur)),
			group: groupOwn, verd: verdictOutside,
		},
		{
			name: "a drop after the refusal says nothing about it",
			hist: func() *fakeCollisionHistory {
				h := covered(wrote(30*time.Minute, "me", "", "own content"))
				h.cov.LastDrop = t0.Add(time.Hour)
				return h
			}(),
			ref:   refusal("me", "", mtimeMsg(collisionFile, cur)),
			group: groupOwn, verd: verdictOutside,
		},
		{
			name:  "a refusal naming no path is none, and unproven",
			hist:  covered(wrote(10*time.Minute, "me", "", "current")),
			ref:   refusal("me", "", "edit_file: the file changed since you read it"),
			group: groupNone, verd: verdictUnproven,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rep := buildReport(t, tc.hist, tc.ref)
			onlyCell(t, rep, tc.group, tc.verd)
			if rep.Stale != 1 || rep.Total != 1 {
				t.Errorf("Total=%d Stale=%d, want 1 and 1", rep.Total, rep.Stale)
			}
		})
	}
}

// The windowed group compares identities the way the plan's script did: the
// logical agent when plumb stamped one, else the connection's session.
func TestBuildCollisionReport_Identity(t *testing.T) {
	cur := shaHex("current")
	ref := func(session, agent string) stats.StaleRefusal {
		return refusal(session, agent, mtimeMsg(collisionFile, cur))
	}

	t.Run("a different agent on the SAME connection is a peer, a parent or sub-agent", func(t *testing.T) {
		rep := buildReport(t, covered(wrote(5*time.Minute, "conn", "sub-agent", "current")), ref("conn", "parent"))
		onlyCell(t, rep, groupPeer, verdictPeer)
		if rep.Peer.SameConnection != 1 || rep.Peer.OtherConnection != 0 {
			t.Errorf("peer detail = %+v, want one same-connection peer", rep.Peer)
		}
	})
	t.Run("control: the same agent id on another connection is still itself", func(t *testing.T) {
		rep := buildReport(t, covered(wrote(5*time.Minute, "other-conn", "parent", "current")), ref("conn", "parent"))
		onlyCell(t, rep, groupOwn, verdictSelf)
	})
	t.Run("a window with a sub-agent AND another connection counts as another connection", func(t *testing.T) {
		rep := buildReport(t, covered(
			wrote(5*time.Minute, "conn", "sub-agent", "current"),
			wrote(20*time.Minute, "other-conn", "", "older"),
		), ref("conn", "parent"))
		onlyCell(t, rep, groupPeer, verdictPeer)
		if rep.Peer.OtherConnection != 1 || rep.Peer.SameConnection != 0 {
			t.Errorf("peer detail = %+v, want one other-connection peer", rep.Peer)
		}
	})
	t.Run("an unstamped refusal compares sessions", func(t *testing.T) {
		rep := buildReport(t, covered(wrote(5*time.Minute, "conn-a", "", "current")), ref("conn-b", ""))
		onlyCell(t, rep, groupPeer, verdictPeer)
		if rep.Peer.OtherConnection != 1 {
			t.Errorf("peer detail = %+v, want one other-connection peer", rep.Peer)
		}
	})
}

// Peer detail is the plan's 23-on-another-connection, 8-on-the-same, days,
// median and max.
func TestBuildCollisionReport_PeerDetail(t *testing.T) {
	cur := shaHex("current")
	var refs []stats.StaleRefusal
	var rows []history.Entry
	// add places a refusal at `at` and a peer's write `ago` before it.
	add := func(at time.Time, ago time.Duration, refSession, refAgent, wrSession, wrAgent string) {
		r := refusal(refSession, refAgent, mtimeMsg(collisionFile, cur))
		r.At = at
		refs = append(refs, r)
		rows = append(rows, history.Entry{
			Path: collisionFile, Workspace: collisionWS, At: at.Add(-ago),
			SessionID: wrSession, LogicalAgent: wrAgent, AfterSHA: shaBytes("current"),
		})
	}
	add(t0, 10*time.Minute, "a", "", "b", "")                                 // another connection
	add(t0.Add(time.Hour), 20*time.Minute, "a", "", "b", "")                  // another connection, same day
	add(t0.AddDate(0, 0, 1), 40*time.Minute, "conn", "parent", "conn", "sub") // a sub-agent on the refused agent's own connection

	rep := buildReport(t, covered(rows...), refs...)
	p := rep.Peer
	if p.OtherConnection != 2 || p.SameConnection != 1 {
		t.Errorf("connections = %d other, %d same; want 2 and 1", p.OtherConnection, p.SameConnection)
	}
	if p.Days != 2 {
		t.Errorf("days = %d, want 2", p.Days)
	}
	if p.MedianAge != 20*time.Minute || p.MaxAge != 40*time.Minute {
		t.Errorf("median %v max %v, want 20m and 40m", p.MedianAge, p.MaxAge)
	}
	if rep.GroupTotal(groupPeer) != 3 {
		t.Errorf("peer total = %d, want 3", rep.GroupTotal(groupPeer))
	}
}

func TestPeerDetail_MedianOfAnEvenCountIsTheMeanOfTheMiddlePair(t *testing.T) {
	p := peerDetail{ages: []time.Duration{10 * time.Minute, 40 * time.Minute, 20 * time.Minute, 30 * time.Minute}, days: map[int64]struct{}{}}
	p.finish()
	if p.MedianAge != 25*time.Minute || p.MaxAge != 40*time.Minute {
		t.Errorf("median %v max %v, want 25m and 40m", p.MedianAge, p.MaxAge)
	}
	var none peerDetail
	none.days = map[int64]struct{}{}
	none.finish() // no peers: no panic, zero ages
	if none.MedianAge != 0 || none.MaxAge != 0 || none.Days != 0 {
		t.Errorf("empty peer detail = %+v", none)
	}
}

// The other classes of refusal are counted, not classified, and stay out of the
// stale cells.
func TestBuildCollisionReport_Totals(t *testing.T) {
	cur := shaHex("current")
	stale := refusal("me", "", mtimeMsg(collisionFile, cur))
	stale.PassedToken = true
	unread := refusal("me", "", `edit_file: strict mode — "/work/proj/main.go" has not been read in this daemon session`)
	other := refusal("me", "", "edit_file: unrelated refusal wording")
	rep := buildReport(t, covered(wrote(time.Minute, "me", "", "current")), stale, unread, other, stale)
	if rep.Total != 4 || rep.Stale != 2 || rep.Unread != 1 || rep.Other != 1 || rep.PassedToken != 2 {
		t.Errorf("totals = %+v", rep)
	}
	if n := rep.GroupTotal(groupOwn); n != 2 {
		t.Errorf("only the stale refusals reach the cells; own = %d, want 2", n)
	}
}

// The control the plan asks for: against an empty history the peer count is 0 and
// there is no error, and nothing is called outside plumb.
func TestBuildCollisionReport_EmptyHistory(t *testing.T) {
	cur := shaHex("current")
	refs := make([]stats.StaleRefusal, 0, 5)
	for range 5 {
		refs = append(refs, refusal("me", "", mtimeMsg(collisionFile, cur)))
	}
	rep, err := buildCollisionReport(refs, &fakeCollisionHistory{})
	if err != nil {
		t.Fatalf("an empty history is not an error: %v", err)
	}
	if rep.Stale != 5 || rep.GroupTotal(groupPeer) != 0 {
		t.Fatalf("stale=%d peer=%d, want 5 and 0", rep.Stale, rep.GroupTotal(groupPeer))
	}
	for g := range numGroups {
		if rep.Cells[g][verdictOutside] != 0 || rep.Cells[g][verdictSelf] != 0 {
			t.Errorf("an empty history proved something in group %d: %v", g, rep.Cells[g])
		}
	}
	if rep.Cells[groupNoHistory][verdictUnknown] != 5 {
		t.Errorf("every refusal must be unknown: %v", rep.Cells)
	}
	// Positive control: the same refusals against a history that holds a peer's
	// write do count a peer, so the zero above is the empty history's doing.
	rep = buildReport(t, covered(wrote(time.Minute, "other", "", "current")), refs[0])
	if rep.GroupTotal(groupPeer) != 1 {
		t.Fatalf("control: a peer write was not counted: %v", rep.Cells)
	}
}

func TestBuildCollisionReport_Truncated(t *testing.T) {
	cur := shaHex("current")
	h := covered()
	for i := range collisionPageLimit {
		h.rows = append(h.rows, history.Entry{Path: collisionFile, Workspace: collisionWS, At: t0.Add(-time.Duration(i+1) * time.Second), SessionID: "me", AfterSHA: shaBytes("x")})
	}
	rep := buildReport(t, h, refusal("me", "", mtimeMsg(collisionFile, cur)))
	if rep.Truncated != 1 {
		t.Errorf("a window that fills the page must be counted as truncated, got %d", rep.Truncated)
	}
	// Control: one row fewer fits the page.
	h.rows = h.rows[1:]
	if rep = buildReport(t, h, refusal("me", "", mtimeMsg(collisionFile, cur))); rep.Truncated != 0 {
		t.Errorf("control: a window within the page was marked truncated")
	}
}

func TestBuildCollisionReport_RecordedCauses(t *testing.T) {
	cur := shaHex("current")
	withCause := func(c string) stats.StaleRefusal {
		return refusal("me", "", mtimeMsg(collisionFile, cur)+"  cause: "+c+" — detail\n")
	}
	// "touched" is a word the guards no longer write; rows that carry it stay readable.
	// The last row was recorded before attribution: no cause line.
	rep := buildReport(t, covered(), withCause("peer"), withCause("peer"), withCause("outside plumb"), withCause("unknown (history off)"),
		withCause("touched"), refusal("me", "", mtimeMsg(collisionFile, cur)))
	want := map[string]int{"peer": 2, "outside plumb": 1, "unknown": 1, "touched": 1}
	for k, v := range want {
		if rep.Recorded[k] != v {
			t.Errorf("recorded[%q] = %d, want %d (%v)", k, rep.Recorded[k], v, rep.Recorded)
		}
	}
	if len(rep.Recorded) != len(want) {
		t.Errorf("recorded = %v; a refusal with no cause line must not be tallied", rep.Recorded)
	}
	// A cause word in the middle of a line, such as in a file name, is not a cause.
	if rep := buildReport(t, covered(), refusal("me", "", `edit_file: file "/x/cause: peer.go" was modified since you read it`)); len(rep.Recorded) != 0 {
		t.Errorf("a path containing the marker was tallied: %v", rep.Recorded)
	}
}

// A history that cannot be read stops the report: a half-classified one would
// read as a measurement.
func TestBuildCollisionReport_HistoryErrorsAreNotSwallowed(t *testing.T) {
	cur := shaHex("current")
	ref := refusal("me", "", mtimeMsg(collisionFile, cur))
	boom := errors.New("disk I/O error")

	if _, err := buildCollisionReport([]stats.StaleRefusal{ref}, &fakeCollisionHistory{covErr: boom}); !errors.Is(err, boom) {
		t.Errorf("coverage error: got %v", err)
	}
	h := covered()
	h.listErr = boom
	if _, err := buildCollisionReport([]stats.StaleRefusal{ref}, h); !errors.Is(err, boom) {
		t.Errorf("list error: got %v", err)
	}
	// Control: an unreadable history does not matter when no refusal needs it.
	if _, err := buildCollisionReport([]stats.StaleRefusal{refusal("me", "", "has not been read")}, h); err != nil {
		t.Errorf("an unread refusal asks nothing of the history: %v", err)
	}
}

func TestChainVerdictFor(t *testing.T) {
	cov := history.Coverage{First: t0.Add(-time.Hour)}
	own := &history.Entry{At: t0.Add(-time.Minute), SessionID: "me", AfterSHA: shaBytes("c")}
	peer := &history.Entry{At: t0.Add(-time.Minute), SessionID: "them", AfterSHA: shaBytes("c")}
	for _, tc := range []struct {
		name   string
		cur    string
		newest *history.Entry
		cov    history.Coverage
		at     time.Time
		want   chainVerdict
	}{
		{"own write is on disk", shaHex("c"), own, cov, t0, verdictSelf},
		{"peer write is on disk", shaHex("c"), peer, cov, t0, verdictPeer},
		{"newest write is not what is on disk", shaHex("d"), own, cov, t0, verdictOutside},
		{"no write and history that records", shaHex("c"), nil, cov, t0, verdictOutside},
		{"no current sha", "", own, cov, t0, verdictUnproven},
		{"before the first row", shaHex("c"), own, cov, t0.Add(-2 * time.Hour), verdictUnknown},
		{"empty coverage", shaHex("c"), own, history.Coverage{}, t0, verdictUnknown},
		{"the first row's own instant is covered", shaHex("c"), own, cov, cov.First, verdictSelf},
		{"a deleted file's row has no after sha", shaHex("c"), &history.Entry{At: t0.Add(-time.Minute), SessionID: "me"}, cov, t0, verdictOutside},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := chainVerdictFor(tc.cur, tc.newest, tc.cov, tc.at, "me"); got != tc.want {
				t.Errorf("verdict = %d, want %d", got, tc.want)
			}
		})
	}
	// "proven self" compares the identity the refusal carries, with the same rule
	// the window uses.
	stamped := &history.Entry{At: t0.Add(-time.Minute), SessionID: "conn", LogicalAgent: "agent-x", AfterSHA: shaBytes("c")}
	if got := chainVerdictFor(shaHex("c"), stamped, cov, t0, "agent-x"); got != verdictSelf {
		t.Errorf("a stamped agent compares by its logical id: %d", got)
	}
	if got := chainVerdictFor(shaHex("c"), stamped, cov, t0, "conn"); got != verdictPeer {
		t.Errorf("control: the connection id is not the stamped agent: %d", got)
	}
}

func TestActorOf(t *testing.T) {
	if actorOf("agent", "conn") != "agent" || actorOf("", "conn") != "conn" || actorOf("", "") != "" {
		t.Error("actorOf: the logical agent wins, then the session")
	}
}
