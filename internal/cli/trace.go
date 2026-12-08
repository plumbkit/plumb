package cli

// trace.go — `plumb trace`: one session's tool calls in order, with what each
// cost and the patterns worth fixing (PLAN-579 §2). The data is what stats.db
// already records; this command is the per-session view an agent could
// otherwise get only through raw sqlite.

import (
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
It points out reads of lines already read with no write since, retries after a
failure, large answers, and gaps with no plumb call (native tools, a
background wait, or thinking).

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
	Session  stats.TraceSession   `json:"session"`
	Agent    string               `json:"agent,omitempty"`
	Calls    []stats.TraceCall    `json:"calls"`
	Findings []stats.TraceFinding `json:"findings"`
	Summary  stats.TraceSummary   `json:"summary"`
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
	calls, err := db.TraceCalls(stats.TraceSelector{SessionID: sess.ID, Agent: q.agent, Since: q.since, Limit: q.limit})
	if err != nil {
		return traceReport{}, err
	}
	if q.opts.WriteTools == nil {
		q.opts.WriteTools = map[string]bool{}
		for _, t := range tools.WriteToolNames() {
			q.opts.WriteTools[t] = true
		}
	}
	findings := stats.DetectTraceFindings(calls, q.opts)
	return traceReport{
		Session: sess, Agent: q.agent, Calls: calls, Findings: findings,
		Summary: stats.SummariseTrace(calls, findings),
	}, nil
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
	fmt.Fprintf(w, "Trace of session %s: %d calls\n\n", name, len(rep.Calls))
	if len(rep.Calls) == 0 {
		return
	}

	marks := map[int][]string{}
	for _, f := range rep.Findings {
		marks[f.Seq] = append(marks[f.Seq], string(f.Kind))
	}
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "#\ttime\ttool\tms\tin\tout\t~tok\tresult\t")
	for _, c := range rep.Calls {
		result := "ok"
		if !c.Success {
			result = "FAIL " + safe(kindOrUnclassified(c.ErrorKind))
		}
		if m := marks[c.Seq]; len(m) > 0 {
			result += " [" + strings.Join(m, ",") + "]"
		}
		fmt.Fprintf(tw, "%d\t%s\t%s\t%d\t%s\t%s\t%d\t%s\t%s\n", c.Seq, c.CalledAt.Local().Format("15:04:05"), safe(c.Tool),
			c.DurationMs, textfmt.HumanBytesCompact(c.InputBytes), textfmt.HumanBytesCompact(c.OutputBytes),
			stats.ApproxTokens(c.InputBytes+c.OutputBytes), result, safe(c.Summary))
	}
	_ = tw.Flush()

	if len(rep.Findings) > 0 {
		fmt.Fprintf(w, "\nFindings (%d)\n", len(rep.Findings))
		for _, f := range rep.Findings {
			fmt.Fprintf(w, "  #%-4d %-13s %s: %s\n", f.Seq, f.Kind, safe(f.Tool), safe(f.Detail))
		}
	}
	writeTraceSummary(w, rep.Summary)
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
}

// kindOrUnclassified names a failure's kind, or says it has none.
func kindOrUnclassified(kind string) string {
	if kind == "" {
		return "unclassified"
	}
	return kind
}
