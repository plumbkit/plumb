package cli

// trace.go — `plumb trace`: one session's tool calls in order, with what each
// cost and the patterns worth fixing (PLAN-579 §2). The data is what stats.db
// already records; this command is the per-session view an agent could
// otherwise get only through raw sqlite.

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"slices"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/plumbkit/plumb/internal/config"
	"github.com/plumbkit/plumb/internal/stats"
	"github.com/plumbkit/plumb/internal/textfmt"
	"github.com/plumbkit/plumb/internal/tools"
)

var (
	traceFlagSession   string
	traceFlagAgent     string
	traceFlagWorkspace string
	traceFlagSince     string
	traceFlagLimit     int
	traceFlagJSON      bool
	traceFlagLargeKB   int
	traceFlagGap       time.Duration
)

var traceCmd = &cobra.Command{
	Use:   "trace",
	Short: "Show one session's tool calls in order, what each cost, and the patterns worth fixing",
	Long: `Show one session's tool calls in order: tool, duration, bytes in and out, an
approximate token count, the failure kind, and the first line of each answer.
It points out reads of lines already read with nothing written since, retries
after a failure, large answers, and gaps with no plumb call (native tools, a
background wait, or thinking), each judged per agent.

Without --session it traces the session with the most recent call in the
workspace.`,
	Args: cobra.NoArgs,
	RunE: runTrace,
}

func init() {
	f := traceCmd.Flags()
	f.StringVar(&traceFlagSession, "session", "", "session id, id prefix (8+ characters) or name (default: the most recent in the workspace)")
	f.StringVar(&traceFlagAgent, "agent", "", "only this logical agent's calls on a shared connection")
	f.StringVar(&traceFlagWorkspace, "workspace", "", "workspace whose latest session to trace when --session is not given (default: current directory)")
	f.StringVar(&traceFlagSince, "since", "", "only calls newer than this age, e.g. 90m, 24h, 7d")
	f.IntVar(&traceFlagLimit, "limit", 200, "the newest N calls (0 for all)")
	f.BoolVar(&traceFlagJSON, "json", false, "print the trace as JSON")
	f.IntVar(&traceFlagLargeKB, "large", 8, "flag answers of at least this many KB")
	f.DurationVar(&traceFlagGap, "gap", time.Minute, "flag a pause of at least this long between calls")
}

// traceReport is everything `plumb trace` prints, and its --json shape.
type traceReport struct {
	Session stats.TraceSession `json:"session"`
	Agent   string             `json:"agent,omitempty"`
	// TotalCalls is how many calls matched before --limit kept the newest;
	// when it exceeds len(Calls), findings that need an older call are missed.
	TotalCalls int                  `json:"total_calls"`
	Calls      []stats.TraceCall    `json:"calls"`
	Findings   []stats.TraceFinding `json:"findings"`
	Summary    stats.TraceSummary   `json:"summary"`
}

// traceQuery is the resolved input to buildTraceReport.
type traceQuery struct {
	session   string // a session reference; "" means the workspace's latest
	workspace string
	agent     string
	since     time.Time
	limit     int
	opts      stats.TraceOptions
}

func runTrace(_ *cobra.Command, _ []string) error {
	q := traceQuery{
		session: traceFlagSession, agent: traceFlagAgent, limit: traceFlagLimit,
		opts: stats.TraceOptions{LargeOutputBytes: traceFlagLargeKB << 10, Gap: traceFlagGap},
	}
	if traceFlagSince != "" {
		age, err := parseAge(traceFlagSince)
		if err != nil {
			return err
		}
		q.since = time.Now().Add(-age)
	}
	if q.session == "" {
		ws := traceFlagWorkspace
		if ws == "" {
			ws = "."
		}
		cfg, err := config.Load()
		if err != nil {
			return fmt.Errorf("loading config: %w", err)
		}
		if q.workspace, err = resolveCLIWorkspace(ws, cfg); err != nil {
			return err
		}
	}
	db, err := stats.OpenReadOnly()
	if err != nil {
		return fmt.Errorf("opening stats db: %w", err)
	}
	if db == nil {
		return errors.New("no statistics recorded yet")
	}
	defer db.Close()
	rep, err := buildTraceReport(db, q)
	if err != nil {
		return err
	}
	if traceFlagJSON {
		return writeTraceJSON(os.Stdout, rep)
	}
	writeTraceText(os.Stdout, rep)
	return nil
}

func buildTraceReport(db *stats.DB, q traceQuery) (traceReport, error) {
	var (
		sess stats.TraceSession
		err  error
	)
	if q.session != "" {
		sess, err = db.ResolveSession(q.session)
	} else {
		sess, err = db.LatestSession(q.workspace)
	}
	if errors.Is(err, stats.ErrNoSession) {
		if q.session != "" {
			return traceReport{}, fmt.Errorf("no recorded session matches %q (an id, an id prefix of 8+ characters, or a name)", q.session)
		}
		return traceReport{}, fmt.Errorf("no recorded calls in %s; pass --session", q.workspace)
	}
	if err != nil {
		return traceReport{}, err
	}
	// Counted first: a call recorded between the two queries then shows up as
	// one more row, never as a cut that --limit 0 did not make.
	total, err := db.CountTraceCalls(stats.TraceSelector{SessionID: sess.ID, Agent: q.agent, Since: q.since})
	if err != nil {
		return traceReport{}, err
	}
	calls, err := db.TraceCalls(stats.TraceSelector{SessionID: sess.ID, Agent: q.agent, Since: q.since, Limit: q.limit})
	if err != nil {
		return traceReport{}, err
	}
	if q.opts.PathWriteTools == nil && q.opts.BroadWriteTools == nil {
		q.opts.PathWriteTools, q.opts.BroadWriteTools = traceWriteTools()
	}
	findings := stats.DetectTraceFindings(calls, q.opts)
	return traceReport{
		Session: sess, Agent: q.agent, TotalCalls: total, Calls: calls, Findings: findings,
		Summary: stats.SummariseTrace(calls, findings),
	}, nil
}

// tracePathWrites change only the files their arguments name.
var tracePathWrites = map[string]bool{
	"write_file": true, "edit_file": true, "delete_file": true, "rename_file": true, "copy_file": true,
	"transaction_apply": true, "replace_symbol_body": true, "insert_before_symbol": true,
	"insert_after_symbol": true,
}

// traceNonFileState are state-changing tools that never touch workspace files:
// memories, the collab store, the session registry and configuration.
var traceNonFileState = map[string]bool{
	"write_memory": true, "delete_memory": true, "share_findings": true, "rename_session": true,
	"agent_config": true, "share_intent": true, "leave_note": true, "check_messages": true,
}

// traceWriteTools splits the shared-connection gate's state-changing list
// (tools.StateChangingToolNames, which a parity test keeps complete) into the
// writes the reread detector can scope to named paths and the ones it cannot.
// A tool new to that list lands in the broad set: it clears every read, which
// can hide a re-read but never invents one.
func traceWriteTools() (path, broad map[string]bool) {
	path, broad = map[string]bool{}, map[string]bool{}
	for _, t := range tools.StateChangingToolNames() {
		switch {
		case tracePathWrites[t]:
			path[t] = true
		case !traceNonFileState[t]:
			broad[t] = true
		}
	}
	return path, broad
}

func writeTraceJSON(w io.Writer, rep traceReport) error {
	if rep.Calls == nil {
		rep.Calls = []stats.TraceCall{}
	}
	if rep.Findings == nil {
		rep.Findings = []stats.TraceFinding{}
	}
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(rep)
}

// writeTraceText prints the trace for a terminal. Every recorded string goes
// through textfmt.TerminalSafeLine: a summary is the first line of a tool's
// answer, which can be a file's content, so an escape sequence or a tab in it
// must be shown, not run or allowed to shift the columns.
func writeTraceText(w io.Writer, rep traceReport) {
	safe := textfmt.TerminalSafeLine
	name := safe(rep.Session.ID)
	if rep.Session.Name != "" {
		name = safe(rep.Session.Name) + " (" + safe(shortSessionID(rep.Session.ID)) + ")"
	}
	if rep.Agent != "" {
		name += ", agent " + safe(rep.Agent)
	}
	if rep.TotalCalls > len(rep.Calls) {
		fmt.Fprintf(w, "Trace of session %s: the newest %d of %d calls (--limit 0 for all; a finding that needs an older call is missed)\n\n",
			name, len(rep.Calls), rep.TotalCalls)
	} else {
		fmt.Fprintf(w, "Trace of session %s: %d calls\n\n", name, len(rep.Calls))
	}
	if len(rep.Calls) == 0 {
		return
	}
	writeTraceTable(w, rep)
	writeTraceFindings(w, rep.Findings)
	writeTraceSummary(w, rep.Summary)
}

// writeTraceTable prints one row a call. The agent column appears only when
// more than one agent made calls in the session.
func writeTraceTable(w io.Writer, rep traceReport) {
	safe := textfmt.TerminalSafeLine
	agents := map[string]bool{}
	for _, c := range rep.Calls {
		agents[c.LogicalAgent] = true
	}
	showAgent := len(agents) > 1

	marks := map[int][]string{}
	for _, f := range rep.Findings {
		marks[f.Seq] = append(marks[f.Seq], string(f.Kind))
	}
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	agentHead := ""
	if showAgent {
		agentHead = "agent\t"
	}
	fmt.Fprintln(tw, "#\ttime\t"+agentHead+"tool\tms\tin\tout\t~tok\tresult\t")
	for _, c := range rep.Calls {
		result := "ok"
		if !c.Success {
			result = "FAIL " + safe(kindOrUnclassified(c.ErrorKind))
		}
		if m := marks[c.Seq]; len(m) > 0 {
			result += " [" + strings.Join(m, ",") + "]"
		}
		agentCol := ""
		if showAgent {
			agentCol = safe(cmp.Or(c.LogicalAgent, "-")) + "\t"
		}
		fmt.Fprintf(tw, "%d\t%s\t%s%s\t%d\t%s\t%s\t%d\t%s\t%s\n", c.Seq, c.CalledAt.Local().Format("15:04:05"), agentCol, safe(c.Tool),
			c.DurationMs, textfmt.HumanBytesCompact(c.InputBytes), textfmt.HumanBytesCompact(c.OutputBytes),
			stats.ApproxTokens(c.InputBytes+c.OutputBytes), result, safe(c.Summary))
	}
	_ = tw.Flush()
}

func writeTraceFindings(w io.Writer, findings []stats.TraceFinding) {
	if len(findings) == 0 {
		return
	}
	safe := textfmt.TerminalSafeLine
	fmt.Fprintf(w, "\nFindings (%d)\n", len(findings))
	for _, f := range findings {
		fmt.Fprintf(w, "  #%-4d %-13s %s: %s\n", f.Seq, f.Kind, safe(f.Tool), safe(f.Detail))
	}
}

func writeTraceSummary(w io.Writer, s stats.TraceSummary) {
	fmt.Fprintf(w, "\nSummary: %d calls, %d failed, %s in plumb, %s in, %s out (~%d tokens)\n",
		s.Calls, s.Failed, (time.Duration(s.DurationMs) * time.Millisecond).Round(time.Millisecond),
		textfmt.HumanBytesCompact(s.InputBytes), textfmt.HumanBytesCompact(s.OutputBytes), s.ApproxTokens)
	if len(s.Findings) > 0 {
		kinds := slices.Sorted(maps.Keys(s.Findings))
		parts := make([]string, 0, len(kinds))
		for _, k := range kinds {
			parts = append(parts, fmt.Sprintf("%s %d", k, s.Findings[k]))
		}
		fmt.Fprintf(w, "Findings: %s\n", strings.Join(parts, " · "))
	}
	fmt.Fprintln(w, "Time by tool:")
	for i, t := range s.ByTool {
		if i == 8 {
			fmt.Fprintf(w, "  ... and %d more tools\n", len(s.ByTool)-i)
			break
		}
		fmt.Fprintf(w, "  %-22s %4d calls  %9s  %s out", textfmt.TerminalSafeLine(t.Tool), t.Calls,
			(time.Duration(t.DurationMs) * time.Millisecond).Round(time.Millisecond), textfmt.HumanBytesCompact(t.OutputBytes))
		if t.Failed > 0 {
			fmt.Fprintf(w, "  (%d failed)", t.Failed)
		}
		fmt.Fprintln(w)
	}
	writeTracePhases(w, s.ByPhase)
}

// writeTracePhases prints where each tool's time went, for the phases plumb
// times (lock wait, git children, diagnostics, rendering, ...). Phases can
// overlap, so they are shown per phase and never summed against the call.
func writeTracePhases(w io.Writer, phases []stats.TracePhaseTotal) {
	if len(phases) == 0 {
		return
	}
	fmt.Fprintln(w, "Time by phase (phases may overlap; they need not add up to the call):")
	for i, p := range phases {
		if i == 8 {
			fmt.Fprintf(w, "  ... and %d more\n", len(phases)-i)
			break
		}
		total := time.Duration(p.TotalMs) * time.Millisecond
		fmt.Fprintf(w, "  %-22s %-14s %4d calls  %9s  (%s each)\n", textfmt.TerminalSafeLine(p.Tool),
			textfmt.TerminalSafeLine(p.Phase), p.Calls, total.Round(time.Millisecond),
			(total / time.Duration(p.Calls)).Round(time.Millisecond))
	}
}

// kindOrUnclassified names a failure's kind, or says it has none.
func kindOrUnclassified(kind string) string {
	if kind == "" {
		return "unclassified"
	}
	return kind
}
