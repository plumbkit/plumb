package mcp

import (
	"context"
	"fmt"
	"strings"
)

// Tool-coverage groups for the self-test. Every tool plumb registers must
// appear in exactly one group; the union is the contract the integration
// harness asserts against the live tools/list (cmd/smoke). When a new tool is
// added, add its name here in the matching tier or the parity guard fails.
//
// A tool-name ALIAS (internal/mcp/toolalias.go) never appears here: aliases are
// unadvertised by design, so listing one would break the tools/list parity the
// union exists to assert.
//
// The grouping doubles as the playbook's structure: each tier is exercised the
// same way (read-only, sandbox file, in-module scratch, or deferred), so the
// agent can follow one recipe per group.
var (
	selftestBootstrap = []string{"session_start", "daemon_info"}

	selftestLSPQuery = []string{
		"workspace_symbols", "get_definition", "explain_symbol",
		"file_outline", "find_references", "call_hierarchy",
		"type_hierarchy", "lsp_query", "diagnostics",
	}

	selftestReads = []string{
		"read_file", "read_symbol", "read_multiple_files",
		"find_files", "search_in_files", "file_status", "write_history",
	}

	selftestGitRead = []string{"git"}

	selftestTopology = []string{
		"topology_status", "topology_search", "topology_explore",
		"topology_impact", "topology_affected", "topology_routes",
		"structural_query", "workspace_search", "minimal_diff_review",
		"context_for_task",
	}

	selftestMemoryRead = []string{
		"list_memories", "read_memory", "search_memories", "relevant_memories",
	}

	selftestFSWrite = []string{
		"write_file", "edit_file", "copy_file", "rename_file", "delete_file",
		"transaction_apply", "change_set", "undo_edit", "find_replace", "file_diff",
	}

	selftestMemoryWrite = []string{"write_memory", "delete_memory"}

	selftestSession = []string{"rename_session", "workspace_sessions", "tool_feedback"}

	selftestCollab = []string{"share_intent", "leave_note", "check_messages", "share_findings"}

	selftestTasksConfig = []string{"run_task", "run_command", "agent_config"}

	selftestSymbolEdit = []string{
		"rename_symbol", "replace_symbol_body", "insert_before_symbol",
		"insert_after_symbol", "safe_delete_symbol", "move_symbol",
	}

	// selftestHarnessOnly names tools (and behaviours) that are unsafe or
	// non-deterministic to drive against the live workspace, so the agent does
	// not run git_init live; it creates a repo and is covered by the integration
	// harness (cmd/smoke). mutation_test is here for the same reason from the
	// other direction: it deliberately mutates a REAL source file and runs the
	// whole test suite per mutant, so a live self-test run would be minutes long
	// and would leave the workspace mutated if it were interrupted. Additional
	// smoke tests cover tool-list parity, strict mode rejection, transaction
	// rollback, and the allowed destructive reset tier.
	selftestHarnessOnly = []string{"git_init", "mutation_test"}
)

// selftestToolNames is the canonical flat list of every tool the self-test
// system covers (live playbook + integration harness). The integration parity
// guard asserts this equals the live tools/list set.
func selftestToolNames() []string {
	groups := [][]string{
		selftestBootstrap, selftestLSPQuery, selftestReads, selftestGitRead,
		selftestTopology, selftestMemoryRead, selftestFSWrite,
		selftestMemoryWrite, selftestSession, selftestCollab, selftestTasksConfig,
		selftestSymbolEdit, selftestHarnessOnly,
	}
	var out []string
	for _, g := range groups {
		out = append(out, g...)
	}
	return out
}

// SelftestToolNames returns a copy of the canonical tool-coverage list. Exported
// for the integration harness (cmd/smoke), which compares it against the live
// tools/list to catch a tool added without a checklist entry.
func SelftestToolNames() []string {
	names := selftestToolNames()
	out := make([]string, len(names))
	copy(out, names)
	return out
}

// SelftestPrompt returns a playbook that drives every registered tool against
// the live workspace, in a disposable sandbox, and reports a PASS/FAIL/SKIP
// table. It is the real-world complement to the cmd/smoke integration test:
// the actual agent exercises the actual tools, so it catches description and
// ergonomics problems a wire-level test cannot.
type SelftestPrompt struct{ workspacePrompt }

// NewSelftestPrompt constructs the self-test prompt. workspaceFn is the lazy
// resolver shared with the other workspace-aware prompts.
func NewSelftestPrompt(workspaceFn func(context.Context) string) *SelftestPrompt {
	return &SelftestPrompt{workspacePrompt{
		name:        "selftest",
		description: "Run a self-test of every plumb tool against a disposable sandbox, then report PASS/FAIL/SKIP.",
		workspaceFn: workspaceFn,
	}}
}

func (p *SelftestPrompt) Arguments() []PromptArgument { return wsArg() }

// Expand assembles the playbook. It is a thin orchestrator over per-section
// builders so each stays simple and individually editable.
func (p *SelftestPrompt) Expand(ctx context.Context, args map[string]string) ([]PromptMessage, error) {
	ws := resolveWS(ctx, args, p.workspaceFn)

	var b strings.Builder
	for _, section := range [][]string{
		selftestIntro(),
		selftestPreflight(ws),
		selftestSandboxSetup(),
		selftestTierA(),
		selftestTierB(),
		selftestTierC(),
		selftestDeferred(),
		selftestCleanup(),
		selftestReport(),
	} {
		b.WriteString(strings.Join(section, "\n"))
		b.WriteString("\n\n")
	}

	return []PromptMessage{
		{Role: "user", Content: PromptContent{Type: "text", Text: strings.TrimSpace(b.String())}},
	}, nil
}

// toolList renders a group as a back-ticked, comma-separated line. Every tool
// name therefore appears verbatim in the playbook, which the integrity test
// (TestSelftestPrompt_CoversEveryTool) relies on.
func toolList(names []string) string {
	quoted := make([]string, len(names))
	for i, n := range names {
		quoted[i] = "`" + n + "`"
	}
	return strings.Join(quoted, ", ")
}

func selftestIntro() []string {
	return []string{
		"# plumb self-test",
		"",
		"Exercise every plumb tool against **this live workspace** and report which work.",
		"This is a real-world check: you (the agent) drive the real tools, so it surfaces",
		"confusing descriptions or awkward parameters a wire-level test never sees.",
		"",
		"**Rules:**",
		"- All destructive operations stay inside a disposable sandbox you create below.",
		"- Never edit, move, or delete a file you did not create during this run.",
		"- Clean up everything at the end, even if a step fails (final section is mandatory).",
		"- For each tool, record PASS / FAIL / SKIP(reason) — do not stop on the first failure.",
	}
}

func selftestPreflight(ws string) []string {
	call := "session_start({})"
	if ws != "" {
		call = fmt.Sprintf("session_start({\"workspace\": %q})", ws)
	}
	return []string{
		"## 0. Preflight",
		"",
		fmt.Sprintf("Call `%s`.", call),
		"The first call may take up to ~2 minutes while the language server cold-starts —",
		"this is expected; do not abort. Record from the output: the **workspace root**, the",
		"**language**, and whether **topology** is enabled (a topology line appears when it is).",
		"Then call `daemon_info`.",
		"This step covers " + toolList(selftestBootstrap) + ".",
	}
}

func selftestSandboxSetup() []string {
	return []string{
		"## 1. Sandbox setup",
		"",
		"- **Filesystem sandbox:** create `selftest-sandbox/` under the workspace root and put",
		"  all Tier B files there. Everything in it is deleted at cleanup.",
		"- **Scratch package (Tier C only):** the language server only indexes files inside the",
		"  module/source tree, so symbol-edit tools need a real, compilable source file in a",
		"  package — not under a dot-dir. If the workspace language has an LSP (e.g. Go), create",
		"  one disposable source file in a new package directory and remember to delete it.",
		"  If the language has no LSP, SKIP Tier C with that reason.",
	}
}

func selftestTierA() []string {
	return []string{
		"## 2. Tier A — read-only (no mutation)",
		"",
		"Call each against existing content and check the shape of the result.",
		"",
		"- **LSP queries:** " + toolList(selftestLSPQuery) + ". First use `workspace_symbols`",
		"  to find a real symbol, then drive the position/name tools against it. If the language",
		"  server is unavailable, note whether the documented topology fallback engaged.",
		"  get_definition, explain_symbol, call_hierarchy and type_hierarchy are not listed unless",
		"  `[tools] profile = \"all\"`: if your client cannot call an unlisted tool, SKIP them",
		"  with reason \"hidden by default\".",
		"  lsp_query is listed and reaches all four: call it with op definition, hover, calls",
		"  and types against the same symbol and check each answer matches the named tool's.",
		"- **Reads:** " + toolList(selftestReads) + ". Read a known existing file; confirm",
		"  `read_file` emits the `# plumb-read mtime=…` header.",
		"- **Git (read-only):** " + toolList(selftestGitRead) + " with `status`, then `log`",
		"  `[\"-3\", \"--oneline\"]`. Do not run write/destructive subcommands here.",
		"- **Topology:** " + toolList(selftestTopology) + ". If topology is disabled, SKIP all",
		"  with reason \"topology disabled\".",
		"- **Memory (read):** " + toolList(selftestMemoryRead) + ". `list_memories` first, then",
		"  `read_memory` one of the names it returns and `search_memories` for a term from that",
		"  memory's body; `relevant_memories` against a file you read above. A workspace with no",
		"  memories yet is a PASS — note the empty result rather than SKIP.",
		"- **Tasks, commands & config:** " + toolList(selftestTasksConfig) + ". Call",
		"  `agent_config` with `describe` to read the resolved config (never `set` here), then",
		"  `run_task` a non-mutating slot such as `lint` or `build`. If no task is configured for",
		"  the workspace language, note that and SKIP `run_task` with that reason. SKIP `run_command`",
		"  unless a [[command]] allow-list entry exists — note the reason.",
	}
}

func selftestTierB() []string {
	return []string{
		"## 3. Tier B — filesystem sandbox",
		"",
		"Every operation targets a file you just created in `selftest-sandbox/`.",
		"",
		"- " + toolList(selftestFSWrite) + ": `write_file` a new file → `read_file` it (capture",
		"  the mtime) → `edit_file` with `expected_mtime` → `copy_file` it → `rename_file` the",
		"  copy → `file_diff` the two → `find_replace` (dry-run first, then apply) →",
		"  `transaction_apply` a small multi-file edit (happy path) → `delete_file` each.",
		"- **Memory (write):** " + toolList(selftestMemoryWrite) + ": `write_memory` a temp",
		"  memory named `selftest-temp`, confirm it, then `delete_memory` it.",
		"- **Session:** " + toolList(selftestSession) + ": read the current name via `daemon_info`,",
		"  `rename_session` to a temp name, then rename it back, and `tool_feedback` with",
		"  `tool: \"session_start\"` and a one-line `note` (it should acknowledge, nothing more).",
		"- **Cross-agent sharing (advisory):** " + toolList(selftestCollab) + ": call `share_intent`",
		"  with a short `body`, `leave_note` with a `body` and `to: \"next\"`, `check_messages`",
		"  with no arguments (it should report the note you just left, exactly once), and",
		"  `share_findings` with a short `summary`. If the matching `[collab]` flag",
		"  (`intents`/`knowledge_handoff`) is off (the default), it refuses with a clear enable hint —",
		"  that",
		"  is a PASS. When on, confirm the intent/note in `workspace_sessions` and the finding via",
		"  `search_memories`.",
	}
}

func selftestTierC() []string {
	return []string{
		"## 4. Tier C — symbol edits (LSP languages only)",
		"",
		"Against the disposable scratch source file from step 1 — never real source:",
		"",
		"- " + toolList(selftestSymbolEdit) + ": add a symbol, `insert_before_symbol` /",
		"  `insert_after_symbol` around it, `replace_symbol_body`, `rename_symbol`, then",
		"  `safe_delete_symbol` (it should refuse if external references exist — that is a PASS).",
		"- Delete the scratch file and its package directory when done.",
		"- If the workspace has no language server, SKIP this whole tier with that reason.",
	}
}

func selftestDeferred() []string {
	return []string{
		"## 5. Deferred to the integration harness (do NOT run live)",
		"",
		"These are unsafe or non-deterministic against a live workspace and are covered by",
		"`cmd/smoke` instead — mark them SKIP(\"integration harness\"):",
		"",
		"- " + toolList(selftestHarnessOnly) + ": `git_init` creates a repository, which would",
		"  leave a `.git` directory behind in the live workspace, and `mutation_test` mutates a",
		"  real source file and runs the whole suite per mutant. Do not call either; record",
		"  SKIP(\"integration harness\") for both.",
		"- Smoke tests also cover `transaction_apply` rollback on partial failure, strict-mode",
		"  rejection, tool-list parity, and the allowed destructive `git reset` tier.",
	}
}

func selftestCleanup() []string {
	return []string{
		"## 6. Cleanup (MANDATORY — run even if steps failed)",
		"",
		"- `delete_file` every file you created; remove `selftest-sandbox/` and the scratch",
		"  package directory.",
		"- `delete_memory` the `selftest-temp` memory if it still exists.",
		"- Restore the original session name.",
		"- Confirm `git status` shows no leftover sandbox or scratch paths.",
	}
}

func selftestReport() []string {
	return []string{
		"## 7. Report",
		"",
		"Print a markdown table with columns **Tool | Tier | Result | Note**, one row per tool,",
		"using PASS / FAIL / SKIP(reason). End with a one-line summary: counts of each result",
		"and a flat list of any FAILs. If a tool's description or parameters were confusing or",
		"the output was hard to parse, call that out explicitly — that feedback is the point.",
	}
}
