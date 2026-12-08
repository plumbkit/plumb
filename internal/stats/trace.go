package stats

// trace.go — one session's calls, in order, for `plumb trace` (PLAN-579 §2).
//
// The rest of this package answers questions about many sessions at once (per
// tool, per day, per kind). An agent asking "what did MY last calls cost, and
// where did the time go?" had only raw sqlite. TraceCalls returns that one
// session's rows, and trace_detect.go reads patterns out of them.

import (
	"cmp"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
)

// TraceCall is one recorded call, as the trace shows it.
type TraceCall struct {
	// Seq is the call's 1-based position in the trace returned, so findings can
	// point at it.
	Seq          int       `json:"seq"`
	CallID       string    `json:"call_id,omitempty"`
	Tool         string    `json:"tool"`
	LogicalAgent string    `json:"agent,omitempty"`
	Workspace    string    `json:"workspace"`
	CalledAt     time.Time `json:"called_at"`
	DurationMs   int64     `json:"duration_ms"`
	InputBytes   int       `json:"input_bytes"`
	OutputBytes  int       `json:"output_bytes"`
	Success      bool      `json:"success"`
	ErrorKind    string    `json:"error_kind,omitempty"`
	Remediation  string    `json:"remediation,omitempty"`
	// Summary is the first non-blank line of the error (for a failure) or of
	// the output, cut to traceSummaryChars.
	Summary string `json:"summary,omitempty"`
	// InputJSON is the call's arguments as recorded, for the detectors. It is
	// not rendered: arguments can be long and can carry file content.
	InputJSON string `json:"-"`
	// Phases is where the call's time went, milliseconds by phase name
	// (internal/callphase); empty for calls recorded before v25 or with nothing
	// timed. Phases may overlap, so they need not sum to DurationMs.
	Phases map[string]int64 `json:"phases,omitempty"`
}

// traceSummaryChars caps TraceCall.Summary.
const traceSummaryChars = 120

// TraceSelector picks the calls to trace: one session (by id), optionally one
// logical agent on it, newer than Since, the newest Limit of them.
type TraceSelector struct {
	SessionID string
	Agent     string
	Since     time.Time
	Limit     int
}

// ErrNoSession is returned when a session reference matches no recorded call.
var ErrNoSession = errors.New("no recorded session matches")

// TraceSession is a session the trace can be about.
type TraceSession struct {
	ID       string    `json:"id"`
	Name     string    `json:"name,omitempty"`
	LastCall time.Time `json:"last_call"`
}

// LatestSession returns the default namespace's session with the most recent
// call in workspace. A namespaced session (PLAN-520) is traced only when named,
// the same rule every other unfiltered stats view follows (db_query.go).
func (d *DB) LatestSession(workspace string) (TraceSession, error) {
	if d == nil {
		return TraceSession{}, ErrNoSession
	}
	return d.oneSession(`SELECT session_id, session_name, MAX(called_at) FROM tool_calls
		WHERE workspace = ? AND namespace = '' GROUP BY session_id ORDER BY MAX(called_at) DESC LIMIT 1`, workspace)
}

// ResolveSession finds a session by its full id, by an id prefix of at least
// eight characters, or by its name; when several match, the most recently
// active wins.
func (d *DB) ResolveSession(ref string) (TraceSession, error) {
	ref = strings.TrimSpace(ref)
	if d == nil || ref == "" {
		return TraceSession{}, ErrNoSession
	}
	prefix := "\x00" // matches nothing: a short prefix is too ambiguous to guess at
	if len(ref) >= 8 {
		prefix = ref
	}
	return d.oneSession(`SELECT session_id, session_name, MAX(called_at) FROM tool_calls
		WHERE session_id = ? OR session_name = ? OR substr(session_id, 1, length(?)) = ?
		GROUP BY session_id ORDER BY MAX(called_at) DESC LIMIT 1`, ref, ref, prefix, prefix)
}

func (d *DB) oneSession(query string, args ...any) (TraceSession, error) {
	var (
		s     TraceSession
		name  sql.NullString
		lastM int64
	)
	err := d.db.QueryRow(query, args...).Scan(&s.ID, &name, &lastM)
	if errors.Is(err, sql.ErrNoRows) {
		return TraceSession{}, ErrNoSession
	}
	if err != nil {
		return TraceSession{}, fmt.Errorf("stats: find session: %w", err)
	}
	s.Name = name.String
	s.LastCall = time.UnixMilli(lastM)
	return s, nil
}

// TraceCalls returns the newest sel.Limit calls of sel.SessionID (all of them
// when Limit <= 0), oldest first, numbered from 1.
func (d *DB) TraceCalls(sel TraceSelector) ([]TraceCall, error) {
	if d == nil || sel.SessionID == "" {
		return nil, nil
	}
	args := sel.args()
	limit := sel.Limit
	if limit <= 0 {
		limit = -1 // SQLite: no limit
	}
	args = append(args, limit)
	rows, err := d.db.Query(`SELECT call_id, tool, logical_agent, workspace, called_at, duration_ms, input_bytes,
		       output_bytes, success, error_kind, remediation_class, error_msg, input_json, output_text, phases_json FROM (
		SELECT id, call_id, tool, logical_agent, workspace, called_at, duration_ms, input_bytes, output_bytes,
		       success, error_kind, remediation_class, error_msg, input_json, output_text, phases_json
		FROM tool_calls WHERE `+traceWhere+` ORDER BY called_at DESC, id DESC LIMIT ?
	) ORDER BY called_at, id`, args...)
	if err != nil {
		return nil, fmt.Errorf("stats: trace calls: %w", err)
	}
	defer rows.Close()
	var out []TraceCall
	for rows.Next() {
		c, err := scanTraceCall(rows)
		if err != nil {
			return nil, err
		}
		c.Seq = len(out) + 1
		out = append(out, c)
	}
	return out, rows.Err()
}

// CountTraceCalls is how many calls sel selects before its Limit, so a trace
// cut to the newest N can say how many it left out.
func (d *DB) CountTraceCalls(sel TraceSelector) (int, error) {
	if d == nil || sel.SessionID == "" {
		return 0, nil
	}
	var n int
	if err := d.db.QueryRow(`SELECT COUNT(*) FROM tool_calls WHERE `+traceWhere, sel.args()...).Scan(&n); err != nil {
		return 0, fmt.Errorf("stats: count trace calls: %w", err)
	}
	return n, nil
}

// traceWhere is the selector's filter: fixed SQL, every value a parameter (an
// empty agent matches every agent).
const traceWhere = `session_id = ? AND called_at >= ? AND (? = '' OR logical_agent = ?)`

func (sel TraceSelector) args() []any {
	since := sel.Since.UnixMilli()
	if sel.Since.IsZero() {
		since = 0
	}
	return []any{sel.SessionID, since, sel.Agent, sel.Agent}
}

func scanTraceCall(rows *sql.Rows) (TraceCall, error) {
	var (
		c                       TraceCall
		callID, agent, kind, rc sql.NullString
		errMsg, output, input   sql.NullString
		phases                  sql.NullString
		calledM                 int64
		success                 int
	)
	if err := rows.Scan(&callID, &c.Tool, &agent, &c.Workspace, &calledM, &c.DurationMs, &c.InputBytes,
		&c.OutputBytes, &success, &kind, &rc, &errMsg, &input, &output, &phases); err != nil {
		return TraceCall{}, fmt.Errorf("stats: trace calls: %w", err)
	}
	c.CallID, c.LogicalAgent, c.InputJSON = callID.String, agent.String, input.String
	c.ErrorKind, c.Remediation = kind.String, rc.String
	c.CalledAt = time.UnixMilli(calledM)
	c.Success = success != 0
	if phases.String != "" {
		_ = json.Unmarshal([]byte(phases.String), &c.Phases) // a malformed value just goes unshown
	}
	if c.Success {
		c.Summary = firstLine(output.String, traceSummaryChars)
	} else {
		c.Summary = firstLine(errMsg.String, traceSummaryChars)
	}
	return c, nil
}

// TraceToolTotal is one tool's share of a trace.
type TraceToolTotal struct {
	Tool        string `json:"tool"`
	Calls       int    `json:"calls"`
	Failed      int    `json:"failed"`
	DurationMs  int64  `json:"duration_ms"`
	OutputBytes int    `json:"output_bytes"`
}

// TracePhaseTotal is one tool's time in one phase across a trace.
type TracePhaseTotal struct {
	Tool    string `json:"tool"`
	Phase   string `json:"phase"`
	Calls   int    `json:"calls"` // calls of Tool that recorded this phase
	TotalMs int64  `json:"total_ms"`
}

// TraceSummary totals a trace: what it cost, where the time went, and how many
// of each finding it holds.
type TraceSummary struct {
	Calls        int              `json:"calls"`
	Failed       int              `json:"failed"`
	DurationMs   int64            `json:"duration_ms"`
	InputBytes   int              `json:"input_bytes"`
	OutputBytes  int              `json:"output_bytes"`
	ApproxTokens int              `json:"approx_tokens"`
	ByTool       []TraceToolTotal `json:"by_tool"`
	// ByPhase is time by tool and phase, most first: where slow calls of each
	// tool spent their time.
	ByPhase  []TracePhaseTotal        `json:"by_phase"`
	Findings map[TraceFindingKind]int `json:"findings"`
}

// SummariseTrace totals calls and counts findings by kind. ByTool is sorted by
// time spent, most first (then by name).
func SummariseTrace(calls []TraceCall, findings []TraceFinding) TraceSummary {
	s := TraceSummary{Calls: len(calls), ByTool: []TraceToolTotal{}, ByPhase: phaseTotals(calls), Findings: map[TraceFindingKind]int{}}
	byTool := map[string]*TraceToolTotal{}
	for _, c := range calls {
		t := byTool[c.Tool]
		if t == nil {
			t = &TraceToolTotal{Tool: c.Tool}
			byTool[c.Tool] = t
		}
		t.Calls++
		t.DurationMs += c.DurationMs
		t.OutputBytes += c.OutputBytes
		if !c.Success {
			t.Failed++
			s.Failed++
		}
		s.DurationMs += c.DurationMs
		s.InputBytes += c.InputBytes
		s.OutputBytes += c.OutputBytes
	}
	s.ApproxTokens = ApproxTokens(s.InputBytes + s.OutputBytes)
	for _, t := range byTool {
		s.ByTool = append(s.ByTool, *t)
	}
	slices.SortFunc(s.ByTool, func(a, b TraceToolTotal) int {
		if c := cmp.Compare(b.DurationMs, a.DurationMs); c != 0 {
			return c
		}
		return strings.Compare(a.Tool, b.Tool)
	})
	for _, f := range findings {
		s.Findings[f.Kind]++
	}
	return s
}

// firstLine is s's first non-blank line, trimmed and cut to limit runes. plumb's
// own "# plumb-..." and "# To edit:" header lines are skipped: they open every
// read and say nothing about this one.
func firstLine(s string, limit int) string {
	for line := range strings.SplitSeq(s, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "# plumb-") || strings.HasPrefix(line, "# To edit:") {
			continue
		}
		if r := []rune(line); len(r) > limit {
			return string(r[:limit-1]) + "…"
		}
		return line
	}
	return ""
}

// phaseTotals sums each tool's phases across calls, most time first (then by
// tool and phase, so equal totals print in a stable order).
func phaseTotals(calls []TraceCall) []TracePhaseTotal {
	type key struct{ tool, phase string }
	totals := map[key]*TracePhaseTotal{}
	for _, c := range calls {
		for phase, ms := range c.Phases {
			k := key{c.Tool, phase}
			t := totals[k]
			if t == nil {
				t = &TracePhaseTotal{Tool: c.Tool, Phase: phase}
				totals[k] = t
			}
			t.Calls++
			t.TotalMs += ms
		}
	}
	out := make([]TracePhaseTotal, 0, len(totals))
	for _, t := range totals {
		out = append(out, *t)
	}
	slices.SortFunc(out, func(a, b TracePhaseTotal) int {
		return cmp.Or(cmp.Compare(b.TotalMs, a.TotalMs), cmp.Compare(a.Tool, b.Tool), cmp.Compare(a.Phase, b.Phase))
	})
	return out
}
