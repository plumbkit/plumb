package tools

// post_write_diag_late.go — PLAN-612 (PLAN-590 slice 2): an error an unconfirmed
// write left behind reaches the agent on its next call of ANY tool.
//
// Slice 1 names such an error only on the agent's next confirmed write to the
// SAME file. An agent that moves on to other files, or stops writing, never
// heard about it, and the write's own result had told it only "pending". Here,
// after every tool call, the agent's ledger is swept: a pending file whose
// diagnostics have been published since the write's wait gave up, and which is
// still exactly as the write left it, is settled. Errors absent from its
// verified baseline are named once in a bounded trailer; a clean publish
// settles it silently. Either way the entry is gone, so the next write to that
// file starts from the live state, which now includes what the agent was told.

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/plumbkit/plumb/internal/lsp/protocol"
	"github.com/plumbkit/plumb/internal/paths"
	"github.com/plumbkit/plumb/internal/textfmt"
)

// maxLateFiles caps the files one trailer names; the rest wait for a later call.
const maxLateFiles = 3

// maxLateMessageBytes caps one error's message in the trailer (its first line):
// the tools this rides on have no reserve for it, so its size is bounded here.
const maxLateMessageBytes = 200

// lateCandidate is a ledger entry whose file has been re-published since its
// write, copied out so the file can be statted without the ledger's lock.
type lateCandidate struct {
	uri      string
	verified []protocol.Diagnostic
	stamp    fileStamp
	wroteAt  time.Time
	// baselined: the server had published for the file before the write, so
	// verified is what the file had; otherwise an error found now may predate it.
	baselined bool
}

// LateDiagnosticsNote sweeps the agent's ledger after a tool call and returns
// the trailer naming errors earlier unconfirmed writes left behind, or "".
// src is the session's diagnostics source; one that cannot give publish times
// (a narrow test double) makes this a no-op. shown reports the files whose
// state the call itself has just shown the agent (a diagnostics call): those
// are settled without being named. nil shows nothing. nil-safe.
//
// Each entry is named only by the call that settles it, so two calls
// finishing at once (parallel tool calls) never both name the same one.
func LateDiagnosticsNote(ctx context.Context, l *DiagLedger, src any, shown func(uri string) bool) string {
	if l == nil || l.empty() {
		return ""
	}
	ds, ok := src.(postWriteDiagSource)
	if !ok {
		return ""
	}
	all, times, ok := crossFileSnapshot(ctx, ds)
	if !ok {
		return ""
	}
	var sb strings.Builder
	named := 0
	for _, c := range l.republished(times) {
		if stampOf(c.uri) != c.stamp {
			// Changed since by someone else: an error now cannot be pinned on
			// the agent's write (slice 1's rule).
			l.settle(c)
			continue
		}
		late := lateErrors(c.verified, all[c.uri])
		if len(late) == 0 || (shown != nil && shown(c.uri)) {
			l.settle(c)
			continue
		}
		if named == maxLateFiles {
			continue // left in the ledger for a later call
		}
		if !l.settle(c) {
			continue // another call settled it first, or a newer write replaced it
		}
		named++
		sb.WriteString(formatLateErrors(c, late))
	}
	if sb.Len() == 0 {
		return ""
	}
	return "\n\n# plumb-diagnostics: errors reported after earlier writes whose diagnostics were still pending " +
		"(likely from those writes, though a change elsewhere can cause one too):" + sb.String()
}

// empty reports whether the ledger holds nothing, without allocating.
func (l *DiagLedger) empty() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.files) == 0
}

// republished copies out the entries whose file was published after the
// write's wait gave up, oldest write first.
func (l *DiagLedger) republished(times map[string]time.Time) []lateCandidate {
	l.mu.Lock()
	defer l.mu.Unlock()
	var out []lateCandidate
	for _, uri := range slices.Sorted(maps.Keys(l.files)) {
		f := l.files[uri]
		if t, ok := times[uri]; ok && t.After(f.wroteAt) {
			out = append(out, lateCandidate{uri: uri, verified: f.verified, stamp: f.stamp, wroteAt: f.wroteAt, baselined: f.baselined})
		}
	}
	slices.SortStableFunc(out, func(a, b lateCandidate) int { return a.wroteAt.Compare(b.wroteAt) })
	return out
}

// settle forgets c's entry and reports whether it did: not when another
// unconfirmed write to the file has replaced it since it was copied out (that
// write's own sweep decides), nor when a concurrent sweep already settled it.
func (l *DiagLedger) settle(c lateCandidate) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if f, ok := l.files[c.uri]; ok && f.wroteAt.Equal(c.wroteAt) {
		delete(l.files, c.uri)
		return true
	}
	return false
}

// lateErrors returns the errors in post that verified did not have, matched by
// identity (message and code) as a multiset, so a line shift is not news.
func lateErrors(verified, post []protocol.Diagnostic) []protocol.Diagnostic {
	had := map[diagIdentity]int{}
	for _, d := range verified {
		if d.Severity == protocol.SevError {
			had[identityOf(d)]++
		}
	}
	var late []protocol.Diagnostic
	for _, d := range post {
		if d.Severity != protocol.SevError {
			continue
		}
		if id := identityOf(d); had[id] > 0 {
			had[id]--
			continue
		}
		late = append(late, d)
	}
	return late
}

// formatLateErrors names one file's late errors, capped at maxOwedLines.
func formatLateErrors(c lateCandidate, late []protocol.Diagnostic) string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "\n%s: %d %s after your write at %s", paths.URIToPath(c.uri),
		len(late), textfmt.Plural(len(late), "error", "errors"), c.wroteAt.Format("15:04:05"))
	if !c.baselined {
		sb.WriteString(" (the server had published nothing for this file before it, so some may predate it)")
	}
	sb.WriteString(":")
	for i, d := range late {
		if i == maxOwedLines {
			fmt.Fprintf(&sb, "\n  …(+%d more — call diagnostics())", len(late)-maxOwedLines)
			break
		}
		msg, _, _ := strings.Cut(d.Message, "\n")
		fmt.Fprintf(&sb, "\n  L%d: %s", d.Range.Start.Line+1, textfmt.ClampBytes(msg, maxLateMessageBytes))
	}
	return sb.String()
}

// DiagnosticsCallShows is the shown argument for a diagnostics call with args:
// every file when it named none (the whole workspace was shown), else the files
// it named, resolved as the tool resolves them. nil when args cannot be read.
func DiagnosticsCallShows(ctx context.Context, args json.RawMessage, ws WorkspaceFn, contested ContestedFn) func(uri string) bool {
	var a struct {
		URIs []string `json:"uris"`
		URI  string   `json:"uri"`
	}
	if json.Unmarshal(args, &a) != nil {
		return nil
	}
	if len(a.URIs) == 0 && a.URI != "" {
		a.URIs = []string{a.URI}
	}
	if len(a.URIs) == 0 {
		return func(string) bool { return true }
	}
	named := make(map[string]bool, len(a.URIs))
	for _, u := range a.URIs {
		if uri, err := toFileURIAnchored(ctx, u, ws, contested); err == nil {
			named[uri] = true
		}
	}
	return func(uri string) bool { return named[uri] }
}

// everPublished reports whether src has published diagnostics for uri at all.
// true when it cannot tell, which keeps the plain wording.
func everPublished(ctx context.Context, src postWriteDiagSource, uri string) bool {
	var times map[string]time.Time
	switch s := src.(type) {
	case crossFileDiagSourceFor:
		times = s.AllDiagnosticTimesFor(ctx)
	case crossFileDiagSource:
		times = s.AllDiagnosticTimes()
	default:
		return true
	}
	_, ok := times[uri]
	return ok
}
