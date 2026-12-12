package cli

// memory_audit_render.go — the text and --brief forms of `plumb memory audit`.
// Neither prints a clock reading, a duration or anything else that changes
// between two runs over the same files and history.

import (
	"fmt"
	"io"
	"strconv"
	"strings"

	"github.com/plumbkit/plumb/internal/memory"
	"github.com/plumbkit/plumb/internal/render"
	"github.com/plumbkit/plumb/internal/textfmt"
)

// renderMemoryAuditBrief prints the name of every memory the audit found a
// reason to doubt, one per line, and nothing else on stdout. What it could not
// check goes to errOut: a silent brief run over a repository with no history
// would otherwise look like a clean one.
func renderMemoryAuditBrief(out, errOut io.Writer, rep memory.AuditReport) error {
	for _, e := range rep.Entries {
		if e.Verdict.Flagged() {
			if _, err := fmt.Fprintln(out, e.Name); err != nil {
				return err
			}
		}
	}
	if n := rep.Counts[memory.VerdictUndetermined]; n > 0 {
		_, err := fmt.Fprintf(errOut, "%d %s undetermined (not listed; run without --brief for why)\n", n, textfmt.Plural(n, "memory is", "memories are"))
		return err
	}
	return nil
}

// renderMemoryAuditText prints the whole report, worst verdict first.
func renderMemoryAuditText(w io.Writer, rep memory.AuditReport) error {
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

// auditDay is the date part of an RFC 3339 timestamp.
func auditDay(ts string) string {
	day, _, _ := strings.Cut(ts, "T")
	return day
}
