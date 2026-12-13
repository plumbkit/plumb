package cli

// memory_audit_render.go — the text and --brief forms of `plumb memory audit`.
// Neither prints a clock reading, a duration or anything else that changes
// between two runs over the same files and history. Both print file names, paths,
// commit subjects and the memories' own words to a terminal, so every string of
// the report goes through textfmt.TerminalSafeLine first: a memory or a file named
// with an escape sequence is shown as caret notation, not run. --json is not
// scrubbed; JSON escapes control characters itself.

import (
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"

	"github.com/plumbkit/plumb/internal/memory"
	"github.com/plumbkit/plumb/internal/render"
	"github.com/plumbkit/plumb/internal/textfmt"
)

// renderMemoryAuditBrief prints the name of every memory the audit found a
// reason to doubt, one per line, and nothing else on stdout. What it could not
// check, and what it could not read, goes to errOut: a silent brief run over a
// repository with no history, or over a directory of unreadable files, would
// otherwise look like a clean one.
func renderMemoryAuditBrief(out, errOut io.Writer, rep memory.AuditReport) error {
	rep = terminalSafeReport(rep)
	for _, e := range rep.Entries {
		if e.Verdict.Flagged() {
			if _, err := fmt.Fprintln(out, e.Name); err != nil {
				return err
			}
		}
	}
	for _, note := range briefNotes(rep) {
		if _, err := fmt.Fprintln(errOut, note); err != nil {
			return err
		}
	}
	return nil
}

// briefNotes are the lines --brief adds on stderr for what its list of names
// leaves out: the memories it could not judge, and the files it could not read.
func briefNotes(rep memory.AuditReport) []string {
	var notes []string
	if n := rep.Counts[memory.VerdictUndetermined]; n > 0 {
		notes = append(notes, fmt.Sprintf("%d %s undetermined (not listed; run without --brief for why)", n, textfmt.Plural(n, "memory is", "memories are")))
	}
	var unreadable int
	for _, s := range rep.Sources {
		unreadable += s.Unreadable
	}
	if unreadable > 0 {
		notes = append(notes, fmt.Sprintf("%d memory %s could not be read and %s left out (not listed; run without --brief for which)",
			unreadable, textfmt.Plural(unreadable, "file", "files"), textfmt.Plural(unreadable, "was", "were")))
	}
	return notes
}

// renderMemoryAuditText prints the whole report, worst verdict first.
func renderMemoryAuditText(w io.Writer, rep memory.AuditReport) error {
	rep = terminalSafeReport(rep)
	var b strings.Builder
	fmt.Fprintf(&b, "Memory audit of %s\n", render.ContractPath(rep.Workspace))
	fmt.Fprintf(&b, "History: %s\n", rep.Git)
	for _, s := range rep.Sources {
		fmt.Fprintf(&b, "Source %s: %s\n", s.Label, describeAuditSource(s))
	}
	b.WriteString("\n")
	b.WriteString(auditCountsLine(rep.Counts))
	for _, v := range memory.Verdicts {
		writeVerdictGroup(&b, v, rep.Entries)
	}
	b.WriteString("\nWhat this could not determine:\n")
	for _, l := range rep.Limits {
		fmt.Fprintf(&b, "  - %s\n", l)
	}
	_, err := io.WriteString(w, b.String())
	return err
}

func describeAuditSource(s memory.AuditSource) string {
	if s.Missing {
		return render.ContractPath(s.Dir) + " (directory not found)"
	}
	desc := render.ContractPath(s.Dir) + ", " + strconv.Itoa(s.Memories) + textfmt.Plural(s.Memories, " memory", " memories")
	if s.Skipped > 0 {
		desc += ", " + strconv.Itoa(s.Skipped) + " skipped (generated or index)"
	}
	if s.Unreadable > 0 {
		desc += ", " + strconv.Itoa(s.Unreadable) + " unreadable (left out)"
	}
	return desc
}

func auditCountsLine(counts map[memory.Verdict]int) string {
	parts := make([]string, 0, len(memory.Verdicts))
	for _, v := range memory.Verdicts {
		parts = append(parts, strconv.Itoa(counts[v])+" "+string(v))
	}
	return strings.Join(parts, ", ") + "\n"
}

// writeVerdictGroup prints the entries with verdict v under a heading. Ok
// entries are one name each: there is nothing to say about them.
func writeVerdictGroup(b *strings.Builder, v memory.Verdict, entries []memory.AuditEntry) {
	var group []memory.AuditEntry
	for _, e := range entries {
		if e.Verdict == v {
			group = append(group, e)
		}
	}
	if len(group) == 0 {
		return
	}
	fmt.Fprintf(b, "\n%s (%d)\n", strings.ToUpper(string(v)), len(group))
	for _, e := range group {
		if v == memory.VerdictOK && len(e.Routing) == 0 {
			fmt.Fprintf(b, "  %s\n", e.Name)
			continue
		}
		writeAuditEntry(b, e)
	}
}

func writeAuditEntry(b *strings.Builder, e memory.AuditEntry) {
	fmt.Fprintf(b, "  %s  [%s, %s]  baseline %s (%s)\n", e.Name, e.Kind, e.KindSource, auditDay(e.Baseline), e.BaselineSource)
	if e.Reason != "" {
		fmt.Fprintf(b, "    %s\n", e.Reason)
	}
	quiet := 0
	for _, a := range e.Anchors {
		if a.State == memory.StateUnchanged || a.State == memory.StateResolved {
			quiet++
			continue
		}
		fmt.Fprintf(b, "    %s\n", anchorLine(a))
	}
	if quiet > 0 {
		fmt.Fprintf(b, "    %d %s unchanged or resolved\n", quiet, textfmt.Plural(quiet, "anchor", "anchors"))
	}
	for _, r := range e.Routing {
		fmt.Fprintf(b, "    routing: paths glob %q %s%s\n", r.Glob, r.Cause, suggestion(r))
	}
}

func suggestion(r memory.RoutingIssue) string {
	if r.Suggest == "" {
		return ""
	}
	return "; the workspace sees it as " + strconv.Quote(r.Suggest)
}

// anchorLine is one anchor that carries news: changed, missing, ambiguous or
// unchecked. An origin anchor is marked, since it never counts against its memory.
func anchorLine(a memory.AnchorResult) string {
	line := fmt.Sprintf("%-12s %s %s", a.State, a.Kind, a.Ref)
	if a.Path != "" && a.Path != a.Ref && (a.Kind == memory.AnchorFile || a.Kind == memory.AnchorDir) {
		line += " (" + a.Path + ")"
	}
	if a.Role == memory.RoleOrigin {
		line += " (origin: context only)"
	}
	if a.Commits > 0 && a.Last != nil {
		line += fmt.Sprintf(": %d %s since, last %s %s %q", a.Commits, textfmt.Plural(a.Commits, "commit", "commits"), a.Last.Hash, a.Last.Date, a.Last.Subject)
	}
	if len(a.Candidates) > 0 {
		line += " in " + strings.Join(a.Candidates, ", ")
	}
	if a.Note != "" {
		line += " [" + a.Note + "]"
	}
	return line
}

// auditDay is the date part of an RFC 3339 timestamp, or "none" for a memory
// with no usable date.
func auditDay(ts string) string {
	if ts == "" {
		return "none"
	}
	day, _, _ := strings.Cut(ts, "T")
	return day
}

// terminalSafeReport returns rep with every string made safe to print to a
// terminal on one line. It copies what it changes, so the report the caller holds
// (and may go on to encode as JSON) is untouched. A commit subject and a routing
// glob are left alone: they are printed with %q or strconv.Quote, which escape
// control characters themselves, and the hostile-report test holds that line.
func terminalSafeReport(rep memory.AuditReport) memory.AuditReport {
	safe := textfmt.TerminalSafeLine
	rep.Workspace, rep.Git = safe(rep.Workspace), safe(rep.Git)
	rep.Sources = slices.Clone(rep.Sources)
	for i := range rep.Sources {
		rep.Sources[i].Label, rep.Sources[i].Dir = safe(rep.Sources[i].Label), safe(rep.Sources[i].Dir)
	}
	rep.Limits = slices.Clone(rep.Limits)
	for i := range rep.Limits {
		rep.Limits[i] = safe(rep.Limits[i])
	}
	rep.Entries = slices.Clone(rep.Entries)
	for i, e := range rep.Entries {
		e.Name, e.Source, e.Reason, e.BaselineSource = safe(e.Name), safe(e.Source), safe(e.Reason), safe(e.BaselineSource)
		e.Anchors = slices.Clone(e.Anchors)
		for j, a := range e.Anchors {
			e.Anchors[j] = terminalSafeAnchor(a)
		}
		rep.Entries[i] = e
	}
	return rep
}

func terminalSafeAnchor(a memory.AnchorResult) memory.AnchorResult {
	safe := textfmt.TerminalSafeLine
	a.Ref, a.Path, a.Note = safe(a.Ref), safe(a.Path), safe(a.Note)
	a.Candidates = slices.Clone(a.Candidates)
	for i, c := range a.Candidates {
		a.Candidates[i] = safe(c)
	}
	if a.Last != nil {
		last := *a.Last
		last.Hash, last.Date = safe(last.Hash), safe(last.Date)
		a.Last = &last
	}
	return a
}
