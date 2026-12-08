package stats

// trace_detect.go — the patterns `plumb trace` points out in one session's
// calls (PLAN-579 §2). Each is a cost an agent can act on:
//
//   - reread: read_file asked again for lines an earlier read_file in the same
//     session already returned, with no write to that file in between.
//   - retry: the same tool called again within a few calls of failing, with no
//     write in between (the round trip a clearer first answer might have
//     saved). A failure whose remedy is inspect_output is not counted: there
//     the tool worked and the command it ran failed, and fixing the code and
//     running it again is the work, not a wasted call.
//   - large_output: a single answer over a size threshold.
//   - gap: no plumb call for a while (native tools, a background wait, or
//     thinking; the trace cannot tell which, and says so).
//
// The detectors read only TraceCall, so they are pure and testable without a
// database. Which tools write is the caller's to say (TraceOptions.WriteTools):
// that list lives in internal/tools, a layer above this one.

import (
	"encoding/json"
	"fmt"
	"math"
	"path/filepath"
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
	// the failed call); 0 when there is none.
	Related int    `json:"related,omitempty"`
	Tool    string `json:"tool"`
	Detail  string `json:"detail"`
}

// TraceOptions tunes the detectors. Zero values take the defaults below.
type TraceOptions struct {
	LargeOutputBytes int
	Gap              time.Duration
	// RetryWindow is how many following calls may separate a failure from its
	// same-tool retry.
	RetryWindow int
	// WriteTools are the tools that change files; a write to a path clears what
	// the session has read of it.
	WriteTools map[string]bool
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

// DetectTraceFindings returns every finding in calls, ordered by Seq.
func DetectTraceFindings(calls []TraceCall, opt TraceOptions) []TraceFinding {
	opt = opt.withDefaults()
	var out []TraceFinding
	reads := newReadLedger()
	var prev *TraceCall
	for i, c := range calls {
		if prev != nil {
			out = append(out, gapFinding(*prev, c, opt.Gap)...)
		}
		prev = &calls[i]
		out = append(out, retryFinding(calls, i, opt)...)
		if c.OutputBytes >= opt.LargeOutputBytes {
			out = append(out, TraceFinding{
				Kind: FindingLargeOutput, Seq: c.Seq, Tool: c.Tool,
				Detail: fmt.Sprintf("%s of output (~%d tokens)", textfmt.HumanBytes(c.OutputBytes), ApproxTokens(c.OutputBytes)),
			})
		}
		switch {
		case opt.WriteTools[c.Tool]:
			reads.forget(inputPaths(c.InputJSON))
		case c.Tool == "read_file" && c.Success:
			if f, ok := reads.read(c); ok {
				out = append(out, f)
			}
		}
	}
	return out
}

// ApproxTokens is the rough token count of n bytes of text (4 bytes a token).
// It is an estimate for comparing calls, never a bill.
func ApproxTokens(n int) int { return (n + 3) / 4 }

func gapFinding(prev, c TraceCall, threshold time.Duration) []TraceFinding {
	idle := c.CalledAt.Sub(prev.CalledAt.Add(time.Duration(prev.DurationMs) * time.Millisecond))
	if idle < threshold {
		return nil
	}
	return []TraceFinding{{
		Kind: FindingGap, Seq: c.Seq, Related: prev.Seq, Tool: c.Tool,
		Detail: fmt.Sprintf("no plumb call for %s before this one (native tools, a background wait, or thinking)",
			idle.Round(time.Second)),
	}}
}

// retryFinding reports calls[i] as a retry when a call to the same tool failed
// within the window before it, with no write between the two.
func retryFinding(calls []TraceCall, i int, opt TraceOptions) []TraceFinding {
	c := calls[i]
	for j := i - 1; j >= 0 && j >= i-opt.RetryWindow; j-- {
		if opt.WriteTools[calls[j].Tool] && calls[j].Tool != c.Tool {
			return nil // something was changed in between: a fix and a rerun
		}
		if calls[j].Tool != c.Tool {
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

// lineRange is an inclusive span of 1-based lines.
type lineRange struct {
	start, end int
	seq        int
}

// readLedger remembers, per path, the line ranges the session has been given
// since that path was last written.
type readLedger struct{ byPath map[string][]lineRange }

func newReadLedger() *readLedger { return &readLedger{byPath: map[string][]lineRange{}} }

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
				Detail: fmt.Sprintf("%s %s was already read at #%d, with no write since",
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
		for p := range l.byPath {
			if samePath(p, filepath.Clean(w)) {
				delete(l.byPath, p)
			}
		}
	}
}

// inputPaths collects every string in a call's arguments held under a key that
// names a path (file_path, path, new_path, uri, ...), at any depth: a
// transaction_apply carries its paths inside operations[].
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
			if k := strings.ToLower(key); strings.Contains(k, "path") || k == "uri" || k == "source" || k == "destination" {
				out = append(out, strings.TrimPrefix(t, "file://"))
			}
		}
	}
	walk("", v)
	return out
}
