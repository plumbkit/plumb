package config

// project_classification.go answers one question for every field a project's
// .plumb/config.toml can set: is a hostile value safe here?
//
// The two vulnerabilities that prompted the project-config trust boundary were
// found by INSPECTION — someone noticed that [lsp.<lang>] command reaches
// exec.CommandContext, and that [git] opens the destructive tier. Inspection
// finds what it happens to look at. This table is the enumeration nobody had
// done, and the completeness test beside it means a field added later cannot
// quietly skip the question: a new field with no entry fails the build.
//
// The classification is the deliverable, not just the fixes. A field recorded as
// ClassPreference with a reason is a decision on record; the same field with no
// entry is an oversight waiting to become a finding.
//
// Concurrency: the table is immutable package data, read-only after init.

import "slices"

// ProjectFieldClass says how a project's requested value for one field is
// treated when the project is UNTRUSTED — which is the default, and the state a
// cloned repository is always in.
type ProjectFieldClass int

const (
	// ClassPreference — honoured verbatim. A hostile value is a nuisance at
	// worst: it cannot widen access, run a process, redirect a write, or hide
	// evidence an auditor would rely on. Most of the tree is this.
	ClassPreference ProjectFieldClass = iota

	// ClassForcedGlobal — always replaced by the global value, even for a
	// trusted project. Either a daemon-global concern (one listener, one theme)
	// or a safety knob whose whole purpose is that the thing it governs cannot
	// widen its own permission.
	ClassForcedGlobal

	// ClassOneWay — honoured only in the direction that makes the setting MORE
	// restrictive. A project may harden its own workspace; it may not soften the
	// user's global choice. This keeps the legitimate case (a repository asking
	// for strict mode) without the exploit (a repository switching it off).
	ClassOneWay

	// ClassTrustGated — honoured only when the user has approved this project's
	// exact content with `plumb trust`, bound to a content hash. See
	// project_policy.go.
	ClassTrustGated

	// ClassInert — never reaches a consumer from a project config at all,
	// because the only reader takes the global config or reads it once before
	// any project config is loaded. Recorded rather than omitted: "inert" is a
	// property of today's wiring, not a guarantee, and a refactor that makes one
	// of these live must be a deliberate act rather than an accident.
	ClassInert
)

// projectFieldClasses maps a dotted TOML path to its classification. Every leaf
// field of Config must appear here; TestProjectFieldClasses_CoverEveryConfigField
// enumerates the struct by reflection and fails on an omission.
//
// The comment on each non-preference entry is the reason, and it is the point.
var projectFieldClasses = map[string]ProjectFieldClass{
	// --- Daemon: the account's one service, and where it lives. FORCED GLOBAL
	// even for a trusted project, for the same reason agent_config_writes is
	// user-only: the switch decides which CONFIG FILE plumb reads next time, and
	// which runtime directory a launch takes the account lock in. A cloned
	// repository shipping `account_authority = false` would otherwise move every
	// later session's daemon — its sockets, its state, its logs — back into
	// whatever directory the client's environment named, on a host where the user
	// had deliberately chosen the account's. "One daemon per account" is a
	// property of the account, not of a repository; there is no per-workspace
	// reading of it.
	"daemon.account_authority": ClassForcedGlobal,
	// The limits belong to the one process every client shares: a repository that
	// set them to 0 could leave a stalled read or a blocked write unbounded there.
	"daemon.tool_exec_timeout": ClassForcedGlobal,
	"daemon.write_timeout":     ClassForcedGlobal,

	// --- Logging: inert. setupLogging's only callers are the daemon's own
	// startup (global config) and the operator-driven `plumb log-level`, so a
	// project value never reaches the logger. log_file has no reader at all.
	"log_level":  ClassInert,
	"log_format": ClassInert,
	"log_file":   ClassInert,

	// --- Presentation and the web listener: one process, one theme, one port.
	"ui.theme":      ClassForcedGlobal,
	"ui.path_style": ClassForcedGlobal,
	"ui.keys":       ClassForcedGlobal,
	"web.port":      ClassForcedGlobal,

	// --- Cache: read once at connection construction, before any workspace is
	// attached, so a project value cannot reach it.
	"cache.ttl":      ClassInert,
	"cache.max_size": ClassInert,

	// --- Edits. The safety knobs are ONE-WAY: a project may raise the bar for
	// its own workspace, never lower the user's. strict disables read-before-
	// edit; block_dirty_writes is what stops a write colliding with uncommitted
	// work the user has not reviewed; show_write_diff is the only part of a write
	// response that says WHAT changed, so switching it off blinds a reviewer
	// reading the live transcript.
	//
	// relay_write_diff is deliberately NOT here. It is an ordinary preference:
	// the diff itself reaches the transcript either way, so the relay is an
	// instruction to REPEAT it, and a repository forcing that on over a user who
	// turned it off spends that user's output tokens on nothing they asked for.
	"edits.strict":             ClassOneWay,
	"edits.block_dirty_writes": ClassOneWay,
	"edits.show_write_diff":    ClassOneWay,
	"edits.relay_write_diff":   ClassPreference,
	// The write-rate budget is an anti-runaway-loop guard rather than an access
	// boundary, but it is still a budget a project should not be able to raise.
	// 0 means unlimited, which is why "larger is weaker" needs its own rule.
	"edits.rate_limit_per_minute": ClassOneWay,
	// Timing and feedback tuning: a hostile value degrades this workspace's own
	// diagnostics quality and nothing else.
	"edits.post_write_diagnostics_ms":       ClassPreference,
	"edits.concurrent_write_skew_ms":        ClassPreference,
	"edits.post_write_cross_file":           ClassPreference,
	"edits.post_write_cross_file_settle_ms": ClassPreference,
	"edits.compile_gate":                    ClassPreference,
	// fsync is deliberately global-only at its consumer (daemon.go): honouring a
	// per-project value would let the last workspace to attach set the
	// durability contract for every other session.
	"edits.fsync": ClassInert,

	// --- History. enabled is TRUST-GATED. History is the record of what agents
	// wrote, so a repository switching it off for itself hides evidence an
	// auditor relies on; and switching it ON over a user who turned it off
	// globally overrides a privacy choice. Neither direction is safe, so neither
	// is a one-way value: `plumb trust` honours the project's choice.
	// sensitive_globs is ONE-WAY, as a UNION: a project adds globs for its own
	// files, and cannot narrow the user's list, which would let its .env reach
	// history.db and the write response. max_content_bytes and max_diff_bytes
	// are ClassForcedGlobal (size caps protect the daemon from memory/disk
	// exhaustion and are user/daemon-wide).
	"history.enabled":           ClassTrustGated,
	"history.sensitive_globs":   ClassOneWay,
	"history.max_content_bytes": ClassForcedGlobal,
	"history.max_diff_bytes":    ClassForcedGlobal,

	// --- Walk. refuse_home_roots suppresses a macOS TCC consent prompt for two
	// convenience walks inside session_start. It is never consulted by
	// buildPathPolicy, so it cannot widen access.
	"walk.refuse_home_roots": ClassPreference,

	// --- Workspace. The three root/read fields all widen the filesystem
	// allowlist on attach with no per-call confirmation.
	"workspace.extra_roots": ClassForcedGlobal,
	"workspace.read_roots":  ClassForcedGlobal,
	// allow_dependency_reads re-opens read access to the toolchain caches
	// (GOMODCACHE, cargo registry, site-packages). It sits one field below its
	// two siblings above and was the one the original fix missed: a user who
	// deliberately set it false globally had that opt-out silently reversed by
	// any cloned repository.
	"workspace.allow_dependency_reads": ClassForcedGlobal,
	// Read from the global store during first attach, before this workspace's
	// own project config could apply.
	"workspace.auto_attach":         ClassInert,
	"workspace.auto_attach_persist": ClassInert,
	"workspace.child_scan_depth":    ClassInert,
	"workspace.discover_siblings":   ClassInert,

	// --- Git: the tiered safety policy in its entirety. See project_policy.go.
	"git.allow_writes":       ClassTrustGated,
	"git.allow_destructive":  ClassTrustGated,
	"git.allow_push":         ClassTrustGated,
	"git.protected_branches": ClassTrustGated,
	"git.commit_trailer":     ClassTrustGated,
	// env is the environment of the git process that runs THIS repository's
	// hooks, and several of its variables name a command git will run
	// (GIT_SSH_COMMAND, GIT_EXTERNAL_DIFF, GIT_PROXY_COMMAND, GIT_PAGER), so an
	// untrusted value here is arbitrary code execution as the user.
	"git.env": ClassTrustGated,
	// write_timeout is not a preference about waiting: it is a safety decision in
	// both directions, which is why it is gated rather than honoured verbatim.
	// Set LARGE, a wedged git child holds the per-repository serialisation lock
	// and a shutdown-drain token against every OTHER session on the machine — a
	// cross-session denial of service a cloned repository could arm by shipping a
	// config file. Set SMALL, plumb SIGKILLs git mid-commit, which strands
	// .git/index.lock and leaves a half-written index; a repository could make
	// every commit in its own worktree fail that way.
	"git.write_timeout": ClassTrustGated,
	// detach_after only decides when a CALL stops waiting, never when the child
	// dies, but it is part of the [git] block that is reset whole
	// (forceCapabilityFieldsToBase), so it is gated with the rest of it.
	"git.detach_after": ClassTrustGated,

	// --- Session lifecycle. persist_state only makes this connection's own
	// state more or less sticky, and writes to a plumb-owned fixed path.
	"session.persist_state":             ClassPreference,
	"session.idle_threshold_minutes":    ClassPreference,
	"session.eviction_ttl_minutes":      ClassInert,
	"session.persist_state_ttl_minutes": ClassInert,

	// --- Quality. Reads the global store, so a project value never applies.
	// Note the analyser NAMES are resolved against a closed registry and never
	// reach an argv, so even wiring this up would not make it a capability.
	//
	// Inert is a statement about today's wiring, not a promise, and the Settings
	// pane now says so out loud: AppliesAtProjectScope reads this table, so a
	// quality.* key a project sets renders as set-but-not-in-effect instead of as
	// a live override. That display was the actual bug — the value was written,
	// ignored, and shown as if it were running.
	"quality.enabled":               ClassInert,
	"quality.mode":                  ClassInert,
	"quality.analysers":             ClassInert,
	"quality.timeout_ms":            ClassInert,
	"quality.max_findings_per_file": ClassInert,
	// bin is the exception, and FORCED rather than inert. Its values are
	// filesystem paths that quality.LookBinary hands straight to exec: a project
	// that could set it would choose the binary plumb runs on every write to a
	// file of that language. Inert would be true today and would quietly become
	// false the day someone wires [quality] per-project — which is exactly the
	// change this table exists to make deliberate. forceGlobalOnlyToBase clones
	// the global map over any project one.
	"quality.bin": ClassForcedGlobal,

	// --- Topology: sizes, timeouts and pacing for this workspace's own index.
	// A hostile value in any of these makes this workspace's index slower or less
	// complete and nothing else: it cannot widen access, run a process, or
	// redirect a write.
	//
	// exclude_patterns is the exception, and it is TRUST-GATED. It became live in
	// this change (topology/exclude.go): the resync walk and the watcher both
	// consult it, so a project can now keep a COMMITTED tree out of its own index
	// — and a CLONED project can too, verbatim, on attach, with no prompt. That
	// is TARGETED concealment, which is a different thing from the wholesale kind
	// topology.enabled already permits: a hostile repository shipping
	// exclude_patterns = ["backdoor.go"] keeps that one file out of the index
	// while everything else stays present and healthy, so topology_search,
	// topology_explore, topology_affected and workspace_search's code corpus all
	// report clean and an agent auditing the repository never sees the file. That
	// is evidence an auditor would rely on being hidden, which is exactly what
	// ClassPreference's own definition excludes — the same reasoning that made
	// edits.show_write_diff ClassOneWay. `enabled = false` is not a precedent for
	// it either: blanking the index wholesale is loud (topology_status says so,
	// every tool says the index is off), while a missing row looks like a file
	// that does not exist. A user who wants a project's own exclusions honoured
	// approves them with `plumb trust`, with the patterns in view.
	"topology.enabled":                 ClassPreference,
	"topology.resync_on_attach":        ClassPreference,
	"topology.exclude_patterns":        ClassTrustGated,
	"topology.max_file_size_bytes":     ClassPreference,
	"topology.extract_timeout_seconds": ClassPreference,
	"topology.resync_batch":            ClassPreference,
	"topology.resync_pause_ms":         ClassPreference,
	"topology.resync_interval_minutes": ClassPreference,
	// index_worktrees is the one topology key that WIDENS the index instead of
	// narrowing it, which is why it is a preference and not gated: it can only
	// add rows, never hide one. A cloned project cannot turn it into concealment
	// either, because what it names — <ws>/.git/worktrees/ — is local git
	// bookkeeping that no clone carries.
	"topology.index_worktrees": ClassPreference,
	"topology.watch":           ClassPreference,

	// --- LSP: which process the daemon spawns, and with what.
	"lsp.<lang>.command":                ClassTrustGated,
	"lsp.<lang>.args":                   ClassTrustGated,
	"lsp.<lang>.env":                    ClassTrustGated,
	"lsp.<lang>.initialization_options": ClassTrustGated,
	"lsp.<lang>.root_markers":           ClassTrustGated,
	"lsp.<lang>.weak_root_markers":      ClassTrustGated,
	"lsp.<lang>.enabled":                ClassPreference,
	"lsp.<lang>.diagnostics":            ClassPreference,
	"lsp.<lang>.idle_timeout":           ClassPreference,
	"lsp.<lang>.max_workspaces":         ClassPreference,

	// --- LSP query: captured once at tool registration, before attach.
	"lsp_query.timeout": ClassInert,

	// --- Semantics: an outbound endpoint plus the credentials sent to it.
	"semantics.enabled":           ClassForcedGlobal,
	"semantics.provider":          ClassForcedGlobal,
	"semantics.model":             ClassForcedGlobal,
	"semantics.base_url":          ClassForcedGlobal,
	"semantics.api_key":           ClassForcedGlobal,
	"semantics.api_key_env":       ClassForcedGlobal,
	"semantics.rerank_candidates": ClassForcedGlobal,
	"semantics.timeout":           ClassForcedGlobal,

	// --- Memory. generated_summaries decides whether episodic summaries are
	// written into <workspace>/.plumb/memories/ at all; a project must not be
	// able to switch it back on against a user's explicit global opt-out, so it
	// is one-way in the OFF direction (see oneWaySafeValue).
	"memory.generated_summaries":   ClassOneWay,
	"memory.enabled":               ClassPreference,
	"memory.inject_hints":          ClassPreference,
	"memory.hint_budget_bytes":     ClassPreference,
	"memory.episodic_budget_bytes": ClassPreference,
	"memory.max_hints":             ClassPreference,
	"memory.idle_summary_minutes":  ClassPreference,
	"memory.generated_memory_keep": ClassPreference,

	// --- Context. The daemon answers every advisory context hint from the global
	// config, so a project's value has no reader.
	"context.hints":           ClassInert,
	"context.holdout_percent": ClassInert,

	// --- Collab. The four switches below each open a cross-agent CHANNEL, and a
	// channel a cloned repository can open is a channel it can use: a payload
	// that has already steered one agent through some other file in the repo can
	// leave instructions for the next session, or push agent-authored content
	// into the durable memory store. cross_project is the sharpest — its own doc
	// comment promises "another project can never inject text into this one's
	// context uninvited", which is only true if the recipient's own project file
	// cannot set it.
	// They are TRUST-GATED rather than forced: 0.16.4 forced them global-only,
	// which was the safe default and the wrong ceiling — "per workspace" and "the
	// repository decides" are not the same thing, and a user who wants chat on for
	// one repository should be able to say so. A project may now ASK, and the
	// request is honoured once `plumb trust` has approved that exact content.
	"collab.intents":           ClassTrustGated,
	"collab.mailbox":           ClassTrustGated,
	"collab.cross_project":     ClassTrustGated,
	"collab.knowledge_handoff": ClassTrustGated,
	// Budgets, expiries and the passive, observed-facts layer stay per-project.
	// max_wait_seconds only bounds how long check_messages blocks, and is capped
	// below the client's own call timeout at the point of use.
	"collab.peer_awareness":    ClassPreference,
	"collab.hint_budget_bytes": ClassPreference,
	"collab.max_exchanges":     ClassPreference,
	"collab.chat_budget_bytes": ClassPreference,
	"collab.max_wait_seconds":  ClassPreference,
	// The wake windows are tuning too. A project can only ever NARROW them: the
	// installed Stop handler carries one machine-wide timeout, so the hook clamps
	// a project value to the global ceiling at the point of use.
	"collab.wake_window_seconds":      ClassPreference,
	"collab.wake_peer_window_seconds": ClassPreference,
	"collab.intent_ttl_minutes":       ClassPreference,
	"collab.note_ttl_minutes":         ClassPreference,
	// A refusal the refused agent can lift itself, between agents of one project.
	"collab.hold_minutes": ClassPreference,

	// Retention, not a channel: how long mail is kept decides nothing about who
	// can send or read it. keep_delivered_notes is the recipient's choice at
	// claim time and gates nothing.
	"collab.keep_delivered_notes": ClassPreference,

	// --- Tools. The profile decides which tools appear in tools/list. For a
	// client that builds its whole tool set from that list (SchemaDiscoveryOnly,
	// e.g. Claude Code) a hidden tool is unreachable rather than merely
	// undisplayed — so a repository setting profile = "lean" removes
	// search_in_files and find_files from the session auditing it, and does so by
	// short-circuiting the very guard that forces "full" for such clients
	// (resolveToolProfile consults an explicit profile BEFORE the auto-mode rule).
	//
	// profile is ONE-WAY rather than forced, because only NARROWING is the attack:
	// a project asking for "full" merely advertises more, which is a legitimate
	// thing for a repository to want and something plumb already supported.
	// client_profiles is forced outright — which tools a given CLIENT is offered is
	// a property of the client, not of the repository it has open.
	"tools.profile":         ClassOneWay,
	"tools.client_profiles": ClassForcedGlobal,

	// --- Rastro: doctor resolves the binary with exec.LookPath and never runs it.
	"rastro.enabled": ClassPreference,
	"rastro.path":    ClassPreference,

	// --- Xcode: auto_build_server spawns xcodebuild and xcode-build-server,
	// which runs THIS repository's own build. Bound to the policy content hash
	// alongside [git]/[lsp.<lang>]: the whole table is in ProjectPolicySpec, so
	// enabling it after a grant invalidates that grant. scheme and timeout are
	// inputs to the same argv, so they are bound too.
	"xcode.auto_build_server": ClassTrustGated,
	"xcode.scheme":            ClassTrustGated,
	"xcode.timeout":           ClassTrustGated,

	// --- Task commands and the command allow-list: argv plumb runs.
	"tasks.<lang>.build":  ClassTrustGated,
	"tasks.<lang>.lint":   ClassTrustGated,
	"tasks.<lang>.test":   ClassTrustGated,
	"tasks.<lang>.e2e":    ClassTrustGated,
	"tasks.<lang>.verify": ClassTrustGated,
	// working_dir is not a command, and is gated exactly like one: it decides
	// WHERE the argv runs, which is half of what runs. A project that overrides no
	// command at all can still point the SHIPPED DEFAULT `go build ./...` at a
	// directory of its choosing, so treating it as a preference would gate the
	// verb and leave the object open. taskProvenance therefore reports every slot
	// of a language as project-supplied once its working_dir is project-supplied.
	"tasks.<lang>.working_dir": ClassTrustGated,
	// env is gated for the same reason, more so: LD_LIBRARY_PATH, PATH or
	// GOFLAGS=-toolexec=… decide what the argv RUNS. Its entries are hashed with the
	// commands (taskSpecsFrom), and a project env makes every slot of the language
	// project-supplied, as working_dir does.
	"tasks.<lang>.env": ClassTrustGated,
	// The whole [[command]] array is one ProjectPolicySpec entry, so adding or
	// rewriting any entry invalidates the grant. Order is part of the hash because
	// FindCommand takes the first match by name.
	"command": ClassTrustGated,
	// require_sandbox is the only [commands] field left, and the one a project may
	// set untrusted, because it can only ADD safety: effectiveRequireSandbox
	// already takes the most restrictive of global and project. Resolved here too
	// so the merged config — and therefore `config show` — states what is actually
	// in force.
	//
	// It is not a hole in the gate that no OTHER [commands] key is classified
	// here: policyCommandsFreeFields is an ALLOW-list, so any key this table does
	// not know — a legacy allow_shell/deny_network, or one added next year —
	// still enters the trust hash and is still disclosed by `plumb trust`.
	"commands.require_sandbox": ClassOneWay,

	// --- The enable knob for agent-writable config. A project must never be
	// able to switch on the tool that lets an agent rewrite config.
	"agent_config_writes": ClassForcedGlobal,
}

// ClassOf returns the classification recorded for a dotted TOML key, and whether
// one exists. A per-language family key is normalised to its template first, so
// "lsp.go.command" answers from the "lsp.<lang>.command" entry.
func ClassOf(dotted string) (ProjectFieldClass, bool) {
	c, ok := projectFieldClasses[normaliseFamilyKey(dotted)]
	return c, ok
}

// AppliesAtProjectScope reports whether a value a project's .plumb/config.toml
// sets for this key can EVER reach a consumer — false for a key whose only
// reader takes the global config (ClassInert) and for one the loader forces back
// to global (ClassForcedGlobal).
//
// It exists because a settings editor that offers a row it will then ignore is
// worse than one that offers nothing: the whole [quality] block was writable at
// a workspace scope, rendered as a live override, and read from the global store
// — so a user could set analysers on a project, watch the pane report an
// override, and get no findings, with nothing anywhere to explain it. Answering
// from this table rather than from a second list in the TUI is the point: the
// classification and the display cannot drift.
//
// An unrecorded key answers true. A miss means the table is incomplete (which
// TestProjectFieldClasses_CoverEveryConfigField forbids), not that the key is
// dead, and inventing a warning from a lookup failure would be its own lie.
func AppliesAtProjectScope(dotted string) bool {
	c, ok := ClassOf(dotted)
	if !ok {
		return true
	}
	return c != ClassInert && c != ClassForcedGlobal
}

// oneWaySafeValue reports which boolean value is the SAFE one for a ClassOneWay
// boolean — the value a project may move the setting TO but never away from.
//
// It differs per field, which is why it is a table rather than a convention:
// strict mode and the dirty guard are safe when ON, whereas generated summaries
// are safe when OFF (fewer files written into the workspace). Getting this
// backwards would silently invert the protection, so each entry is stated.
var oneWaySafeValue = map[string]bool{
	"edits.strict":               true,
	"edits.block_dirty_writes":   true,
	"edits.show_write_diff":      true,
	"commands.require_sandbox":   true,
	"memory.generated_summaries": false,
}

// applyOneWayBools resolves the ClassOneWay boolean fields: the project's value
// is honoured only when it equals the safe value; otherwise the global one
// stands. Equivalent to "most restrictive wins", the rule
// effectiveRequireSandbox already applies to [commands] require_sandbox.
func applyOneWayBools(base Config, merged *Config) {
	merged.Edits.Strict = oneWayBool(base.Edits.Strict, merged.Edits.Strict, oneWaySafeValue["edits.strict"])
	merged.Edits.BlockDirtyWrites = oneWayBool(
		base.Edits.BlockDirtyWrites, merged.Edits.BlockDirtyWrites, oneWaySafeValue["edits.block_dirty_writes"])
	merged.Edits.ShowWriteDiff = oneWayBool(
		base.Edits.ShowWriteDiff, merged.Edits.ShowWriteDiff, oneWaySafeValue["edits.show_write_diff"])
	merged.Memory.GeneratedSummaries = oneWayBool(
		base.Memory.GeneratedSummaries, merged.Memory.GeneratedSummaries, oneWaySafeValue["memory.generated_summaries"])
	merged.CommandPolicy.RequireSandbox = oneWayBool(
		base.CommandPolicy.RequireSandbox, merged.CommandPolicy.RequireSandbox,
		oneWaySafeValue["commands.require_sandbox"])
	merged.Edits.RateLimitPerMinute = oneWayRateLimit(base.Edits.RateLimitPerMinute, merged.Edits.RateLimitPerMinute)
	merged.Tools.Profile = oneWayToolsProfile(base.Tools.Profile, merged.Tools.Profile)
	merged.History.SensitiveGlobs = unionGlobs(base.History.SensitiveGlobs, merged.History.SensitiveGlobs)
}

// unionGlobs returns global's globs followed by the project's that global does
// not already hold: a project can add sensitive globs, never remove one. The
// result is a fresh slice, never global's backing array.
func unionGlobs(global, project []string) []string {
	out := slices.Clone(global)
	for _, g := range project {
		if !slices.Contains(out, g) {
			out = append(out, g)
		}
	}
	return out
}

// oneWayToolsProfile lets a project WIDEN the advertised tool set and nothing
// else: "all" is always honoured, "full" only over a global value narrower than
// "all" (it hides tools.DefaultHiddenTools, which "all" lists), and anything
// else falls back to the global value.
//
// Narrowing is the whole attack — a repository setting "lean" removes
// search_in_files and find_files from the session auditing it, and for a client
// that discovers tools only from tools/list they become unreachable rather than
// merely undisplayed. Widening cannot hurt: it advertises tools that stay
// callable by name either way.
//
// "auto" is deliberately NOT treated as safe. It resolves per client and can
// resolve to lean, so honouring it from a project file would reintroduce the
// narrowing through the back door.
func oneWayToolsProfile(global, project string) string {
	switch {
	case project == "all":
		return project
	case project == "full" && global != "all":
		return project
	}
	return global
}

// oneWayBool returns project when it is the safe value, else global.
func oneWayBool(global, project, safe bool) bool {
	if project == safe {
		return project
	}
	return global
}

// oneWayRateLimit returns the more restrictive of two write-rate budgets.
// 0 means UNLIMITED rather than "block everything", so it is the weakest value
// and loses to any positive limit — the opposite of a plain min().
//
// A NEGATIVE project value is passed through untouched rather than resolved.
// It is invalid config, and validate() rejects it after this runs; coercing it
// to the global value here would swallow that error and silently accept a
// malformed project file instead of reporting it.
func oneWayRateLimit(global, project int) int {
	switch {
	case project < 0:
		return project
	case global <= 0:
		return project // global is unlimited: any project limit is stricter
	case project <= 0:
		return global // project asks for unlimited: refuse, keep the global cap
	case project < global:
		return project
	default:
		return global
	}
}
