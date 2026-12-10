package treesitter

import (
	"strings"
	"testing"

	tsg "github.com/odvcencio/gotreesitter"
	"github.com/odvcencio/gotreesitter/grammars"
)

const mib = 1024 * 1024

// largeMarkdown builds a synthetic Markdown document of roughly targetKB. The
// Markdown grammar is GLR-heavy (~200 nodes/byte), so a few-hundred-KB document
// drives a large parse arena unless the per-parse memory budget bounds it.
func largeMarkdown(targetKB int) []byte {
	var b strings.Builder
	block := "## Section heading\n\nSome *emphasised* and **strong** text with a [link](http://x) " +
		"and `inline code`, plus a list:\n\n- one\n- two\n- three\n\n> a quote\n\n```go\nfunc f() {}\n```\n\n"
	for b.Len() < targetKB*1024 {
		b.WriteString(block)
	}
	return []byte(b.String())
}

// parseMarkdownBudget parses src under the given GOT_PARSE_MEMORY_BUDGET_MB and
// returns the tree. The caller releases it.
//
// The parse's own accounting is the measurement, deliberately, rather than a
// runtime.MemStats delta around the call. MemoryBudgetBytes and the stop reason
// are computed by the parser, so they are identical run to run and machine to
// machine; a HeapInuse delta is a sample of the Go heap at two instants and moves
// with GC timing, core count and whatever else the process has done.
// gotreesitter 1.0 reads the variable at each parse, so no cache needs resetting.
func parseMarkdownBudget(t *testing.T, src []byte, budgetMB string) *tsg.Tree {
	t.Helper()
	t.Setenv("GOT_PARSE_MEMORY_BUDGET_MB", budgetMB)
	tree, err := tsg.NewParser(grammars.MarkdownLanguage()).Parse(src)
	if err != nil || tree == nil {
		t.Fatalf("parse markdown: tree=%v err=%v", tree, err)
	}
	t.Cleanup(tree.Release)
	return tree
}

// TestParseMemoryBudgetBoundsLargeMarkdown is the regression guard for the daemon
// memory work: a per-parse memory budget must reach the parser and must stop a
// large GLR-heavy file at that budget rather than let its arena grow.
//
// It asserts, from gotreesitter's own per-parse accounting:
//
//  1. the CONTROL: with no budget the document parses to the end, so a stop below
//     is the budget's doing and the document does need more than the budget;
//  2. the budget REACHES the parser: MemoryBudgetBytes echoes the variable;
//  3. the budget BOUNDS the arena: the parse stops with ParseStopMemoryBudget and
//     its arena sits at the budget, not above it.
//
// History, so this is not "simplified" back into a trap. The original guard
// compared two runtime.MemStats HeapInuse deltas and skipped itself below an
// absolute 200 MB, so it passed by skipping on CI and failed on CI once a
// library change moved the figure, because a HeapInuse delta is not comparable
// across machines. The version after it bounded ArenaBytesAllocated by the
// budget, which stopped proving anything with gotreesitter 1.0: a parse that
// runs to the end reports 368 there whatever it used, so a bound on it passes
// with the budget ignored. A parse STOPPED by the budget reports the arena it
// had when it stopped, which is what the bound below reads.
func TestParseMemoryBudgetBoundsLargeMarkdown(t *testing.T) {
	const budgetMB = 4
	src := largeMarkdown(300)

	control := parseMarkdownBudget(t, src, "0")
	if control.ParseStoppedEarly() {
		t.Fatalf("with no budget the %d KB control stopped (%s); the document must parse to the end for the stop below to mean anything",
			len(src)/1024, control.ParseStopReason())
	}

	tree := parseMarkdownBudget(t, src, "4")
	rt := tree.ParseRuntime()
	t.Logf("large markdown (%d KB): MemoryBudgetBytes=%d (%d MiB), ArenaBytesAllocated=%d (%d MiB), stop=%q source=%q",
		len(src)/1024, rt.MemoryBudgetBytes, rt.MemoryBudgetBytes/mib,
		rt.ArenaBytesAllocated, rt.ArenaBytesAllocated/mib, tree.ParseStopReason(), rt.MemoryBudgetStopSource)

	if want := int64(budgetMB) * mib; rt.MemoryBudgetBytes != want {
		t.Fatalf("GOT_PARSE_MEMORY_BUDGET_MB not applied: MemoryBudgetBytes=%d, want %d — "+
			"the per-parse budget did not reach the parser, so nothing bounds the daemon's transient arena",
			rt.MemoryBudgetBytes, want)
	}
	if tree.ParseStopReason() != tsg.ParseStopMemoryBudget {
		t.Fatalf("a %d MiB budget did not stop the parse: stop reason %q, want %q",
			budgetMB, tree.ParseStopReason(), tsg.ParseStopMemoryBudget)
	}
	if rt.ArenaBytesAllocated <= 0 || rt.ArenaBytesAllocated > rt.MemoryBudgetBytes {
		t.Fatalf("budget did not bound the parse: arena=%d bytes (%d MiB), budget=%d bytes (%d MiB)",
			rt.ArenaBytesAllocated, rt.ArenaBytesAllocated/mib, rt.MemoryBudgetBytes, rt.MemoryBudgetBytes/mib)
	}
}

// TestParseMemoryBudgetLetsALargeDocumentComplete pins the other side of the
// budget: plumb's default (128 MiB) must not cut a Markdown file that is within
// the per-grammar size cap. The same parse stops at 16 MiB and completes at
// 32 MiB, so the default has a wide margin and a library change that made the
// grammar several times hungrier would show up here before it silently emptied
// large documents from the index.
func TestParseMemoryBudgetLetsALargeDocumentComplete(t *testing.T) {
	src := largeMarkdown(250)
	tree := parseMarkdownBudget(t, src, "128")
	if tree.ParseStoppedEarly() {
		t.Fatalf("a %d KB Markdown file stopped under the default 128 MiB budget (%s)", len(src)/1024, tree.ParseStopReason())
	}
	if tree.RootNode().HasError() {
		t.Fatalf("a %d KB Markdown file parsed with errors under the default budget", len(src)/1024)
	}
}

// TestParseMemoryBudgetTracksTheConfiguredValue pins the wiring itself: a
// DIFFERENT budget must produce a different MemoryBudgetBytes. Without this, the
// assertion above could be satisfied by a parser that hardcoded one budget and
// ignored the environment entirely.
func TestParseMemoryBudgetTracksTheConfiguredValue(t *testing.T) {
	src := largeMarkdown(50)
	for _, mb := range []int64{16, 64} {
		rt := parseMarkdownBudget(t, src, itoa(mb)).ParseRuntime()
		if want := mb * mib; rt.MemoryBudgetBytes != want {
			t.Errorf("GOT_PARSE_MEMORY_BUDGET_MB=%d: MemoryBudgetBytes=%d, want %d", mb, rt.MemoryBudgetBytes, want)
		}
	}
}

func itoa(v int64) string {
	if v == 0 {
		return "0"
	}
	var digits []byte
	for v > 0 {
		digits = append([]byte{byte('0' + v%10)}, digits...)
		v /= 10
	}
	return string(digits)
}
