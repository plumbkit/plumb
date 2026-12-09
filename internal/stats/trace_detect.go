package stats

// trace_detect.go — the patterns `plumb trace` points out in one session's
// calls (PLAN-579 §2). Each is a cost an agent can act on:
//
//   - reread: read_file asked again for lines an earlier read_file by the same
//     agent already returned, with nothing written by plumb in between (by any
//     agent) that could have changed them.
//   - retry: the same tool called again by the same agent within a few calls of
//     failing, with nothing written in between (the round trip a clearer first
//     answer might have saved). A failure whose remedy is inspect_output is not
//     counted: there the tool worked and the command it ran failed, and fixing
//     the code and running it again is the work, not a wasted call.
//   - large_output: a single answer over a size threshold.
//   - gap: an agent made no plumb call for a while (native tools, a background
//     wait, or thinking; the trace cannot tell which, and says so).
//
// Reread, retry and gap are judged per logical agent: on a connection several
// agents share, one agent's read does not make another's a re-read. A write
// is the exception: whoever makes it, it can change what every agent read.
//
// TIME. A recorded call's CalledAt is when it FINISHED (the daemon stamps the
// row after the tool returns), so a call started at CalledAt - DurationMs.
//
// The detectors read only TraceCall, so they are pure and testable without a
// database. Which tools write is the caller's to say (TraceOptions): those
// lists live in internal/tools, a layer above this one.

import (
	"cmp"
	"encoding/json"
	"fmt"
	"math"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/plumbkit/plumb/internal/textfmt"
	"github.com/plumbkit/plumb/internal/toolerror"
)

// TraceFindingKind names a detected pattern.
type TraceFindingKind string

const (
	FindingReread      TraceFindingKind = "reread"
	FindingRetry       TraceFindingKind = "retry"
	FindingLargeOutput TraceFindingKind = "large_output"
	FindingGap         TraceFindingKind = "gap"
)

// TraceFinding is one detected pattern, attached to the call at Seq.
type TraceFinding struct {
	Kind TraceFindingKind `json:"kind"`
	Seq  int              `json:"seq"`
	// Related is the earlier call the finding refers back to (the first read,
	// the failed call, the call before the pause); 0 when there is none.
	Related int    `json:"related,omitempty"`
	Tool    string `json:"tool"`
	Detail  string `json:"detail"`
}

// TraceOptions tunes the detectors. Zero values take the defaults below.
type TraceOptions struct {
	LargeOutputBytes int
	Gap              time.Duration
	// RetryWindow is how many of the same agent's following calls may separate
	// a failure from its same-tool retry.
	RetryWindow int
	// PathWriteTools change only the files their arguments name; such a write
	// clears what was read of those paths.
	PathWriteTools map[string]bool
	// BroadWriteTools can change files their arguments do not name (a command,
	// a task, a repository operation, a rename across files); such a call
	// clears everything read. A git call whose subcommand only reads is the one
	// exception.
	BroadWriteTools map[string]bool
}

const (
	defaultLargeOutputBytes = 8 << 10
	defaultTraceGap         = 60 * time.Second
	defaultRetryWindow      = 3
)

func (o TraceOptions) withDefaults() TraceOptions {
	if o.LargeOutputBytes <= 0 {
		o.LargeOutputBytes = defaultLargeOutputBytes
	}
	if o.Gap <= 0 {
		o.Gap = defaultTraceGap
	}
	if o.RetryWindow <= 0 {
		o.RetryWindow = defaultRetryWindow
	}
	return o
}

// writes reports whether c can change files: a path write, or a broad one.
func (o TraceOptions) writes(c TraceCall) bool {
	return o.PathWriteTools[c.Tool] || (o.BroadWriteTools[c.Tool] && !readOnlyGit(c))
}

// DetectTraceFindings returns every finding in calls, ordered by Seq.
func DetectTraceFindings(calls []TraceCall, opt TraceOptions) []TraceFinding {
	opt = opt.withDefaults()
	var out []TraceFinding
	for _, c := range calls {
		if c.OutputBytes >= opt.LargeOutputBytes {
			out = append(out, TraceFinding{
				Kind: FindingLargeOutput, Seq: c.Seq, Tool: c.Tool,
				Detail: fmt.Sprintf("%s of output (~%d tokens)", textfmt.HumanBytes(c.OutputBytes), ApproxTokens(c.OutputBytes)),
			})
		}
	}
	out = append(out, detectRereads(calls, opt)...)
	for _, agentCalls := range byAgent(calls) {
		for i, c := range agentCalls {
			if i > 0 {
				out = append(out, gapFinding(agentCalls[i-1], c, opt.Gap)...)
			}
			out = append(out, retryFinding(agentCalls, i, opt)...)
		}
	}
	slices.SortStableFunc(out, func(a, b TraceFinding) int { return cmp.Compare(a.Seq, b.Seq) })
	return out
}

// byAgent splits calls by logical agent, keeping each agent's calls in order.
func byAgent(calls []TraceCall) [][]TraceCall {
	idx := map[string]int{}
	var groups [][]TraceCall
	for _, c := range calls {
		i, ok := idx[c.LogicalAgent]
		if !ok {
			i = len(groups)
			idx[c.LogicalAgent] = i
			groups = append(groups, nil)
		}
		groups[i] = append(groups[i], c)
	}
	return groups
}

// detectRereads keeps one read ledger per agent, and lets a write by any agent
// clear every ledger: a subagent's edit changes the file its parent read.
func detectRereads(calls []TraceCall, opt TraceOptions) []TraceFinding {
	var out []TraceFinding
	ledgers := map[string]*readLedger{}
	for _, c := range calls {
		switch {
		case opt.PathWriteTools[c.Tool]:
			paths := inputPaths(c.InputJSON)
			for _, l := range ledgers {
				if len(paths) == 0 {
					l.reset() // the arguments were cut or unreadable: assume anything changed
				}
				l.forget(paths)
			}
		case opt.writes(c):
			for _, l := range ledgers {
				l.reset()
			}
		case c.Tool == "read_file" && c.Success:
			l := ledgers[c.LogicalAgent]
			if l == nil {
				l = newReadLedger()
				ledgers[c.LogicalAgent] = l
			}
			if f, ok := l.read(c); ok {
				out = append(out, f)
			}
		}
	}
	return out
}

// ApproxTokens is the rough token count of n bytes of text (4 bytes a token).
// It is an estimate for comparing calls, never a bill.
func ApproxTokens(n int) int { return (n + 3) / 4 }

// started is when c began: its row is stamped when it finished.
func started(c TraceCall) time.Time {
	return c.CalledAt.Add(-time.Duration(c.DurationMs) * time.Millisecond)
}

func gapFinding(prev, c TraceCall, threshold time.Duration) []TraceFinding {
	idle := started(c).Sub(prev.CalledAt)
	if idle < threshold {
		return nil
	}
	return []TraceFinding{{
		Kind: FindingGap, Seq: c.Seq, Related: prev.Seq, Tool: c.Tool,
		Detail: fmt.Sprintf("this agent made no plumb call for %s before this one (native tools, a background wait, or thinking)",
			idle.Round(time.Second)),
	}}
}

// retryFinding reports calls[i] as a retry when a call to the same tool failed
// within the window before it, with nothing written between the two.
func retryFinding(calls []TraceCall, i int, opt TraceOptions) []TraceFinding {
	c := calls[i]
	for j := i - 1; j >= 0 && j >= i-opt.RetryWindow; j-- {
		if calls[j].Tool != c.Tool {
			if opt.writes(calls[j]) {
				return nil // something was changed in between: a fix and a rerun
			}
			continue
		}
		if calls[j].Success || calls[j].Remediation == string(toolerror.ClassInspectOutput) {
			return nil // the nearest same-tool call worked, or its command failed
		}
		kind := calls[j].ErrorKind
		if kind == "" {
			kind = "unclassified"
		}
		outcome := "succeeded"
		if !c.Success {
			outcome = "failed again"
		}
		return []TraceFinding{{
			Kind: FindingRetry, Seq: c.Seq, Related: calls[j].Seq, Tool: c.Tool,
			Detail: fmt.Sprintf("retry after a %s failure at #%d; %s", kind, calls[j].Seq, outcome),
		}}
	}
	return nil
}

// gitReadSubcommands are the git subcommands that change nothing on disk.
var gitReadSubcommands = map[string]bool{
	"status": true, "log": true, "diff": true, "show": true, "blame": true, "shortlog": true,
	"ls-files": true, "grep": true, "check-ignore": true, "check-attr": true, "cherry": true, "merge-tree": true,
}

func readOnlyGit(c TraceCall) bool {
	if c.Tool != "git" {
		return false
	}
	var a struct {
		Subcommand string `json:"subcommand"`
	}
	if json.Unmarshal([]byte(c.InputJSON), &a) != nil {
		return false
	}
	// The git tool reads `status -s` or `git diff --stat` as the verb plus
	// args (internal/tools git_subcommand_split.go), so the verb is the first
	// word after an optional "git".
	words := strings.Fields(a.Subcommand)
	if len(words) > 1 && words[0] == "git" {
		words = words[1:]
	}
	return len(words) > 0 && gitReadSubcommands[words[0]]
}

// lineRange is an inclusive span of 1-based lines.
type lineRange struct {
	start, end int
	seq        int
}

// readLedger remembers, per path, the line ranges the agent has been given
// since that path was last written.
type readLedger struct{ byPath map[string][]lineRange }

func newReadLedger() *readLedger { return &readLedger{byPath: map[string][]lineRange{}} }

func (l *readLedger) reset() { clear(l.byPath) }

// read records c and reports it when an earlier range already covered it.
func (l *readLedger) read(c TraceCall) (TraceFinding, bool) {
	var a struct {
		FilePath  string `json:"file_path"`
		StartLine int    `json:"start_line"`
		EndLine   int    `json:"end_line"`
		Offset    int    `json:"offset"`
		Limit     int    `json:"limit"`
		Pattern   string `json:"pattern"`
	}
	if json.Unmarshal([]byte(c.InputJSON), &a) != nil || a.FilePath == "" || a.Pattern != "" {
		return TraceFinding{}, false // a search is a different question, not a re-read
	}
	r := lineRange{start: max(a.StartLine, a.Offset, 1), end: math.MaxInt, seq: c.Seq}
	switch {
	case a.EndLine > 0:
		r.end = a.EndLine
	case a.Limit > 0:
		r.end = r.start + a.Limit - 1
	}
	path := filepath.Clean(a.FilePath)
	for _, prev := range l.byPath[path] {
		if prev.start <= r.start && r.end <= prev.end {
			l.byPath[path] = append(l.byPath[path], r)
			return TraceFinding{
				Kind: FindingReread, Seq: c.Seq, Related: prev.seq, Tool: c.Tool,
				Detail: fmt.Sprintf("%s %s was already read at #%d, with nothing written since",
					filepath.Base(path), r, prev.seq),
			}, true
		}
	}
	l.byPath[path] = append(l.byPath[path], r)
	return TraceFinding{}, false
}

func (r lineRange) String() string {
	if r.end == math.MaxInt {
		if r.start <= 1 {
			return "(whole file)"
		}
		return fmt.Sprintf("lines %d-end", r.start)
	}
	return fmt.Sprintf("lines %d-%d", r.start, r.end)
}

// forget drops what was read of every path a write named. Paths match when one
// ends with the other (samePath, context_report_parse.go), so a relative path in
// a write clears an absolute read.
func (l *readLedger) forget(written []string) {
	for _, w := range written {
		w = filepath.Clean(w)
		for p := range l.byPath {
			if samePath(p, w) {
				delete(l.byPath, p)
			}
		}
	}
}

// inputPaths collects every string in a call's arguments held under a key that
// names a path (file_path, path, from, to, uri, source_uri, ...), at any depth:
// a transaction_apply carries its paths inside operations[].
func inputPaths(inputJSON string) []string {
	var v any
	if json.Unmarshal([]byte(inputJSON), &v) != nil {
		return nil
	}
	var out []string
	var walk func(key string, v any)
	walk = func(key string, v any) {
		switch t := v.(type) {
		case map[string]any:
			for k, child := range t {
				walk(k, child)
			}
		case []any:
			for _, child := range t {
				walk(key, child)
			}
		case string:
			if pathKey(key) {
				out = append(out, strings.TrimPrefix(t, "file://"))
			}
		}
	}
	walk("", v)
	return out
}

func pathKey(key string) bool {
	k := strings.ToLower(key)
	return strings.Contains(k, "path") || strings.Contains(k, "uri") ||
		k == "from" || k == "to" || k == "source" || k == "destination"
}
