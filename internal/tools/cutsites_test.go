package tools

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/plumbkit/plumb/internal/history"
	"github.com/plumbkit/plumb/internal/lsp/protocol"
	"github.com/plumbkit/plumb/internal/minchange"
	"github.com/plumbkit/plumb/internal/topology"
)

// leadNotice is the one line every cut result leads with, in the shared grammar.
var leadNotice = regexp.MustCompile(`^⚠ TRUNCATED — (\d+) of (\d+)(\+?) (\w+) shown`)

// cutSite is one row of the audit of every place a result is cut at a size cap:
// where the cap is, what the reader is told when it cuts, and a fixture on each
// side of it. A row is either a site that LEADS (its answer opens with the shared
// notice, within the first three lines, naming a count and the way to the rest)
// or one that does not and says why. Either way the site's own notice is asserted,
// so no row is a place where nothing is checked.
type cutSite struct {
	n      int      // the row of the audit this one is; 38 is a site the audit missed
	name   string   // the tool and its cap
	consts []string // the max… constants in internal/tools this row accounts for

	// lead sites. custom replaces the shared notice for a site that keeps its own
	// wording; remedy is what the notice must name as the way to the rest.
	lead   bool
	custom *regexp.Regexp
	remedy string

	// Sites that do not lead: own is the notice they carry instead, asserted over
	// the cap and absent under it, and why is the written reason it does not lead.
	own      string
	why      string
	uncapped bool // the site has no cap; why says how that was checked

	over, under func(t *testing.T) string
}

// capAllowList names caps that bound something no reader sees cut: an input
// ceiling, a retention bound, a refusal rather than a cut, a bound on an internal
// scan. Each entry says which. A cap that does cut a result belongs in a row of
// cutSites instead.
var capAllowList = map[string]string{
	"maxAnnotatedSymbols":          "names on one annotation line; the rest are counted inline as (+N more), which is the whole notice and sits beside what it qualifies",
	"maxCallerSites":               "call sites read as evidence for one finding; no list the reader sees is cut by it",
	"maxConflictScanBytes":         "bounds which conflicted files a failure report reads for hunk counts; a larger file is still listed by name, so no entry is cut",
	"maxDeletePaths":               "a batch over it is refused with an error naming the maximum, not cut",
	"maxFileStatusPaths":           "a batch over it is refused with an error naming the maximum, not cut",
	"maxEndOvershootLines":         "tolerance for an edit range that runs past the file's end; beyond it the edit is refused, nothing is cut",
	"maxGitBackgroundOutcomeBytes": "the stored outcome of a background git run, kept tail-first because that is where git and its hooks put the reason",
	"maxHealthErrorBytes":          "one quoted indexer error inside a single-line notice, already collapsed to one line",
	"maxLedgerFiles":               "bounds an in-memory ledger and evicts its oldest entry; it renders nothing",
	"maxUndoEntries":               "retention bound of the undo store; a path past it is reported as not undoable by undo_edit",
	"maxUndoSnapshotBytes":         "retention bound of the undo store; a file past it is reported as not undoable by undo_edit",
	"outlineMaxBytes":              "a file over it is refused with an error naming its size, not cut",
	"rankMaxDocBytes":              "ranking input, never shown",
	"readSearchMaxContextLines":    "ceiling on the context_lines argument, validated; not a bound on the output",
	"searchMaxContextLines":        "ceiling on the context_lines argument, validated; not a bound on the output",
	"scaleWalkMaxFiles":            "session_start's bounded file count; its Scale line states which figure it gave",
	"searchMaxLineBytes":           "a line over it is skipped, and the result's own summary counts the oversized lines it skipped",
	"toolFeedbackMaxBytes":         "a limit on the note the agent writes, nudged or refused on input; no answer is cut",
	"toolFeedbackHardMaxBytes":     "a limit on the note the agent writes, nudged or refused on input; no answer is cut",
	"defaultMaxFileBytes":          "find_replace's per-file scan limit (the max_file_bytes argument): a file over it is skipped before it is opened. A bound on the scan, not on a result, so it is outside this slice, but find_replace does not say it skipped one",
	"searchDefaultMaxFileBytes":    "search_in_files' per-file scan limit (the max_file_bytes argument): a file over it is skipped before it is opened, which the tool's description states. A bound on the scan, not on a result",
	"maxNames":                     "names the first five tests that killed one mutant, with the rest counted inline in the same line",
}

// cutSites is the audit. Rows are in the order of the sized-answers plan's table;
// 38 was not in it, and was found by TestCapConstantsAreAudited.
var cutSites = []cutSite{
	{
		n: 1, name: "search_in_files max_results", lead: true, remedy: "max_results=N",
		over: func(*testing.T) string {
			return formatSearchOutput(searchFiles(1, 3, 10), nil, searchInFilesArgs{MaxResults: 3}, false, true, 3, 0)
		},
		under: func(*testing.T) string {
			return formatSearchOutput(searchFiles(1, 3, 10), nil, searchInFilesArgs{MaxResults: 30}, false, false, 3, 0)
		},
	},
	{
		n: 2, name: "search_in_files 200 KiB output", consts: []string{"searchMaxOutputBytes"}, lead: true, remedy: "narrower path",
		over: func(*testing.T) string {
			return formatSearchOutput(searchFiles(5, 100, 600), nil, searchInFilesArgs{MaxResults: 5000}, false, false, 500, 0)
		},
		under: func(*testing.T) string {
			return formatSearchOutput(searchFiles(1, 3, 10), nil, searchInFilesArgs{MaxResults: 5000}, false, false, 3, 0)
		},
	},
	{
		n: 3, name: "search_in_files 30 s deadline", lead: true, remedy: "narrower path",
		over: func(*testing.T) string {
			return formatSearchOutput(searchFiles(1, 3, 10), nil, searchInFilesArgs{MaxResults: 30}, true, false, 3, 0)
		},
		under: func(*testing.T) string {
			return formatSearchOutput(searchFiles(1, 3, 10), nil, searchInFilesArgs{MaxResults: 30}, false, false, 3, 0)
		},
	},
	{
		n: 4, name: "find_files max_results", lead: true, remedy: "max_results=N",
		over: func(t *testing.T) string {
			t.Helper()
			return runFindFiles(t, map[string]any{"path": listTree(t), "max_results": 1})
		},
		under: func(t *testing.T) string {
			t.Helper()
			return runFindFiles(t, map[string]any{"path": listTree(t)})
		},
	},
	{
		n: 5, name: "read_file 200 KiB", consts: []string{"maxReadFileBytes"}, lead: true, remedy: "start_line=",
		over: func(t *testing.T) string {
			t.Helper()
			return readFileOut(t, map[string]any{"file_path": writeTextFile(t, cutRead())})
		},
		under: func(t *testing.T) string {
			t.Helper()
			return readFileOut(t, map[string]any{"file_path": writeTextFile(t, "hello\nworld\n")})
		},
	},
	{
		n: 6, name: "read_file pattern max_matches", consts: []string{"readSearchDefaultMaxMatches", "readSearchMaxMaxMatches"}, lead: true, remedy: "start_line=",
		over: func(t *testing.T) string {
			t.Helper()
			return readFileOut(t, map[string]any{"file_path": writeTextFile(t, cutLines("needle", 300)), "pattern": "needle", "max_matches": 3})
		},
		under: func(t *testing.T) string {
			t.Helper()
			return readFileOut(t, map[string]any{"file_path": writeTextFile(t, cutLines("needle", 300)), "pattern": "needle", "max_matches": 1000})
		},
	},
	{
		n: 7, name: "read_multiple_files, a cut file", lead: true, remedy: "read_file on each cut file",
		over: func(t *testing.T) string {
			t.Helper()
			dir := t.TempDir()
			return runTool(t, NewReadMultipleFiles(nil), map[string]any{"paths": []string{
				writeSiteFile(t, dir, "a.txt", cutRead()), writeSiteFile(t, dir, "b.txt", cutRead()),
			}})
		},
		under: func(t *testing.T) string {
			t.Helper()
			dir := t.TempDir()
			return runTool(t, NewReadMultipleFiles(nil), map[string]any{"paths": []string{
				writeSiteFile(t, dir, "a.txt", "one\n"), writeSiteFile(t, dir, "b.txt", "two\n"),
			}})
		},
	},
	{
		n: 8, name: "git 100 KiB", consts: []string{"maxGitBytes"}, lead: true, remedy: "start_line=",
		over: func(*testing.T) string {
			return formatGitOutput("show", cutLines("a line of git output padded to cross the response cap", 2500), false)
		},
		under: func(*testing.T) string { return formatGitOutput("show", cutLines("a line of git output", 5), false) },
	},
	{
		n: 9, name: "git log and blame, 200 lines", consts: []string{"maxGitLogLines"}, lead: true, remedy: "start_line=201",
		over:  func(*testing.T) string { return formatGitOutput("log", cutLines("a commit line", 300), false) },
		under: func(*testing.T) string { return formatGitOutput("log", cutLines("a commit line", 5), false) },
	},
	{
		n: 10, name: "git add, staged summary", consts: []string{"maxStagedPaths", "maxStagedSummaryBytes"}, lead: true, remedy: "start_line=41",
		over:  func(*testing.T) string { return formatStagedSummary(nameStatusLines(3540)) },
		under: func(*testing.T) string { return formatStagedSummary(nameStatusLines(3)) },
	},
	{
		n: 11, name: "git pattern window, 200 matches", consts: []string{"maxGitWindowMatches"}, lead: true, remedy: "start_line=",
		over: func(t *testing.T) string {
			t.Helper()
			return windowedGit(t, cutLines("match", 500))
		},
		under: func(t *testing.T) string {
			t.Helper()
			return windowedGit(t, cutLines("match", 5))
		},
	},
	{
		n: 12, name: "git failure streams", consts: []string{"maxGitErrStreamBytes", "maxGitErrStdoutLines"},
		own: "output truncated — re-run", why: "an error: its first line is the failure itself, and the quoted streams keep their tail, where the cause is. The cut is named after them with the command to re-run in a shell, which the plumb tools have no other way to offer for a failed child",
		over:  func(*testing.T) string { return gitFailure(cutLines("hook output line", 2000)) },
		under: func(*testing.T) string { return gitFailure("one short line\n") },
	},
	{
		n: 13, name: "run_task, run_command output", consts: []string{"maxTaskBytes", "maxTaskLines", "maxLiftedFailureLines"}, lead: true, remedy: "narrower target",
		over: func(t *testing.T) string {
			t.Helper()
			return runCommandOut(t, "1000")
		},
		under: func(t *testing.T) string {
			t.Helper()
			return runCommandOut(t, "10")
		},
	},
	{
		n: 14, name: "diff echo, 80 lines", consts: []string{"maxDiffLines"},
		own: "write_history", why: "a courtesy echo of a write that completed in full: the write's own receipt leads, and a banner above it would read as the write having been cut",
		over:  func(*testing.T) string { return unifiedDiff("a.txt", "", cutLines("added", 200)) },
		under: func(*testing.T) string { return unifiedDiff("a.txt", "", cutLines("added", 5)) },
	},
	{
		n: 15, name: "delete, copy, rename diffs", consts: []string{"maxResponseDiffBytes", "maxResponseDiffFiles"},
		own: "write_history lists them", why: "the same echo of a completed write; the files beyond the cap changed, and are counted",
		over:  func(*testing.T) string { return strings.Join(diffSections(sectionsOf(25)), "\n") },
		under: func(*testing.T) string { return strings.Join(diffSections(sectionsOf(3)), "\n") },
	},
	{
		n: 16, name: "find_replace diffs", consts: []string{"maxFindReplaceDiffBytes", "maxFindReplaceDiffFiles"},
		own: "more file(s) (diffs omitted)", why: "the same echo of a completed write, after a summary line that already counts every changed file",
		over: func(t *testing.T) string {
			t.Helper()
			return findReplaceDiffs(t, 25)
		},
		under: func(t *testing.T) string {
			t.Helper()
			return findReplaceDiffs(t, 3)
		},
	},
	{
		n: 17, name: "rename_symbol diffs", consts: []string{"maxRenameReportFiles", "maxRenameDiffFiles"},
		own: "more file(s) (diff omitted; use file_diff)", why: "the same echo of a completed write; the files beyond the cap are renamed and counted",
		over:  func(*testing.T) string { return renameFileDiffs(&protocol.WorkspaceEdit{}, fakeFiles(25)) },
		under: func(*testing.T) string { return renameFileDiffs(&protocol.WorkspaceEdit{}, fakeFiles(3)) },
	},
	{
		n: 18, name: "topology_affected packages", consts: []string{"defaultMaxPackages"}, lead: true, remedy: "max_results=N",
		over: func(*testing.T) string {
			return formatAffectedResult(affectedFixture(3, 4, true), topologyAffectedArgs{MaxResults: 3}, TestScope{})
		},
		under: func(*testing.T) string {
			return formatAffectedResult(affectedFixture(3, 4, false), topologyAffectedArgs{MaxResults: 50}, TestScope{})
		},
	},
	{
		n: 19, name: "topology_affected named tests", consts: []string{"maxNamedTests"}, lead: true, remedy: "run_task on the package target",
		over: func(*testing.T) string {
			return formatAffectedResult(affectedFixture(1, 45, false), topologyAffectedArgs{MaxResults: 50}, TestScope{})
		},
		under: func(*testing.T) string {
			return formatAffectedResult(affectedFixture(1, 5, false), topologyAffectedArgs{MaxResults: 50}, TestScope{})
		},
	},
	{
		n: 20, name: "topology_explore max_nodes", lead: true, remedy: "max_nodes=N",
		over: func(t *testing.T) string {
			t.Helper()
			store, _ := cutStoreWorkspace(t, 40)
			return runTool(t, NewTopologyExplore(func(context.Context) *topology.Store { return store }),
				map[string]any{"name": "CutSiteCentre", "depth": 1, "max_nodes": 3, "edge_kinds": []string{"calls"}})
		},
		under: func(t *testing.T) string {
			t.Helper()
			store, _ := cutStoreWorkspace(t, 4)
			return runTool(t, NewTopologyExplore(func(context.Context) *topology.Store { return store }),
				map[string]any{"name": "CutSiteCentre", "depth": 1, "max_nodes": 50, "edge_kinds": []string{"calls"}})
		},
	},
	{
		n: 21, name: "topology_impact max_nodes and callers", consts: []string{"maxCrossFileCallerSites"}, lead: true, remedy: "max_nodes=N",
		over:  func(*testing.T) string { return impactFixture(true, 0) },
		under: func(*testing.T) string { return impactFixture(false, 3) },
	},
	{
		n: 22, name: "topology_search limit", lead: true, remedy: "limit=N",
		over: func(t *testing.T) string {
			t.Helper()
			store, _ := cutStoreWorkspace(t, 40)
			return runTool(t, NewTopologySearch(func(context.Context) *topology.Store { return store }), map[string]any{"query": "cutsite", "limit": 3})
		},
		under: func(t *testing.T) string {
			t.Helper()
			store, _ := cutStoreWorkspace(t, 4)
			return runTool(t, NewTopologySearch(func(context.Context) *topology.Store { return store }), map[string]any{"query": "cutsite", "limit": 50})
		},
	},
	{
		n: 23, name: "workspace_search limit", lead: true, remedy: "limit=N",
		over: func(t *testing.T) string {
			t.Helper()
			store, ws := cutStoreWorkspace(t, 40)
			return runTool(t, NewWorkspaceSearch(func(context.Context) string { return ws }, func(context.Context) *topology.Store { return store }),
				map[string]any{"query": "cutsite", "limit": 3})
		},
		under: func(t *testing.T) string {
			t.Helper()
			store, ws := cutStoreWorkspace(t, 4)
			return runTool(t, NewWorkspaceSearch(func(context.Context) string { return ws }, func(context.Context) *topology.Store { return store }),
				map[string]any{"query": "cutsite", "limit": 50})
		},
	},
	{
		n: 24, name: "topology_routes limit", lead: true, remedy: "limit=N",
		over:  func(*testing.T) string { return formatRoutesReport(routeReport(5), nil, topologyRoutesArgs{Limit: 2}) },
		under: func(*testing.T) string { return formatRoutesReport(routeReport(5), nil, topologyRoutesArgs{Limit: 50}) },
	},
	{
		n: 25, name: "workspace_symbols 50", consts: []string{"maxWorkspaceSymbols"}, lead: true, remedy: "more specific query",
		over:  func(*testing.T) string { return formatWorkspaceSymbols("sym", symbolsOf(60)) },
		under: func(*testing.T) string { return formatWorkspaceSymbols("sym", symbolsOf(5)) },
	},
	{
		n: 26, name: "structural_query limit", lead: true, remedy: "limit=N",
		over: func(*testing.T) string {
			return formatStructuralFindings(structuralQueryArgs{Query: "long-functions", Limit: 2}, findingsOf(5))
		},
		under: func(*testing.T) string {
			return formatStructuralFindings(structuralQueryArgs{Query: "long-functions", Limit: 50}, findingsOf(5))
		},
	},
	{
		n: 27, name: "search_memories 50", consts: []string{"maxMemoryResults"}, lead: true, remedy: "mode=grep",
		over: func(t *testing.T) string {
			t.Helper()
			return runTool(t, cutMemories(t, 60), map[string]any{"pattern": "cutsite"})
		},
		under: func(t *testing.T) string {
			t.Helper()
			return runTool(t, cutMemories(t, 5), map[string]any{"pattern": "cutsite"})
		},
	},
	{
		n: 28, name: "context_for_task max_bytes", consts: []string{"contextDefaultMaxBytes", "contextMaxDocFiles", "contextMaxExpansionNodes", "contextMaxMemories", "contextMaxTaskBytes", "contextMinMaxBytes"},
		own: "omitted:", why: "the pack's omission footer is reserved out of max_bytes and counts each class it dropped; a leading line would have to be reserved from the same budget, which is the shared room accounting a later slice adds",
		over:  func(*testing.T) string { return packContextLines(packLinesOf(40, 120), 1200) },
		under: func(*testing.T) string { return packContextLines(packLinesOf(3, 40), 4000) },
	},
	{
		n: 29, name: "minimal_diff_review max_findings", consts: []string{"maxReviewDiffBytes", "maxReviewFileBytes"}, lead: true, remedy: "max_findings=N",
		over:  func(*testing.T) string { return reviewFixture(true) },
		under: func(*testing.T) string { return reviewFixture(false) },
	},
	{
		n: 30, name: "file_diff 100 KiB", consts: []string{"maxFileDiffBytes"}, lead: true, remedy: "context_lines=0",
		over: func(t *testing.T) string {
			t.Helper()
			dir := t.TempDir()
			return runTool(t, NewFileDiff(), map[string]any{
				"file_a": writeSiteFile(t, dir, "a.txt", cutLines("old line of a long file", 6000)),
				"file_b": writeSiteFile(t, dir, "b.txt", cutLines("new line of a long file", 6000)),
			})
		},
		under: func(t *testing.T) string {
			t.Helper()
			dir := t.TempDir()
			return runTool(t, NewFileDiff(), map[string]any{
				"file_a": writeSiteFile(t, dir, "a.txt", "one\n"), "file_b": writeSiteFile(t, dir, "b.txt", "two\n"),
			})
		},
	},
	{
		n: 31, name: "write_history limit and 192 KiB", consts: []string{"maxHistoryLimit", "defaultMaxDiffBytes", "maxAllowedDiffBytes", "maxTotalShowBytes", "maxShowOutputBytes"}, lead: true, remedy: "offset=",
		over:  func(*testing.T) string { return formatWriteHistoryResult(historyFixture(3, 3)) },
		under: func(*testing.T) string { return formatWriteHistoryResult(historyFixture(3, 20)) },
	},
	{
		n: 32, name: "check_messages and chat, 2,048 B per message", consts: []string{"maxReceiptRows"},
		own: "[truncated: received", why: "the cut is of a peer's message, inside a mail block the connection appends to ANOTHER tool's result; a banner at the top of that result would claim the tool's own answer was cut. The marker sits at the message it describes and says how many bytes arrived",
		over: func(*testing.T) string {
			c, m, _ := clampWithTruncationMarker(strings.Repeat("x", 3000), 2048)
			return c + m
		},
		under: func(*testing.T) string {
			c, m, _ := clampWithTruncationMarker(strings.Repeat("x", 300), 2048)
			return c + m
		},
	},
	{
		n: 33, name: "leave_note chat_budget_bytes", lead: true, custom: regexp.MustCompile(`TRUNCATED for delivery — only (\d+) of (\d+) bytes`), remedy: "resend",
		over: func(*testing.T) string {
			return formatNoteResult(strings.Repeat("x", 100), "bob", "conv-1", time.Hour, false, noteTarget{}, 20, false)
		},
		under: func(*testing.T) string {
			return formatNoteResult("short", "bob", "conv-1", time.Hour, false, noteTarget{}, 20, false)
		},
	},
	{
		n: 34, name: "post-write diagnostics, 3 per category", consts: []string{"maxCrossFileRows", "maxDeltaEntries", "maxLateFiles", "maxLateMessageBytes", "maxOwedLines"},
		own: "(+2 more)", why: "a receipt for a write that succeeded; the diagnostics are advisory and the overflow is counted on the line it belongs to, with the diagnostics tool named",
		over:  func(*testing.T) string { return diagGroup(5) },
		under: func(*testing.T) string { return diagGroup(2) },
	},
	{
		n: 35, name: "session_start lists", consts: []string{"maxListedBriefNames", "maxListedUserMemories", "maxStatLines"},
		own: "+4 more", why: "an orientation packet whose lists each end in +N more beside the list they cut; list_memories and read_file are the way on, and a banner would claim the whole packet was cut",
		over: func(*testing.T) string {
			return joinCappedNames(strings.Fields(strings.Repeat("name ", 12)), maxListedBriefNames)
		},
		under: func(*testing.T) string { return joinCappedNames([]string{"a", "b", "c"}, maxListedBriefNames) },
	},
	{
		n: 36, name: "find_references, diagnostics, call_hierarchy, type_hierarchy, lsp_query", uncapped: true,
		why: "no cap in the source (no max… constant in their files, and TestCapConstantsAreAudited would name one); the largest answer seen in stats.db was 9,680 bytes. A cap added later must arrive as a row here",
	},
	{
		n: 37, name: "client result limit", lead: true, remedy: "narrower call",
		over: func(*testing.T) string {
			got, _ := FitResultBudget("search_in_files", cutLines("internal/x.go: a matching line of text", 4000), "claude-code", 25000)
			return got
		},
		under: func(*testing.T) string {
			got, _ := FitResultBudget("search_in_files", cutLines("internal/x.go: a matching line", 20), "claude-code", 25000)
			return got
		},
	},
	{
		n: 38, name: "topology_impact reachability 4,800 B", consts: []string{"reachabilityMaxBytes"}, lead: true, remedy: "ask for less",
		over:  func(*testing.T) string { return capReachabilityBytes(cutLines("package/number/path", 2000)) },
		under: func(*testing.T) string { return capReachabilityBytes(cutLines("package/number/path", 5)) },
	},
}

// TestCutSites runs the audit: every row, over its cap and under it.
func TestCutSites(t *testing.T) {
	for _, s := range cutSites {
		t.Run(fmt.Sprintf("%02d_%s", s.n, strings.ReplaceAll(s.name, " ", "_")), func(t *testing.T) {
			switch {
			case s.uncapped:
				if strings.TrimSpace(s.why) == "" || s.over != nil || len(s.consts) != 0 {
					t.Errorf("an uncapped row carries its reason and nothing else: %+v", s)
				}
			case s.lead:
				assertLeads(t, s, s.over(t), s.under(t))
			default:
				assertExempt(t, s, s.over(t), s.under(t))
			}
		})
	}
}

// TestCutSites_NoRowIsMissing: every row of the plan's table is present once, so
// deleting a row to silence it fails here instead of passing.
func TestCutSites_NoRowIsMissing(t *testing.T) {
	seen := map[int]int{}
	for _, s := range cutSites {
		seen[s.n]++
	}
	for n := 1; n <= 38; n++ {
		if seen[n] != 1 {
			t.Errorf("row %d appears %d times in cutSites, want exactly once", n, seen[n])
		}
	}
	var leading []int
	for _, s := range cutSites {
		if s.lead {
			leading = append(leading, s.n)
		}
	}
	// The measurement the sized-answers plan asks for: how many sites lead.
	t.Logf("%d of %d sites lead with a notice: %v", len(leading), len(cutSites), leading)
}

// headLines is the first n lines of s.
func headLines(s string, n int) string {
	parts := strings.SplitN(s, "\n", n+1)
	return strings.Join(parts[:min(n, len(parts))], "\n")
}

// assertLeads: over the cap the notice is within the first three lines with a
// count and the named way on; under it there is no notice at all.
func assertLeads(t *testing.T, s cutSite, over, under string) {
	t.Helper()
	head := headLines(over, 3)
	if s.custom != nil {
		if !s.custom.MatchString(head) {
			t.Fatalf("the site's own notice is not in the first three lines:\n%s", head)
		}
		if !strings.Contains(head, s.remedy) {
			t.Errorf("the first three lines must name the way on (%q):\n%s", s.remedy, head)
		}
		if s.custom.MatchString(headLines(under, 3)) {
			t.Errorf("under the cap there must be no notice:\n%s", headLines(under, 3))
		}
		return
	}
	var line string
	for _, l := range strings.Split(head, "\n") {
		if leadNotice.MatchString(l) {
			line = l
			break
		}
	}
	if line == "" {
		t.Fatalf("no ⚠ TRUNCATED notice in the first three lines:\n%s", head)
	}
	m := leadNotice.FindStringSubmatch(line)
	shown, _ := strconv.Atoi(m[1])
	total, _ := strconv.Atoi(m[2])
	if shown > total || (m[3] == "" && shown == total) {
		t.Errorf("the counts must describe a cut (shown %d of %d%s): %s", shown, total, m[3], line)
	}
	if !strings.Contains(line, "More:") || !strings.Contains(line, s.remedy) {
		t.Errorf("the notice must name the way on (%q after More:): %s", s.remedy, line)
	}
	if strings.Contains(under, truncationMarker) {
		t.Errorf("under the cap there must be no notice:\n%s", headLines(under, 5))
	}
}

// assertExempt: a site that does not lead still carries its own notice over the
// cap and none under it, has a written reason, and really does not lead (a row
// whose answer starts leading must be moved up, not left here).
func assertExempt(t *testing.T, s cutSite, over, under string) {
	t.Helper()
	if strings.TrimSpace(s.why) == "" || s.own == "" {
		t.Fatalf("a site that does not lead needs a reason and the notice it carries instead: %+v", s)
	}
	if !strings.Contains(over, s.own) {
		t.Errorf("over the cap the site's own notice %q is missing:\n%s", s.own, headLines(over, 5))
	}
	if strings.Contains(under, s.own) {
		t.Errorf("under the cap the site's own notice %q must be absent:\n%s", s.own, headLines(under, 5))
	}
	if leadNotice.MatchString(headLines(over, 3)) || strings.HasPrefix(over, truncationMarker) {
		t.Errorf("this site now leads with the shared notice; make it a lead row")
	}
}

// capAuditSanity: a row that names constants names real ones.
func TestCutSites_ConstantsAreNotShared(t *testing.T) {
	seen := map[string]int{}
	for _, s := range cutSites {
		for _, c := range s.consts {
			if prev, dup := seen[c]; dup {
				t.Errorf("constant %s is in rows %d and %d", c, prev, s.n)
			}
			seen[c] = s.n
		}
	}
	for c := range capAllowList {
		if n, dup := seen[c]; dup {
			t.Errorf("constant %s is both allow-listed and in row %d", c, n)
		}
	}
}

// ---- fixtures specific to one row ----

func searchFiles(files, hits, width int) []*searchFileMatch {
	out := make([]*searchFileMatch, 0, files)
	for i := range files {
		fm := &searchFileMatch{relPath: fmt.Sprintf("f%02d.go", i)}
		for j := 1; j <= hits; j++ {
			fm.lines = append(fm.lines, fmt.Sprintf("%d:> %s", j, strings.Repeat("x", width)))
			fm.hitLineNums = append(fm.hitLineNums, j)
			fm.hits++
		}
		out = append(out, fm)
	}
	return out
}

func readFileOut(t *testing.T, args map[string]any) string {
	t.Helper()
	out, err := callReadFile(t, args)
	if err != nil {
		t.Fatalf("read_file: %v", err)
	}
	return out
}

func nameStatusLines(n int) string {
	var sb strings.Builder
	for i := range n {
		status := []string{"A", "M", "D"}[i%3]
		fmt.Fprintf(&sb, "%s\tvendor/pkg%03d/file%04d.go\n", status, i/50, i)
	}
	return sb.String()
}

func windowedGit(t *testing.T, out string) string {
	t.Helper()
	windowed, cut, err := applyGitWindow(out, gitWindow{Pattern: "match"})
	if err != nil {
		t.Fatalf("applyGitWindow: %v", err)
	}
	return formatGitOutputCut("log", windowed, true, cut)
}

func gitFailure(stderr string) string {
	err := gitCommandError("/repo", "commit", []string{"commit", "-m", "x"}, errors.New("exit status 1"), "", stderr, "", "")
	return err.Error()
}

func runCommandOut(t *testing.T, to string) string {
	t.Helper()
	out, err := runResolved(context.Background(), ResolvedCommand{
		Name: "cutsite", Argv: []string{"seq", "1", to}, WorkingDir: t.TempDir(), Timeout: 30 * time.Second, Provenance: "test",
	})
	if err != nil {
		t.Fatalf("runResolved: %v", err)
	}
	return out
}

func sectionsOf(n int) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = fmt.Sprintf("--- a/f%02d.go\n+++ b/f%02d.go\n@@ -1 +1 @@\n-a\n+b", i, i)
	}
	return out
}

func findReplaceDiffs(t *testing.T, files int) string {
	t.Helper()
	root := t.TempDir()
	changes := make([]fileChange, 0, files)
	for i := range files {
		changes = append(changes, fileChange{path: filepath.Join(root, fmt.Sprintf("f%02d.txt", i)), count: 1, oldData: []byte("a\n"), newData: []byte("b\n")})
	}
	var sb strings.Builder
	appendFindReplaceDiffs(context.Background(), &sb, &WriteDeps{}, changes, root)
	return sb.String()
}

func fakeFiles(n int) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = fmt.Sprintf("/w/f%02d.go", i)
	}
	return out
}

// affectedFixture is a topology_affected result with pkgs packages of tests each
// holding perPkg tests; the first is the package the change landed in.
func affectedFixture(pkgs, perPkg int, truncated bool) *affectedResult {
	res := &affectedResult{Truncated: truncated}
	for p := range pkgs {
		reason := reasonGraph
		if p == 0 {
			reason = reasonChanged
		}
		for i := range perPkg {
			res.Tests = append(res.Tests, affectedTest{
				Node:       topology.Node{Name: fmt.Sprintf("TestP%dN%02d", p, i), Path: fmt.Sprintf("pkg%d/x_test.go", p), StartLine: i + 1, Kind: "function"},
				Confidence: 0.9, Reason: reason,
			})
		}
	}
	return res
}

func impactFixture(truncated bool, callers int) string {
	centre := topology.Node{Name: "Centre", Path: "a.go", Kind: "function"}
	nb := &topology.Neighbourhood{
		Centre: centre, Truncated: truncated,
		Nodes: []topology.Node{{Name: "X", Path: "b.go", Kind: "function"}},
	}
	sites := make([]CallerSite, 0, callers)
	for range callers {
		sites = append(sites, CallerSite{})
	}
	return formatImpactResult(&topology.ImpactResult{Centre: centre, DependsOn: nb, DependedOnBy: &topology.Neighbourhood{Centre: centre}}, topologyImpactArgs{Name: "Centre"}, nil, sites)
}

func routeReport(n int) *topology.RouteReport {
	rep := &topology.RouteReport{}
	for i := range n {
		rep.Bindings = append(rep.Bindings, topology.RouteBinding{Framework: topology.FrameworkNetHTTP, Method: "GET", Route: fmt.Sprintf("/r%d", i), Path: "main.go", Line: i + 1})
	}
	return rep
}

func symbolsOf(n int) []protocol.SymbolInformation {
	out := make([]protocol.SymbolInformation, n)
	for i := range out {
		out[i] = protocol.SymbolInformation{Name: fmt.Sprintf("sym%03d", i), Kind: protocol.SKFunction, Location: protocol.Location{URI: "file:///w/f.go"}}
	}
	return out
}

func findingsOf(n int) []structFinding {
	out := make([]structFinding, n)
	for i := range out {
		out[i] = structFinding{path: "a.go", line: i + 1, kind: "function", name: fmt.Sprintf("F%d", i), detail: "90 lines"}
	}
	return out
}

func packLinesOf(n, width int) []packLine {
	out := make([]packLine, n)
	for i := range out {
		out[i] = packLine{text: fmt.Sprintf("%03d %s", i, strings.Repeat("r", width)), prio: i}
	}
	return out
}

func reviewFixture(truncated bool) string {
	r := minchange.Report{
		FilesReviewed: 1, Truncated: truncated,
		Findings: []minchange.Finding{{Kind: "thin-wrapper", File: "a.go", Line: 1, Rationale: "r", Evidence: "e"}},
	}
	return formatReview(r, minimalDiffReviewArgs{Mode: "working", BaseRef: "HEAD"}, nil, nil)
}

func historyFixture(entries, limit int) writeHistoryResult {
	res := writeHistoryResult{Mode: "list", Workspace: "/w", Limit: limit}
	for i := range entries {
		res.Entries = append(res.Entries, history.Entry{Seq: int64(i + 1), At: time.Unix(1_700_000_000, 0), Op: "write", Tool: "edit_file", Path: "a.go"})
	}
	return res
}

func diagGroup(n int) string {
	var sb strings.Builder
	diags := make([]protocol.Diagnostic, n)
	renderDiagGroup(&sb, "error", diags)
	return sb.String()
}
