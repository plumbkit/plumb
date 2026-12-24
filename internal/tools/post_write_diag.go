package tools

// post_write_diag.go — post-write diagnostics observation and the compact
// output formatting (size summary, line counts, stale-diagnostic down-ranking)
// shared by edit_file / write_file. Split from file_write_helpers.go to keep
// each file under the ~600-line cap.

import (
	"context"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/plumbkit/plumb/internal/lsp/protocol"
	"github.com/plumbkit/plumb/internal/textfmt"
)

// defaultPostWriteDiagWindow is the fallback window used when WriteDeps.PostWriteDiagWindow
// is zero (i.e. not explicitly configured). Empirically ~150-250ms for gopls on incremental edits.
const defaultPostWriteDiagWindow = 300 * time.Millisecond

// The five fixed, machine-parseable labels every non-empty post-write
// diagnostics block carries. Before this, a stale snapshot (the language server
// had not re-published since the write), or a failed pull, could be printed with
// the same confidence as a genuinely fresh result — "agents learned to ignore
// the block, which defeats its purpose".
// Never print diagnostic content without one of these five labels.
//
// SCOPE OF THE CLAIM: the labels cover every block plumb PRINTS. A file with no
// diagnostics source at all (no language server for its type, or none attached)
// still prints nothing on the default path — there is no analysis to label. That
// silence means "not analysed", not "clean", and a caller who asks for a
// confirmed answer (await_diagnostics / fail_on_new_errors) is told so
// explicitly under postWriteDiagLabelNotAnalysed rather than left to infer it.
const (
	// postWriteDiagLabelAuthoritative marks a block whose diagnostics are certain
	// to reflect this write: the answer to a pull asked for after the server was
	// told of it.
	postWriteDiagLabelAuthoritative = "authoritative post-write pass"
	// postWriteDiagLabelInferred marks a block whose diagnostics the server pushed
	// after the write. The push names no version, so it is taken to be about this
	// write; it can be about the one before, when two follow each other closely.
	postWriteDiagLabelInferred = "post-write pass, inferred from the server's next publish"
	// postWriteDiagLabelSnapshot marks a block whose diagnostics were NOT
	// confirmed to reflect this write: no publish arrived within the (fast,
	// default) adaptive window, so the data may predate the edit.
	postWriteDiagLabelSnapshot = "pre-write snapshot — not yet re-analysed"
	// postWriteDiagLabelUnverified marks a block whose diagnostics could not
	// be obtained at all: a pull/hybrid-mode post-write pull errored, so
	// there is neither a confirmed-fresh nor a pre-write-snapshot answer —
	// only an explicit failure. Never the authoritative label, and never
	// silent.
	postWriteDiagLabelUnverified = "unverified — post-write pull failed"
	// postWriteDiagLabelNotAnalysed marks a block for a write where no analysis
	// was attempted at all: no diagnostics source is wired for the file, or the
	// language server could not be told the file changed, so nothing it might
	// publish would be about this write. Distinct from the snapshot label, which
	// reports data of the wrong AGE; here there is no data and no request for
	// any. Printed only when the caller explicitly asked for a confirmed answer
	// — the default path's silence is unchanged.
	postWriteDiagLabelNotAnalysed = "not analysed — no post-write check ran"
)

// postWriteDiagLabel renders the fixed-prefix label line prepended to every
// non-empty post-write diagnostics block. Callers (human or scripted) can
// match on the literal "[diagnostics: " prefix without parsing prose.
func postWriteDiagLabel(label string) string {
	return "\n[diagnostics: " + label + "]"
}

// awaitDiagnosticsRefresh waits for the language server to re-publish
// diagnostics for uri after a write, then returns the result. It subscribes to
// the next publishDiagnostics notification and returns the instant the server
// responds — not after a fixed sleep cycle. If the server does not respond in
// time, the most-recent diagnostics for uri are returned (which may predate the
// write).
//
// ceiling semantics: 0 → use defaultPostWriteDiagWindow; negative → disabled,
// return current diagnostics immediately without waiting.
//
// est (nil-safe) adapts the effective wait to how quickly this server actually
// re-publishes: the configured ceiling is an upper bound, and once a typical
// latency is known the wait shrinks toward it so a clean write — one the server
// never re-publishes for — stops paying the full ceiling. Observed publish
// latencies are fed back into est.
//
// The second return value, fresh, reports whether a publish arrived during the
// wait — i.e. the returned diagnostics reflect this write. When false (timeout,
// or the wait was disabled) the diagnostics may predate the write, and callers
// annotate their output accordingly.
func awaitDiagnosticsRefresh(ctx context.Context, diag postWriteDiagSource, uri string, ceiling time.Duration, est *DiagWaitEstimator) (diags []protocol.Diagnostic, fresh bool) {
	if diag == nil {
		return nil, false
	}
	if ceiling < 0 {
		// Disabled: return the last-known snapshot without waiting — it may
		// predate this write, so it is never fresh.
		return diag.Diagnostics(uri), false
	}
	if ceiling == 0 {
		ceiling = defaultPostWriteDiagWindow
	}
	// Inherit the CALLER's context rather than Background: this wait reaches
	// the daemon's per-agent boundary guard through the diagnostics proxy, and a
	// fresh Background context carries no logical-agent identity, so a sharded
	// agent's own workspace was refused as "pinned to <another project>".
	wctx, cancel := context.WithTimeout(ctx, est.window(ceiling))
	defer cancel()
	start := time.Now()
	d, err := diag.WaitNextDiagnostics(wctx, uri)
	if err == nil {
		// A publish landed during the wait, so it reflects this write.
		est.record(time.Since(start))
		return d, true
	}
	return d, false
}

// postWriteDiagSource is the narrow interface write/edit tools need to
// observe post-write diagnostic changes. Satisfied by *cache.Invalidator
// and the daemon's invProxy / lsppool.RoutingInvProxy.
type postWriteDiagSource interface {
	Diagnostics(uri string) []protocol.Diagnostic
	WaitNextDiagnostics(ctx context.Context, uri string) ([]protocol.Diagnostic, error)
}

// sizeSummary renders a "(N bytes, L lines, C chars)" suffix for write/edit
// responses. chars is the rune count (multibyte-aware): context-window limits
// are character-denominated, so byte-only counts mislead on non-ASCII content
// (from dogfooding feedback).
func sizeSummary(content string) string {
	return fmt.Sprintf("(%d bytes, %d lines, %d chars)", len(content), displayLineCount(content), utf8.RuneCountInString(content))
}

// displayLineCount reports the intuitive number of lines in s: a final newline
// terminates the last line rather than starting a phantom empty one (so
// "a\nb\nc\n" is 3, not 4). Used for the read header and write summaries, where
// an agent expects the count it would see in an editor. Distinct from lineCount
// (deliberately generous) which guards the post-write stale-diagnostic check.
func displayLineCount(s string) int {
	if s == "" {
		return 0
	}
	n := strings.Count(s, "\n")
	if !strings.HasSuffix(s, "\n") {
		n++
	}
	return n
}

// lineCount reports the number of source lines in s, generously (a trailing
// newline counts as an extra empty line). Used to decide whether a post-write
// diagnostic points beyond the file's current end. Being generous biases the
// out-of-range check toward NOT down-ranking a borderline last-line diagnostic.
func lineCount(s string) int {
	if s == "" {
		return 0
	}
	return strings.Count(s, "\n") + 1
}

// renderDiagGroup appends up to maxPerCategory diagnostics under label, then a
// "…(+N more)" overflow line.
func renderDiagGroup(sb *strings.Builder, label string, diags []protocol.Diagnostic) {
	const maxPerCategory = 3
	for i, x := range diags {
		if i >= maxPerCategory {
			fmt.Fprintf(sb, "\n  %s: …(+%d more)", label, len(diags)-maxPerCategory)
			return
		}
		fmt.Fprintf(sb, "\n  %s L%d: %s", label, x.Range.Start.Line+1, x.Message)
	}
}

// diagIdentity is the line-shift-robust identity of a diagnostic within one
// file: its message plus (stringified) code, deliberately excluding the line.
// Excluding the line lets us recognise a diagnostic the language server carried
// over from before a write even when the edit inserted or removed lines above
// it — the case where an identity keyed on the line would mis-read a shifted
// pre-existing diagnostic as brand new.
type diagIdentity struct {
	message string
	code    string
}

func identityOf(d protocol.Diagnostic) diagIdentity {
	code := ""
	if d.Code != nil {
		code = fmt.Sprint(d.Code)
	}
	return diagIdentity{message: d.Message, code: code}
}

// isReindexLagClass reports whether msg belongs to a gopls diagnostic class that
// an edit most commonly RESOLVES yet the server keeps reporting for a beat while
// it re-indexes — the exact phantom breakage that is the single most-reported
// dogfooding friction. A member of this class that is absent before a write but
// appears after it, on a line the edit touched, is far more likely re-index lag
// than genuine breakage.
func isReindexLagClass(msg string) bool {
	switch {
	case strings.HasPrefix(msg, "undefined:"):
		return true
	case strings.Contains(msg, "imported and not used"):
		return true
	case strings.Contains(msg, "declared and not used"), strings.Contains(msg, "declared but not used"):
		return true
	default:
		return false
	}
}

// isMissingImport reports whether msg is gopls's `undefined: X` for a package X
// the file uses without importing.
func isMissingImport(msg string, missingImport func(string) bool) bool {
	if missingImport == nil {
		return false
	}
	name, ok := strings.CutPrefix(msg, "undefined: ")
	return ok && missingImport(strings.TrimSpace(name))
}

func lineWithin(line, lo, hi int) bool { return line >= lo && line <= hi }

// changedLineRange reports the 0-based inclusive span of lines in after that
// differ from before, by trimming the common leading and trailing lines. ok is
// false when before is empty or unknown (so the caller must not assume any span
// is "touched") or when the two are identical. A pure deletion collapses to the
// single join-point line. Used only to gate the conservative re-index-lag
// suppression to diagnostics near the edit; the core differencing does not need
// it.
func changedLineRange(before, after string) (lo, hi int, ok bool) {
	if before == "" || before == after {
		return 0, 0, false
	}
	b := strings.Split(before, "\n")
	a := strings.Split(after, "\n")
	p := 0
	for p < len(a) && p < len(b) && a[p] == b[p] {
		p++
	}
	s := 0
	for s < len(a)-p && s < len(b)-p && a[len(a)-1-s] == b[len(b)-1-s] {
		s++
	}
	lo = p
	hi = max(len(a)-1-s,
		// pure deletion: attribute to the join point
		lo)
	return lo, hi, true
}

// isRenderedSeverity reports whether a diagnostic severity participates in the
// differential — only errors and warnings are rendered, so only they are matched
// and classified.
func isRenderedSeverity(s protocol.DiagnosticSeverity) bool {
	return s == protocol.SevError || s == protocol.SevWarning
}

// matchPre claims, for each not-yet-dropped post diagnostic (error/warning), one
// unclaimed pre diagnostic of the same identity for which ok reports the pair a
// match — marking both. It mutates preClaimed and dropped in place, so callers
// chain passes with progressively looser predicates over the same masks.
func matchPre(pre, post []protocol.Diagnostic, preClaimed, dropped []bool, ok func(preD, postD protocol.Diagnostic) bool) {
	for i := range post {
		if dropped[i] || !isRenderedSeverity(post[i].Severity) {
			continue
		}
		id := identityOf(post[i])
		for j := range pre {
			if preClaimed[j] || identityOf(pre[j]) != id || !ok(pre[j], post[i]) {
				continue
			}
			preClaimed[j] = true
			dropped[i] = true
			break
		}
	}
}

// matchCarriedOver decides which post diagnostics are carried over from the
// pre-write set (dropped) and, symmetrically, which pre diagnostics are still
// present (preClaimed). It matches in two passes to close the equal-count
// message-swap hole — an edit that RESOLVES a pre-existing (message,code) on a
// touched line while INTRODUCING a genuinely-new one with the identical
// (message,code) elsewhere:
//
//   - Pass 1 (exact line): a post diagnostic on the SAME line as an unclaimed pre
//     diagnostic of the same identity is unambiguously carried over — drop it.
//   - Pass 2 (line-shift robustness): a post diagnostic whose identity matches an
//     unclaimed pre diagnostic sitting OUTSIDE the edit's touched range is a
//     (possibly line-shifted) pre-existing error — drop it. A pre diagnostic
//     INSIDE the touched range is ambiguous (the edit may have fixed it), so it
//     does NOT license dropping a same-identity post diagnostic: err toward
//     SHOWING. When the touched range is unknown we cannot reason about position,
//     so pass 2 falls back to identity-only matching (line ignored), preserving
//     the original count-aware behaviour.
func matchCarriedOver(pre, post []protocol.Diagnostic, touchedLo, touchedHi int, touchedOK bool) (preClaimed, dropped []bool) {
	preClaimed = make([]bool, len(pre))
	dropped = make([]bool, len(post))
	matchPre(pre, post, preClaimed, dropped, func(preD, postD protocol.Diagnostic) bool {
		return preD.Range.Start.Line == postD.Range.Start.Line
	})
	matchPre(pre, post, preClaimed, dropped, func(preD, _ protocol.Diagnostic) bool {
		return !touchedOK || !lineWithin(int(preD.Range.Start.Line), touchedLo, touchedHi)
	})
	return preClaimed, dropped
}

// diffFileDiagnostics splits the edited file's post-write diagnostics relative to
// its pre-write set. It is the core of differential post-write diagnostics — the
// fix for the #1 dogfooding complaint that the write response reported STALE
// errors the same edit had already fixed.
//
//   - Every diagnostic carried over from before the write is DROPPED (a
//     pre-existing problem, or a stale copy of one the edit just resolved that
//     the server has not cleared). Matching is by (message, code): exact-line
//     first, then line-shift-tolerant for pre diagnostics OUTSIDE the touched
//     range (see matchCarriedOver).
//   - Among the genuinely new diagnostics, an ERROR of a known re-index-lag class
//     (undefined / imported-and-not-used / declared-and-not-used) that lands on a
//     line the edit touched is separated into likelyStale rather than reported as
//     fresh breakage. likelyStale is still surfaced, just clearly labelled.
//
// Guarantee (honest): a genuinely new diagnostic is never dropped when its
// (message,code) is absent from the pre-write set, or when it matches a pre
// occurrence only INSIDE the touched range (that pre occurrence may have been the
// one the edit fixed). It can still be dropped in the residual case where its
// (message,code) exactly matches an untouched pre occurrence — indistinguishable
// from a carried-over error and treated as one. The bias is toward SHOWING a
// borderline diagnostic rather than hiding a real new one.
//
// missingImport (nil-safe) reports whether an undefined name is a package the
// new content uses without importing it: that is a broken build, never lag, so
// it stays fresh (see goMissingImport).
//
// Only error and warning severities are considered, matching the rendered set.
func diffFileDiagnostics(pre, post []protocol.Diagnostic, touchedLo, touchedHi int, touchedOK bool, missingImport func(string) bool) (fresh, likelyStale []protocol.Diagnostic) {
	_, dropped := matchCarriedOver(pre, post, touchedLo, touchedHi, touchedOK)
	for i := range post {
		if dropped[i] || !isRenderedSeverity(post[i].Severity) {
			continue
		}
		d := post[i]
		if d.Severity == protocol.SevError && isReindexLagClass(d.Message) &&
			touchedOK && lineWithin(int(d.Range.Start.Line), touchedLo, touchedHi) &&
			!isMissingImport(d.Message, missingImport) {
			likelyStale = append(likelyStale, d)
			continue
		}
		fresh = append(fresh, d)
	}
	return fresh, likelyStale
}

// standingPreExistingErrors counts the pre-write ERROR diagnostics that are still
// present after the write (carried over, hence dropped from the differential).
// These are real problems the edit neither introduced nor fixed; the differential
// view omits them, so callers surface a one-line heads-up lest an agent commit
// over them.
func standingPreExistingErrors(pre, post []protocol.Diagnostic, touchedLo, touchedHi int, touchedOK bool) int {
	preClaimed, _ := matchCarriedOver(pre, post, touchedLo, touchedHi, touchedOK)
	n := 0
	for j := range pre {
		if preClaimed[j] && pre[j].Severity == protocol.SevError {
			n++
		}
	}
	return n
}

// formatStandingPreExistingNote renders the omitted-pre-existing-issues heads-up,
// or "" when there is nothing standing. It is appended after the differential so
// a clean "no new errors" result never implies the file itself is clean.
func formatStandingPreExistingNote(n int) string {
	if n <= 0 {
		return ""
	}
	return fmt.Sprintf("\n(%d pre-existing %s in this file not shown — call diagnostics() for full state)", n, textfmt.Plural(n, "issue", "issues"))
}

// splitDifferential sorts the differential result into the three groups the
// response renders — hard errors, warnings, and probably-stale findings. A fresh
// diagnostic past the file's current end (newLineCount) is folded into the stale
// group: a diagnostic pointing past EOF is provably re-index lag after a
// structural edit that shrank the file.
//
// It is the single classification behind BOTH renderings — the prose block and
// the structured delta — so the two can never report different sets. In
// particular the errs group, and only it, is what fail_on_new_errors rolls a
// write back for: the stale group is the known re-index-lag class, which is
// exactly what must never trigger a rollback.
func splitDifferential(fresh, likelyStale []protocol.Diagnostic, newLineCount int) (errs, warns, stale []protocol.Diagnostic) {
	for _, x := range fresh {
		if newLineCount > 0 && int(x.Range.Start.Line) >= newLineCount {
			stale = append(stale, x)
			continue
		}
		if x.Severity == protocol.SevError {
			errs = append(errs, x)
		} else {
			warns = append(warns, x)
		}
	}
	stale = append(stale, likelyStale...)
	return errs, warns, stale
}

// formatDifferentialDiagnostics renders the differential result as a compact
// suffix appended to a write/edit response. Returns "" when nothing new.
func formatDifferentialDiagnostics(fresh, likelyStale []protocol.Diagnostic, newLineCount int) string {
	errs, warns, stale := splitDifferential(fresh, likelyStale, newLineCount)
	return renderDifferential(errs, warns, stale)
}

// renderDifferential renders pre-classified groups. Returns "" when all three
// are empty.
func renderDifferential(errs, warns, stale []protocol.Diagnostic) string {
	if len(errs) == 0 && len(warns) == 0 && len(stale) == 0 {
		return ""
	}
	var sb strings.Builder
	sb.WriteString("\ndiagnostics after write (new since this edit):")
	renderDiagGroup(&sb, "error", errs)
	renderDiagGroup(&sb, "warn", warns)
	renderDiagGroup(&sb, "stale?", stale)
	if len(stale) > 0 {
		sb.WriteString("\n  (stale? = almost certainly re-index lag — a class this edit resolves, or a diagnostic past the file's current end; call diagnostics() to confirm)")
	}
	return sb.String()
}
