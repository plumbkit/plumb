package config

// fields_registry.go holds the registry data literal consumed by fields.go.
// One entry per editable config field; descriptions and reload tiers are the
// canonical copies (the TUI Settings screen reads them from here). Per-language
// families ([lsp.<lang>], [tasks.<lang>]) are single template entries whose
// "<lang>" segment is substituted at display time.
//
// Safety defaults to SafetyDenied (the zero value); the agent allowlist is
// opened explicitly in fields_agent.go.

var minZero = int64(0)

// maxWakeWindow mirrors maxCollabWakeWindowSeconds so the Settings screen refuses
// a value validateCollab would reject on save.
var maxWakeWindow = int64(maxCollabWakeWindowSeconds)

var maxHoldout = int64(MaxHoldoutPercent)

var registryData = []Field{
	// --- Daemon (the account-wide service) ---
	{
		Key: "daemon.account_authority", Type: FieldBool, ReloadTier: ReloadRestart,
		Description: "One daemon per account: resolve the daemon, its sockets and its state from the OS account instead of this shell's HOME/XDG. Restart to apply. Off restores the environment-derived directories — the account launch lock is still taken.",
	},
	{
		Key: "daemon.tool_exec_timeout", Type: FieldDuration, ReloadTier: ReloadNextSession,
		Description: "Cap on one read_file call, so a stalled network, iCloud or FUSE mount returns an error instead of hanging. New connections use it. 0 disables.",
	},
	{
		Key: "daemon.write_timeout", Type: FieldDuration, ReloadTier: ReloadNextSession,
		Description: "Cap on one response write to a client that has stopped reading; the connection is then closed. New connections use it. 0 disables.",
	},

	// --- Appearance / Logging ---
	{
		Key: "ui.theme", Type: FieldEnum, ReloadTier: ReloadLive,
		Description: "Colour theme for the TUI and `plumb config show` syntax highlighting.",
	},
	{
		Key: "ui.path_style", Type: FieldEnum, ReloadTier: ReloadLive,
		AllowedValues: []string{"compact", "truncate-middle", "full"},
		Description:   "How workspace folder paths are abbreviated in the Sessions sidebar.",
	},
	{
		Key: "log_level", Type: FieldEnum, ReloadTier: ReloadLive,
		AllowedValues: []string{"debug", "info", "warn", "error"},
		Description:   "Daemon log verbosity. Applies live via the control socket.",
	},
	{
		Key: "log_format", Type: FieldEnum, ReloadTier: ReloadRestart,
		AllowedValues: []string{"text", "json"},
		Description:   "Daemon log encoding: human-readable text or structured JSON.",
	},
	{
		Key: "log_file", Type: FieldString, ReloadTier: ReloadRestart,
		Description: "Path the daemon writes logs to. Enter to edit; blank uses the default cache dir.",
	},
	{
		Key: "web.port", Type: FieldInt, ReloadTier: ReloadNextSession, Min: &minZero,
		Description: "Loopback TCP port for the opt-in web UI (`plumb web`). Bound to 127.0.0.1 only; applied on the next `plumb web`. Default 8870.",
	},

	// --- Editing / Walk ---
	{
		Key: "edits.strict", Type: FieldBool, ReloadTier: ReloadLive,
		Description: "Require a prior read_file (matching mtime) before edit_file.",
	},
	{
		Key: "edits.show_write_diff", Type: FieldBool, ReloadTier: ReloadLive,
		Description: "Append a diff to every content-changing write response (create, update, delete, rename, copy, revert).",
	},
	{
		Key: "edits.relay_write_diff", Type: FieldBool, ReloadTier: ReloadLive,
		Description: "Ask the agent to show each write response's diff to the user in its reply.",
	},
	{
		Key: "edits.block_dirty_writes", Type: FieldBool, ReloadTier: ReloadLive,
		Description: "Refuse a destructive write to a pre-existing dirty file unless dirty_ok. Set false to disable.",
	},
	{
		Key: "edits.fsync", Type: FieldBool, ReloadTier: ReloadLive,
		Description: "Fsync temp file + parent directory before acknowledging a write (crash durability). Set false to disable. Daemon-global: resolved from global config, a per-project override is ignored.",
	},
	{
		Key: "edits.rate_limit_per_minute", Type: FieldInt, ReloadTier: ReloadLive, Min: &minZero,
		Description: "Max write ops per session per minute. 0 disables limiting.",
	},
	{
		Key: "edits.post_write_diagnostics_ms", Type: FieldInt, ReloadTier: ReloadLive, Min: &minZero,
		Description: "How long write tools wait for the LSP to re-publish diagnostics. 0 disables.",
	},
	{
		Key: "edits.concurrent_write_skew_ms", Type: FieldInt, ReloadTier: ReloadLive, Min: &minZero,
		Description: "Clock-skew allowance for edit_file's concurrent-write detector. Raise on network mounts.",
	},
	{
		Key: "edits.post_write_cross_file", Type: FieldBool, ReloadTier: ReloadLive,
		Description: "After a write, flag NEW errors the edit introduced in OTHER files (vs a pre-write baseline).",
	},
	{
		Key: "edits.compile_gate", Type: FieldBool, ReloadTier: ReloadLive,
		Description: "With fail_on_new_errors, compile a Go change before writing it and refuse one that does not compile.",
	},
	{
		Key: "edits.post_write_cross_file_settle_ms", Type: FieldInt, ReloadTier: ReloadLive, Min: &minZero,
		Description: "Bounded grace the cross-file sweep waits for dependent-file diagnostics to land. 0 compares immediately.",
	},
	{
		Key: "walk.refuse_home_roots", Type: FieldBool, ReloadTier: ReloadLive,
		Description: "Refuse walks rooted at $HOME or a protected dir (macOS TCC prompt guard).",
	},

	// --- History ---
	{
		Key: "history.enabled", Type: FieldBool, ReloadTier: ReloadLive,
		Description: "Record a diff of every file write plumb makes in history.db (plumb history).",
	},
	{
		Key: "history.sensitive_globs", Type: FieldList, ReloadTier: ReloadLive,
		Description: "Paths whose writes are recorded as metadata only (no diff).",
	},
	{
		Key: "history.max_content_bytes", Type: FieldInt, ReloadTier: ReloadLive, Min: &minZero,
		Description: "Files larger than this are recorded as metadata only (clamped at 8 MiB).",
	},
	{
		Key: "history.max_diff_bytes", Type: FieldInt, ReloadTier: ReloadLive, Min: &minZero,
		Description: "Diffs larger than this are recorded as metadata only.",
	},

	// --- Indexing (topology) ---
	{
		Key: "topology.enabled", Type: FieldBool, ReloadTier: ReloadLive,
		Description: "Enable the SQLite/FTS5 semantic index at <ws>/.plumb/topology.db.",
	},
	{
		Key: "topology.resync_on_attach", Type: FieldBool, ReloadTier: ReloadNextSession,
		Description: "Trigger a full topology resync each time the workspace attaches.",
	},
	{
		Key: "topology.watch", Type: FieldBool, ReloadTier: ReloadNextSession,
		Description: "OS-level file watching: re-index a file the moment it changes on disk.",
	},
	{
		Key: "topology.max_file_size_bytes", Type: FieldInt, ReloadTier: ReloadNextSession, Min: &minZero,
		Description: "Cap on file size considered for extraction (bytes). 0 uses the 512 KiB default.",
	},
	{
		Key: "topology.extract_timeout_seconds", Type: FieldInt, ReloadTier: ReloadNextSession, Min: &minZero,
		Description: "Cap on how long one file's parse may take before it is abandoned (seconds). May lower the built-in 2-minute ceiling but not remove it; 0 means the ceiling.",
	},
	{
		Key: "topology.resync_batch", Type: FieldInt, ReloadTier: ReloadNextSession, Min: &minZero,
		Description: "Files a full resync extracts before pausing. 0 disables pacing.",
	},
	{
		Key: "topology.resync_pause_ms", Type: FieldInt, ReloadTier: ReloadNextSession, Min: &minZero,
		Description: "Pause inserted after each resync batch (ms). 0 disables pacing.",
	},
	{
		Key: "topology.resync_interval_minutes", Type: FieldInt, ReloadTier: ReloadNextSession, Min: &minZero,
		Description: "Periodic full-resync fallback interval. Suppressed while watching; 0 disables.",
	},
	{
		Key: "topology.exclude_patterns", Type: FieldList, ReloadTier: ReloadNextSession,
		Description: "Extra globs the indexer skips, on top of .gitignore and the built-in " +
			"skip list — for a tree the repo tracks on purpose. \"a/b\" matches a path, " +
			"\"*.go\" a base name. A pattern matching everything is refused. Enter to edit.",
	},

	// --- Quality ---
	{
		Key: "quality.enabled", Type: FieldBool, ReloadTier: ReloadNextSession,
		Description: "Run offline post-write analysers (golangci-lint, …) on changed files.",
	},
	{
		Key: "quality.mode", Type: FieldEnum, ReloadTier: ReloadNextSession,
		AllowedValues: []string{"background", "sync"},
		Description:   "background: findings on next request. sync: block and append inline.",
	},
	{
		Key: "quality.timeout_ms", Type: FieldInt, ReloadTier: ReloadNextSession, Min: &minZero,
		Description: "Per-analyser run timeout in milliseconds.",
	},
	{
		Key: "quality.max_findings_per_file", Type: FieldInt, ReloadTier: ReloadNextSession, Min: &minZero,
		Description: "Cap on findings appended per file to keep responses bounded.",
	},
	{
		Key: "quality.analysers", Type: FieldList, ReloadTier: ReloadNextSession,
		Description: "Which analysers to run (e.g. golangci-lint). Enter to edit the list.",
	},

	// --- Git ---
	{
		Key: "git.allow_writes", Type: FieldBool, ReloadTier: ReloadLive,
		Description: "Gate the safe-write tier (add, commit, switch, branch/tag create, stash, rebase of an unshared branch).",
	},
	{
		Key: "git.allow_destructive", Type: FieldBool, ReloadTier: ReloadLive,
		Description: "Gate reset/clean/checkout/restore/other rebases/revert/cherry-pick (each call also needs confirm).",
	},
	{
		Key: "git.allow_push", Type: FieldBool, ReloadTier: ReloadLive,
		Description: "Gate push/fetch/pull (each call also needs confirm). Protected branches stay safe.",
	},
	{
		Key: "git.protected_branches", Type: FieldList, ReloadTier: ReloadLive,
		Description: "Branches never force-pushed, even with allow_push, nor rebased as a write. Enter to edit.",
	},
	{
		Key: "git.commit_trailer", Type: FieldBool, ReloadTier: ReloadLive,
		Description: "Stamp each plumb-mediated commit with a Plumb-Session: <session-name> trailer.",
	},
	{
		Key: "git.write_timeout", Type: FieldDuration, ReloadTier: ReloadLive,
		Description: "How long to wait for a commit/reset git child (hooks included) before killing it.",
	},
	{
		Key: "git.detach_after", Type: FieldDuration, ReloadTier: ReloadLive,
		Description: "How long a git write call waits before returning \"still running in the background\".",
	},

	// --- Session ---
	{
		Key: "session.idle_threshold_minutes", Type: FieldInt, ReloadTier: ReloadLive, Min: &minZero,
		Description: "Minutes with no tool call before a session shows the idle marker (cosmetic).",
	},
	{
		Key: "session.eviction_ttl_minutes", Type: FieldInt, ReloadTier: ReloadLive, Min: &minZero,
		Description: "Minutes idle before the daemon force-closes a connection. 0 disables eviction.",
	},
	{
		Key: "session.persist_state", Type: FieldBool, ReloadTier: ReloadNextSession,
		Description: "Persist read-tracking + pinned workspace + session name so they survive a daemon restart (rehydrated on proxy reconnect).",
	},
	{
		Key: "session.persist_state_ttl_minutes", Type: FieldInt, ReloadTier: ReloadLive, Min: &minZero,
		Description: "Minutes persisted per-connection state lingers before the daemon prunes it. Default 1440 (24h).",
	},

	// --- Memory ---
	{
		Key: "memory.enabled", Type: FieldBool, ReloadTier: ReloadNextSession,
		Description: "The memory.db FTS5 index. Off ⇒ search_memories uses grep only.",
	},
	{
		Key: "memory.generated_summaries", Type: FieldBool, ReloadTier: ReloadNextSession,
		Description: "Rule-based episodic summaries (no LLM) written when a session goes idle.",
	},
	{
		Key: "memory.inject_hints", Type: FieldBool, ReloadTier: ReloadNextSession,
		Description: "Append a \"[Hint: relevant memory …]\" block to path-bearing tool responses.",
	},
	{
		Key: "memory.hint_budget_bytes", Type: FieldInt, ReloadTier: ReloadNextSession, Min: &minZero,
		Description: "Byte cap on an injected hint block.",
	},
	{
		Key: "memory.episodic_budget_bytes", Type: FieldInt, ReloadTier: ReloadNextSession, Min: &minZero,
		Description: "Byte cap on the session_start \"last session\" summary.",
	},
	{
		Key: "memory.max_hints", Type: FieldInt, ReloadTier: ReloadNextSession, Min: &minZero,
		Description: "Max memories hinted per response.",
	},
	{
		Key: "memory.idle_summary_minutes", Type: FieldInt, ReloadTier: ReloadNextSession, Min: &minZero,
		Description: "Idle threshold for episodic generation. 0 falls back to session.idle_threshold_minutes.",
	},
	{
		Key: "memory.generated_memory_keep", Type: FieldInt, ReloadTier: ReloadNextSession, Min: &minZero,
		Description: "Newest episodic-* markdown memories retained per workspace. 0 disables pruning.",
	},

	// --- Context ---
	{
		Key: "context.hints", Type: FieldBool, ReloadTier: ReloadLive,
		Description: "Advisory context hints from lifecycle hooks: a few selectors and locations (never source) when a prompt names code, after a resume or compaction, and when a subagent starts. At most 1 KiB a turn and 8 KiB per agent. Default on; `plumb hooks install` adds the hint-only hooks unless given --no-context, and PLUMB_CONTEXT_HINTS=on|off overrides this.",
	},
	{
		Key: "context.holdout_percent", Type: FieldInt, ReloadTier: ReloadLive, Min: &minZero, Max: &maxHoldout,
		Description: "Share of sessions (0-100) whose context hints are composed and charged but never sent, recorded as withheld so `plumb hooks uptake` can compare follow-through with and without hints. A session keeps its arm for life, subagents included. Default 0.",
	},

	// --- Collab ---
	// All [collab] fields are ReloadLive: applyProjectConfig swaps the whole
	// block into the session view on every attach / re-pin / reload, and every
	// consumer reads it through collabConfig() per call.
	{
		Key: "collab.peer_awareness", Type: FieldBool, ReloadTier: ReloadLive,
		Description: "Tier-1 passive peer awareness: topology-annotated recent writes, peer-activity hints, and the session_start peer digest. Default on.",
	},
	{
		Key: "collab.hint_budget_bytes", Type: FieldInt, ReloadTier: ReloadLive, Min: &minZero,
		Description: "Byte cap on any injected peer-signal block (peer-activity hint, session_start peer digest).",
	},
	{
		Key: "collab.intents", Type: FieldBool, ReloadTier: ReloadLive,
		Description: "Tier-2 opt-in: the share_intent tool and intent-aware write hints (agent-authored claims).",
	},
	{
		Key: "collab.mailbox", Type: FieldBool, ReloadTier: ReloadLive,
		Description: "Agent-to-agent messaging between sessions on THIS workspace: leave_note, check_messages, and delivery on tool results. Default on.",
	},
	{
		Key: "collab.cross_project", Type: FieldBool, ReloadTier: ReloadLive,
		Description: "Opt-in: also receive messages from sessions in OTHER workspaces. The recipient's decision — off means a cross-project send to you is refused up front, not silently dropped.",
	},
	{
		Key: "collab.max_exchanges", Type: FieldInt, ReloadTier: ReloadLive, Min: &minZero,
		Description: "Messages allowed in one conversation before replies are refused — the backstop against two agents talking indefinitely.",
	},
	{
		Key: "collab.chat_budget_bytes", Type: FieldInt, ReloadTier: ReloadLive, Min: &minZero,
		Description: "Byte cap on a single delivered message body.",
	},
	{
		Key: "collab.max_wait_seconds", Type: FieldInt, ReloadTier: ReloadLive, Min: &minZero,
		Description: "Ceiling on how long check_messages will block waiting for a message.",
	},
	{
		Key: "collab.wake_window_seconds", Type: FieldInt, ReloadTier: ReloadNextSession,
		Min: &minZero, Max: &maxWakeWindow,
		Description: "Base window the Claude Code wake hook watches the mailbox for after a turn ends. Re-run `plumb hooks install` after changing it.",
	},
	{
		Key: "collab.wake_peer_window_seconds", Type: FieldInt, ReloadTier: ReloadNextSession,
		Min: &minZero, Max: &maxWakeWindow,
		Description: "Ceiling that window extends to while a live peer shares the workspace; 0 disables the extension. Re-run `plumb hooks install` after changing it.",
	},
	{
		Key: "collab.knowledge_handoff", Type: FieldBool, ReloadTier: ReloadLive,
		Description: "Tier-3 opt-in: the share_findings tool, flushing findings to the episodic memory pipeline on demand.",
	},
	{
		Key: "collab.intent_ttl_minutes", Type: FieldInt, ReloadTier: ReloadLive, Min: &minZero,
		Description: "Expiry, in minutes, for a new intent or note before it is pruned.",
	},
	{
		Key: "collab.note_ttl_minutes", Type: FieldInt, ReloadTier: ReloadLive, Min: &minZero,
		Description: "Expiry, in minutes, for an UNREAD note; 0 follows collab.intent_ttl_minutes. Delivery supersedes it when keep_delivered_notes is on.",
	},
	{
		Key: "collab.hold_minutes", Type: FieldInt, ReloadTier: ReloadLive, Min: &minZero,
		Description: "Minutes after its last change that an open change set keeps peers from writing the functions it is changing; 0 holds nothing.",
	},
	{
		Key: "collab.keep_delivered_notes", Type: FieldBool, ReloadTier: ReloadLive,
		Description: "Keep claimed notes as a permanent transcript (far-future expiry stamped at delivery) instead of expiring with the TTL.",
	},

	// --- Xcode ---
	{
		Key: "xcode.auto_build_server", Type: FieldBool, ReloadTier: ReloadNextSession,
		Description: "Configure Xcode Build Server Protocol on attach. Off by default; every workspace must be trusted before commands run.",
	},
	{
		Key: "xcode.scheme", Type: FieldString, ReloadTier: ReloadNextSession,
		Description: "Explicit Xcode scheme. Blank selects only when exactly one scheme is discovered.",
	},
	{
		Key: "xcode.timeout", Type: FieldDuration, ReloadTier: ReloadNextSession,
		Description: "Bound for Xcode build-server inspection and configuration commands. Default 2m.",
	},

	// --- Rastro ---
	{
		Key: "rastro.enabled", Type: FieldBool, ReloadTier: ReloadNextSession,
		Description: "Enable Rastro associative memory integration.",
	},
	{
		Key: "rastro.path", Type: FieldString, ReloadTier: ReloadNextSession,
		Description: "Path to the rastro executable.",
	},

	// --- Workspace ---
	{
		Key: "workspace.auto_attach", Type: FieldBool, ReloadTier: ReloadNextSession,
		Description: "Fall back to the nearest .git/ or seed dir when no marker is found (LSP unavailable).",
	},
	{
		Key: "workspace.auto_attach_persist", Type: FieldBool, ReloadTier: ReloadNextSession,
		Description: "Create .plumb/ at the synthetic root on first auto-attach (implies auto_attach).",
	},
	{
		Key: "workspace.allow_dependency_reads", Type: FieldBool, ReloadTier: ReloadNextSession,
		Description: "Let read/search tools reach the Go module cache + GOROOT read-only.",
	},
	{
		Key: "workspace.child_scan_depth", Type: FieldInt, ReloadTier: ReloadNextSession, Min: &minZero,
		Description: "Levels below the root to scan for language markers in subdirs (monorepo). 0 disables.",
	},
	{
		Key: "workspace.discover_siblings", Type: FieldBool, ReloadTier: ReloadNextSession,
		Description: "Also discover other languages at a root that has its own (go.mod beside web/). Default on.",
	},
	{
		Key: "workspace.extra_roots", Type: FieldList, ReloadTier: ReloadNextSession,
		Description: "Extra dirs read+write tools may reach beyond the workspace. Enter to edit.",
	},
	{
		Key: "workspace.read_roots", Type: FieldList, ReloadTier: ReloadNextSession,
		Description: "Extra read-only dirs (compare another project). Enter to edit the list.",
	},

	// --- Others (cache / lsp_query) ---
	{
		Key: "cache.ttl", Type: FieldDuration, ReloadTier: ReloadRestart,
		Description: "Session symbol-cache time-to-live. Needs a daemon restart.",
	},
	{
		Key: "cache.max_size", Type: FieldInt, ReloadTier: ReloadRestart, Min: &minZero,
		Description: "Max entries in the session symbol cache (approximate — enforced per shard, 0 disables). Needs a daemon restart.",
	},
	{
		Key: "lsp_query.timeout", Type: FieldDuration, ReloadTier: ReloadNextSession,
		Description: "Cap on a single LSP tool call when the caller carries no deadline. 0 disables.",
	},
	{
		Key: "agent_config_writes", Type: FieldBool, ReloadTier: ReloadNextSession,
		Description: "Allow the agent-writable-config tool to write project config (a small allowlist). Off by default; user-settable only.",
	},

	// --- LSP per-language template ([lsp.<lang>]) ---
	// Live: a change restarts exactly the <lang> servers whose effective config
	// it changes, once no call holds them; nothing else restarts.
	{
		Key: "lsp.<lang>.enabled", Type: FieldBool, ReloadTier: ReloadLive, PerLanguage: true,
		Description: "Enabled languages activate automatically once their server is installed. Set off to exclude <lang> even when installed.",
	},
	{
		Key: "lsp.<lang>.command", Type: FieldString, ReloadTier: ReloadLive, PerLanguage: true,
		Description: "Executable for the <lang> language server. Enter to edit.",
	},
	{
		Key: "lsp.<lang>.args", Type: FieldList, ReloadTier: ReloadLive, PerLanguage: true,
		Description: "Command-line args passed to the <lang> server. Enter to edit.",
	},
	{
		Key: "lsp.<lang>.root_markers", Type: FieldList, ReloadTier: ReloadLive, PerLanguage: true,
		Description: "Files that mark a <lang> project root. Enter to edit.",
	},
	{
		Key: "lsp.<lang>.diagnostics", Type: FieldEnum, ReloadTier: ReloadLive, PerLanguage: true,
		AllowedValues: DiagnosticsModes,
		Description:   "How plumb negotiates <lang> diagnostics: auto (adapter policy — pull for Go and Kotlin, push for the rest) | push (pushed publishDiagnostics only) | pull (LSP 3.17 textDocument/diagnostic when the server advertises it).",
	},
	{
		Key: "lsp.<lang>.idle_timeout", Type: FieldDuration, ReloadTier: ReloadLive, PerLanguage: true,
		Description: "Hibernate a <lang> server after this long without a tool call (its warm cache survives). 0 disables.",
	},
	{
		Key: "lsp.<lang>.max_workspaces", Type: FieldInt, ReloadTier: ReloadLive, PerLanguage: true, Min: &minZero,
		Description: "Cap on concurrently running <lang> servers; the least recently used idle one is hibernated first. 0 = unlimited.",
	},

	// --- Semantics ---
	{
		Key: "semantics.enabled", Type: FieldBool, ReloadTier: ReloadLive,
		Description: "Re-rank topology_search results by meaning, via your chosen embedding API. Off by default.",
	},
	{
		Key: "semantics.provider", Type: FieldEnum, ReloadTier: ReloadLive,
		AllowedValues: SemanticsProviders,
		Description:   "openai | voyage (code) | jina | mistral | cohere | custom (your own OpenAI-compatible endpoint).",
	},
	{
		Key: "semantics.model", Type: FieldString, ReloadTier: ReloadLive,
		Description: "Embedding model id. Blank uses the provider's default (e.g. voyage-code-3).",
	},
	{
		Key: "semantics.base_url", Type: FieldString, ReloadTier: ReloadLive,
		Description: "API base URL. Blank uses the provider preset; required for custom (e.g. http://localhost:11434/v1).",
	},
	{
		Key: "semantics.api_key_env", Type: FieldString, ReloadTier: ReloadLive,
		Description: "Name of the env var holding the API key (used when 'api key' is blank). ✓ = the var is set.",
	},
	{
		Key: "semantics.api_key", Type: FieldString, ReloadTier: ReloadLive, Secret: true,
		Description: "Key stored in config; takes precedence over the env var. Prefer the env var to keep secrets out of files.",
	},
	{
		Key: "semantics.rerank_candidates", Type: FieldInt, ReloadTier: ReloadLive, Min: &minZero,
		Description: "How many FTS5 hits to re-rank semantically. Default 50.",
	},
	{
		Key: "semantics.timeout", Type: FieldDuration, ReloadTier: ReloadLive,
		Description: "Cap on a single embedding API call. Default 10s.",
	},

	// --- Task commands per-language template ([tasks.<lang>]) ---
	{
		Key: "tasks.<lang>.build", Type: FieldString, ReloadTier: ReloadLive, PerLanguage: true,
		Description: "Build command for <lang> projects (a single argv; no shell). Run by `plumb build` and the run_task tool.",
	},
	{
		Key: "tasks.<lang>.lint", Type: FieldString, ReloadTier: ReloadLive, PerLanguage: true,
		Description: "Lint command for <lang> projects (a single argv; no shell).",
	},
	{
		Key: "tasks.<lang>.test", Type: FieldString, ReloadTier: ReloadLive, PerLanguage: true,
		Description: "Test command for <lang> projects (a single argv; no shell). May contain a {target} placeholder.",
	},
	{
		Key: "tasks.<lang>.e2e", Type: FieldString, ReloadTier: ReloadLive, PerLanguage: true,
		Description: "End-to-end/integration test command for <lang> projects (a single argv; no shell).",
	},
	{
		Key: "tasks.<lang>.verify", Type: FieldString, ReloadTier: ReloadLive, PerLanguage: true,
		Description: "Composite gate for <lang>: runs the build slot then the test slot in sequence.",
	},
}
