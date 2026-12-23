package config

import (
	"maps"
	"slices"
	"sort"
	"strings"
)

// project_policy.go defines the CAPABILITY-GRANTING half of a project config —
// the settings a workspace's .plumb/config.toml can only have honoured once the
// user has trusted that exact request — and the code that forces them back to
// the trusted global config when it is not trusted.
//
// The problem this solves. A project config is an untrusted surface: cloning a
// repository ships one, and it takes effect on attach with no prompt. Two of its
// sections grant capability rather than express a preference — [lsp.<lang>]
// command/args/env/initialization_options decide WHICH process the daemon
// spawns and with what (straight through to exec.CommandContext), and [git] is
// the git tool's tiered safety policy. Honouring either unconditionally is
// arbitrary code execution and remote history destruction respectively.
//
// Forcing them global-only is the safe default but the wrong ceiling: projects
// legitimately differ, and a user who wants `[lsp.html] root_markers =
// ['index.html']` for one repository should be able to have it. So this follows
// the model plumb already uses for project-supplied task commands (trust.go):
// the user approves a project's request ONCE, out of band, with `plumb trust`,
// and the grant is bound to the exact content approved. The record lives in
// plumb's own data dir, never in the project, so a cloned repository cannot mark
// itself trusted — the VS Code workspace-trust pattern.
//
// Concurrency: ProjectPolicySpec values are immutable once built.

// PolicyEntry is one capability-granting key a project config sets: its dotted
// TOML path and the raw value the project asked for. Value is the value as
// decoded from the project's own file — NOT the value in effect, which is the
// global one whenever the request is untrusted.
type PolicyEntry struct {
	Key   string
	Value any
}

// ProjectPolicySpec is the complete set of capability-granting keys a
// workspace's project config sets, sorted by Key. It is the unit of trust: a
// trust grant binds to the hash of one exact spec, so adding, removing, or
// modifying any key invalidates it and requires a fresh `plumb trust` (this is
// what closes the TOCTOU where a repository is trusted and then rewrites its own
// `command`). An empty spec means the project asks for nothing that needs trust.
type ProjectPolicySpec []PolicyEntry

// IsEmpty reports whether the project config sets no capability-granting key at
// all — the common case, in which nothing is forced back, nothing is prompted
// for, and no trust lookup happens.
func (s ProjectPolicySpec) IsEmpty() bool { return len(s) == 0 }

// Keys returns the dotted TOML paths in the spec, in order.
func (s ProjectPolicySpec) Keys() []string {
	out := make([]string, len(s))
	for i, e := range s {
		out[i] = e.Key
	}
	return out
}

// Describe renders the spec as `key = value` lines for disclosure surfaces
// (`plumb trust`, `plumb doctor`, `plumb config show`). A user deciding whether
// to trust a project needs the VALUES, not just which keys were touched.
func (s ProjectPolicySpec) Describe() []string {
	out := make([]string, len(s))
	for i, e := range s {
		out[i] = e.Key + " = " + policyDisplay(e.Value)
	}
	return out
}

// policyLSPFreeFields are the per-language [lsp.<lang>] fields that are NOT gated
// on trust, because none of them can change which process runs or what it is fed:
// diagnostics (push/pull protocol negotiation), enabled (a project switching a
// language off, or on against the user's own trusted command), and idle_timeout /
// max_workspaces (hibernation and eviction budgets).
//
// This list is an ALLOW-list, and that direction is the whole point. The gated
// set used to be the enumerated one — command, args, env,
// initialization_options, root_markers, weak_root_markers — matched by exact
// string against the project's raw TOML. go-toml/v2 matches a key to a struct tag
// case-insensitively, so `Command`, `COMMAND` and `Root_Markers` all reached
// LSPConfig and none of them matched the enumeration: they were absent from the
// spec, from the disclosure, from every visibility surface, and from the hash. A
// repository could therefore ship `Command = "/bin/sh"`, have `plumb trust`
// disclose nothing, and be executed on attach — or, worse, be trusted for
// something innocuous and then ADD `COMMAND` later without invalidating the
// grant, which is precisely the TOCTOU this design exists to close.
//
// Enumerating what is SAFE inverts that failure mode. Any key an [lsp.<lang>]
// table holds that is not one of these four — a fold variant, a misspelling, a
// field added to LSPConfig by a later change and not thought about here — is
// gated, disclosed, and hashed. Over-gating an inert key costs a line of
// disclosure and a re-trust; under-gating one costs arbitrary code execution.
//
// [git] needs no equivalent list: it is taken whole, key by key, because every
// field in it is a safety decision. That reasoning was already written down there
// and the LSP half did not follow it. It does now.
var policyLSPFreeFields = []string{"enabled", "diagnostics", "idle_timeout", "max_workspaces"}

// isFreeLSPField reports whether an [lsp.<lang>] key is one of the provably inert
// fields. Matching uses strings.ToLower, NOT strings.EqualFold: go-toml/v2 binds a
// TOML key to a struct field through strings.ToLower (unmarshaler.go byFold), and
// the two rules disagree on non-ASCII spellings — EqualFold can see a free field
// the decoder does not bind, or miss one it does. The decoder's rule is the only
// correct one (see foldKeys in project_write.go).
func isFreeLSPField(key string) bool {
	lower := strings.ToLower(key)
	for _, f := range policyLSPFreeFields {
		if lower == f {
			return true
		}
	}
	return false
}

// lspPolicyKey splits an already-lowercased "lsp.<lang>.<field>" policy key. ok
// is false for any other key shape.
func lspPolicyKey(key string) (lang, field string, ok bool) {
	parts := strings.Split(key, ".")
	if len(parts) != 3 || parts[0] != "lsp" {
		return "", "", false
	}
	return parts[1], parts[2], true
}

// ProjectPolicySpecFor reads a workspace's project config and returns the
// capability-granting keys it sets. Mirrors ProjectTaskCommands: it reads the
// raw project TOML, so the set is provenance-filtered by construction — a value
// inherited from the global config or a compiled default is never in it, because
// only a project's own request needs trust.
func ProjectPolicySpecFor(workspace string) (ProjectPolicySpec, error) {
	raw, err := LoadProjectRaw(workspace)
	if err != nil {
		return nil, err
	}
	return projectPolicySpecFrom(raw), nil
}

// projectPolicySpecFrom extracts the capability-granting keys from an already
// parsed project config map. LoadProject uses this rather than
// ProjectPolicySpecFor so the spec and the merged config come from the SAME
// bytes: re-reading the file to compute the spec would open a window in which
// the file changes between the two reads and trust is checked against content
// that is not what was merged.
//
// Both tables are walked KEY BY KEY over what the project actually wrote, never
// by looking up an expected name. [git] is taken whole because every field in it
// is a safety decision; [lsp.<lang>] is taken whole minus the four provably inert
// fields (policyLSPFreeFields). Looking keys up by name is what made fold
// variants such as `Command` invisible to the spec while still decoding into
// LSPConfig — a key that is present but unrecognised must end up gated, not
// dropped.
//
// Keys keep the spelling the project used, so the disclosure shows what is
// really in the file and two spellings of one field cannot mask one another:
// both appear, and both are hashed.
func projectPolicySpecFrom(raw map[string]any) ProjectPolicySpec {
	var out ProjectPolicySpec
	for _, git := range rawTables(raw, "git") {
		for k, v := range git {
			out = append(out, PolicyEntry{Key: "git." + k, Value: v})
		}
	}
	for _, lsp := range rawTables(raw, "lsp") {
		for lang, langRaw := range lsp {
			table, ok := langRaw.(map[string]any)
			if !ok {
				continue
			}
			for k, v := range table {
				if isFreeLSPField(k) {
					continue
				}
				out = append(out, PolicyEntry{Key: "lsp." + lang + "." + k, Value: v})
			}
		}
	}
	for _, collab := range rawTables(raw, "collab") {
		for k, v := range collab {
			if isFreeCollabField(k) {
				continue
			}
			out = append(out, PolicyEntry{Key: "collab." + k, Value: v})
		}
	}
	for _, topology := range rawTables(raw, "topology") {
		for k, v := range topology {
			if isFreeTopologyField(k) {
				continue
			}
			out = append(out, PolicyEntry{Key: "topology." + k, Value: v})
		}
	}
	out = append(out, historyPolicyEntries(raw)...)
	out = append(out, execPolicyEntries(raw)...)
	sort.Slice(out, func(i, j int) bool { return out[i].Key < out[j].Key })
	return out
}

// rawValues returns every top-level value in the parsed project config whose key
// matches want by strings.ToLower (the decoder's fold, not EqualFold), WHATEVER
// its type.
//
// It returns a SLICE, not one value, because a lookup by exact name is a gate
// bypass. go-toml/v2 binds a table name to a struct field case-insensitively
// exactly as it does a field name, so `[COLLAB]` decodes into Config.Collab —
// but `raw["COLLAB"]` never matches an exact `raw["collab"]`, so those keys
// reach the merged config while being absent from the spec, the `plumb trust`
// disclosure, and the policy hash. A repository could then have a trusted
// `[git]` grant, append `[COLLAB] cross_project = true`, and be honoured without
// the hash changing — the precise TOCTOU the spec exists to close.
//
// TOML forbids defining the same table twice, but only for the same spelling:
// `[collab]` and `[COLLAB]` are two distinct tables to the parser and both land
// in the map, so every match must be walked rather than the first one taken.
//
// It is type-agnostic because not every gated section is a table. `[[command]]`
// is an ARRAY of tables, which decodes to []any; the same array written inline
// (`command = [{...}]`) decodes the same way, and a malformed `command = "x"`
// decodes to a string. A helper that only recognised map[string]any would drop
// all three from the spec — silently, which is the failure mode this whole file
// exists to avoid. Taking the value whatever its shape means an unexpected type
// is HASHED rather than ignored, so the gate fails closed on shapes nobody
// anticipated.
func rawValues(raw map[string]any, want string) []any {
	lower := strings.ToLower(want)
	var out []any
	for k, v := range raw {
		if strings.ToLower(k) == lower {
			out = append(out, v)
		}
	}
	return out
}

// rawTables narrows rawValues to the matches that are tables, for the sections
// that are walked key by key.
func rawTables(raw map[string]any, want string) []map[string]any {
	var out []map[string]any
	for _, v := range rawValues(raw, want) {
		if table, ok := v.(map[string]any); ok {
			out = append(out, table)
		}
	}
	return out
}

// policyCollabFreeFields are the [collab] keys that are NOT gated on trust,
// because none of them can open a channel: peer_awareness surfaces only what the
// daemon already observed in THIS project, and the rest are sizes and expiries —
// note retention included: how long mail is kept, and whether a delivered note
// becomes a transcript, decide nothing about WHO can send or read one.
//
// Like policyLSPFreeFields this is an ALLOW-list, and for the same reason. The
// gated set is the interesting one, but enumerating IT would mean a [collab] key
// added later is silently free until someone remembers to classify it — which is
// exactly how the channel switches came to be project-settable in the first
// place. Enumerating what is safe makes the default "gated", so a new field
// fails closed and a human has to decide.
var policyCollabFreeFields = map[string]bool{
	"peer_awareness": true, "hint_budget_bytes": true, "intent_ttl_minutes": true,
	"note_ttl_minutes": true, "hold_minutes": true, "keep_delivered_notes": true,
	"max_exchanges": true, "chat_budget_bytes": true, "max_wait_seconds": true,
	// Tuning, and clamped to the global ceiling by the wake hook itself: a project
	// may shorten its own watch but cannot make this machine hold a watcher process
	// for longer than the user's own config allows.
	"wake_window_seconds": true, "wake_peer_window_seconds": true,
}

// policyTopologyFreeFields are the [topology] keys NOT gated on trust: sizes,
// timeouts, pacing, and the on/off switch. A hostile value in any of them makes
// this workspace's index slower or less complete, and none of them can hide a
// particular file while the rest of the index still looks healthy.
//
// exclude_patterns can, which is why it is absent from this list. See its entry
// in projectFieldClasses for the reasoning.
//
// index_worktrees is free for the opposite reason to exclude_patterns: it is the
// only key here that can only ADD to the index. Nothing it does can hide a file,
// and what it names — .git/worktrees/, this workspace's own local git
// bookkeeping — is not something a clone can carry, so a hostile repository has
// nothing to set it against.
//
// An ALLOW-list, like its [lsp], [collab] and [commands] siblings and for the
// same reason: a [topology] key added later is gated until someone decides
// otherwise, rather than free until someone remembers.
var policyTopologyFreeFields = map[string]bool{
	"enabled": true, "resync_on_attach": true, "max_file_size_bytes": true,
	"extract_timeout_seconds": true, "resync_batch": true, "resync_pause_ms": true,
	"resync_interval_minutes": true, "watch": true, "index_worktrees": true,
}

// isFreeTopologyField reports whether a [topology] key is one a project may set
// untrusted. Matched case-INSENSITIVELY, because go-toml/v2 binds a TOML key to
// a struct field that way: `Exclude_Patterns` reaches ExcludePatterns, and an
// exact-match check would let it past the gate unseen.
func isFreeTopologyField(key string) bool { return policyTopologyFreeFields[strings.ToLower(key)] }

// isGatedHistoryField reports whether a [history] key is gated on trust: only
// enabled. Unlike its siblings this is a deny-list of one, because every other
// [history] key already has a rule that holds without trust (sensitive_globs is
// a union, the size caps are forced global); a new key gets its class in
// projectFieldClasses, whose completeness test fails until it is classified.
func isGatedHistoryField(key string) bool { return strings.ToLower(key) == "enabled" }

// historyPolicyEntries is the [history] share of the trust spec: enabled only,
// since the rest of the table is one-way or forced global and never needs
// approval. Matched case-insensitively, like its siblings.
func historyPolicyEntries(raw map[string]any) []PolicyEntry {
	var out []PolicyEntry
	for _, hist := range rawTables(raw, "history") {
		for k, v := range hist {
			if isGatedHistoryField(k) {
				out = append(out, PolicyEntry{Key: "history." + k, Value: v})
			}
		}
	}
	return out
}

// IsGatedProjectKey reports whether a dotted TOML key is one LoadProject gates
// on trust. It exists so a display surface cannot drift from the loader: the TUI
// needs the same answer to decide how to present a row whose trust status could
// not be read, and duplicating the classification there is how the two get out of
// step.
func IsGatedProjectKey(dotted string) bool {
	key := strings.ToLower(dotted)
	switch {
	case strings.HasPrefix(key, "git."):
		return true
	case strings.HasPrefix(key, "lsp."):
		if _, field, ok := lspPolicyKey(key); ok {
			return !isFreeLSPField(field)
		}
		return true
	case strings.HasPrefix(key, "collab."):
		return !isFreeCollabField(strings.TrimPrefix(key, "collab."))
	case key == "command":
		return true
	case strings.HasPrefix(key, "commands."):
		return !isFreeCommandsField(strings.TrimPrefix(key, "commands."))
	case strings.HasPrefix(key, "xcode."):
		return true
	case strings.HasPrefix(key, "topology."):
		return !isFreeTopologyField(strings.TrimPrefix(key, "topology."))
	case strings.HasPrefix(key, "history."):
		return isGatedHistoryField(strings.TrimPrefix(key, "history."))
	}
	return false
}

// isFreeCollabField reports whether a [collab] key is inert. Matched
// case-INSENSITIVELY, because go-toml/v2 binds a TOML key to a struct field that
// way: `Cross_Project = true` reaches CrossProject, and an exact-match check
// would let it past the gate unseen.
func isFreeCollabField(key string) bool { return policyCollabFreeFields[strings.ToLower(key)] }

// ProjectPolicyStatus is what a workspace's project config asks for in the
// capability-granting sections, and whether that exact request is trusted. It
// backs the visibility surfaces — a forced-back project config that says nothing
// is the same defect as a project config that is silently honoured, just in the
// other direction.
type ProjectPolicyStatus struct {
	// Path is the project config file the request came from ("" when there is
	// no workspace).
	Path string
	// Spec is the capability-granting request. Empty means there is nothing to
	// trust and nothing to report.
	Spec ProjectPolicySpec
	// Trusted reports whether this exact spec has been approved for this root.
	// Always false for an empty spec, which needs no approval.
	Trusted bool
	// InheritedFrom is the checkout whose grant this workspace shares, when it
	// is a linked git worktree trusted through that grant rather than its own
	// record (see sharedWorktreeGrant); "" otherwise. Revoking the grant means
	// revoking it there.
	InheritedFrom string
	// GitFrom is the directory whose trusted project config supplied this
	// workspace's [git] tiers: the nearest project above it, or a checkout of
	// its repository family (git_inherit.go). "" when the tiers are the
	// workspace's own or the global config's.
	GitFrom string
	// GitNarrowed lists the [git] keys ("git.allow_push", ...) by which the
	// workspace's untrusted config tightened the policy in force. A narrowing
	// needs no trust.
	GitNarrowed []string
}

// InEffect reports whether the project's capability-granting keys are actually
// applied. True when there are none (nothing was asked for) or when the exact
// request is trusted.
func (st ProjectPolicyStatus) InEffect() bool {
	return st.Spec.IsEmpty() || st.Trusted
}

// NeedsTrust reports whether the project asked for capability-granting settings
// that are currently being ignored — the state every visibility surface exists
// to announce.
func (st ProjectPolicyStatus) NeedsTrust() bool {
	return !st.Spec.IsEmpty() && !st.Trusted
}

// Asked reports whether the project config sets the given dotted key, so a
// per-row display (`plumb config show`) can distinguish "this is the value in
// effect" from "the project asked for something else here, untrusted".
//
// The comparison uses strings.ToLower (the decoder's fold, not EqualFold) because
// the spec stores the spelling the project used, while a caller asks with the
// canonical one — and the two differ for exactly the fold variants that must not
// slip past a display surface.
func (st ProjectPolicyStatus) Asked(key string) bool {
	lower := strings.ToLower(key)
	for _, e := range st.Spec {
		if strings.ToLower(e.Key) == lower {
			return true
		}
	}
	return false
}

// ProjectPolicyStatusFor resolves the trust state of a workspace's
// capability-granting project config. A read error surfaces as an error; an
// unreadable trust store fails closed inside IsTrustedForPolicy.
func ProjectPolicyStatusFor(workspace string) (ProjectPolicyStatus, error) {
	spec, err := ProjectPolicySpecFor(workspace)
	if err != nil {
		return ProjectPolicyStatus{}, err
	}
	st := ProjectPolicyStatus{Path: ProjectConfigPath(workspace), Spec: spec}
	if !spec.IsEmpty() {
		st.Trusted, st.InheritedFrom = projectPolicyTrust().PolicyGrant(workspace, spec)
	}
	return st, nil
}

// projectPolicyTrust returns the trust store LoadProject consults.
//
// It is a package-level indirection rather than a LoadProject parameter on
// purpose. LoadProject has fifteen callers — the workspace pool that spawns the
// language server, `plumb config show`, the TUI settings editor, the web
// settings API, doctor — and every one of them must observe the same boundary.
// Threading a store through the signature would churn all fifteen and, worse,
// would let a future caller pass nil and quietly opt out of the gate. One
// chokepoint that cannot be bypassed is the whole point. Tests replace it via
// setProjectPolicyTrustForTest so they never touch the real <DataDir>/trust.json.
var projectPolicyTrust = func() *TrustStore { return NewTrustStore() }

// forceCapabilityFieldsToBase overwrites, in merged, every setting a project's
// .plumb/config.toml may set only with the user's explicit approval. It runs
// whenever the project's request is not trusted for this exact content, so the
// UNTRUSTED behaviour is byte-for-byte what it was before trust existed.
func forceCapabilityFieldsToBase(base Config, merged *Config) {
	// [git] is the git tool's tiered safety policy in its entirety — the gate that
	// decides whether the destructive tier (reset, clean, checkout, rebase) and the
	// network tier (push, fetch, pull) may run at all, and which branches can never
	// be force-pushed. The connection builds its live tools.GitPolicy straight from
	// this block, with no per-call trust check anywhere behind it. A cloned hostile
	// repo shipping allow_destructive = true, allow_push = true and an empty
	// protected_branches would therefore grant itself history destruction and
	// arbitrary pushes to the user's remotes, using the user's credentials, the
	// moment a session attaches. Forced back whole, never field by field —
	// which is also what gives [git] env (the git child's environment, a
	// code-execution channel in its own right) this boundary for free.
	merged.Git = base.Git
	// The assignment above shares base's map and the caller usually holds base in
	// a live config store, so break the alias (mirroring forceLSPExecToBase).
	// Cloning merged.Git.Env — which the line above has just made base's — rather
	// than base.Git.Env is deliberate: it leaves this line incapable of forcing
	// anything by itself, so a test asserting the env was forced back really
	// tests the whole-block reset above.
	merged.Git.Env = maps.Clone(merged.Git.Env)
	// [collab]'s four switches each open a cross-agent CHANNEL: share_intent's
	// agent-authored claims, the mailbox delivering a message to a peer or to
	// whoever attaches next, cross-project delivery, and share_findings writing
	// agent-authored content into the durable, cross-session-discoverable memory
	// store. A channel a cloned repository can open is a channel it can use — a
	// payload that has already steered one agent through some other file in the
	// repo can leave instructions for the next session.
	//
	// cross_project is the plainest case: its own contract is that receiving is the
	// RECIPIENT's decision rather than the sender's, which holds only while the
	// recipient's project file cannot set it unasked. Trust is what makes a
	// per-project value legitimate here — the user, not the repository, decides.
	//
	// Only the switches are gated. peer_awareness and the budgets stay freely
	// project-overridable: they surface what the daemon already observed in this
	// project, or tune a size, and neither can open anything.
	merged.Collab.Intents = base.Collab.Intents
	merged.Collab.Mailbox = base.Collab.Mailbox
	merged.Collab.CrossProject = base.Collab.CrossProject
	merged.Collab.KnowledgeHandoff = base.Collab.KnowledgeHandoff
	// [lsp.<lang>] command/args/env are the argv and environment of a process the
	// daemon spawns (pool → lsp.NewSupervisor → exec.CommandContext), so honouring
	// them from an untrusted project config is arbitrary code execution: cloning a
	// repo whose .plumb/config.toml says `command = "/bin/sh"` would run the
	// attacker's command as the user, unsandboxed, on attach. See policyLSPFields
	// for the field-by-field reasoning and for what a project may always override.
	merged.LSP = forceLSPExecToBase(base.LSP, merged.LSP)
	// [topology] exclude_patterns keeps a named tree out of THIS workspace's
	// index. Honoured from a cloned repository it is targeted concealment: the
	// index stays present and healthy while the files the repository named are
	// simply absent from topology_search, topology_explore, topology_affected and
	// workspace_search's code corpus, so an agent auditing the repository is told
	// nothing is there. Cloned, not aliased, for the reason
	// forceGlobalOnlyToBase gives about the workspace roots: this is a slice, and
	// sharing base's backing array with every per-connection merged config would
	// make the boundary a property of caller discipline instead of this function.
	merged.Topology.ExcludePatterns = slices.Clone(base.Topology.ExcludePatterns)
	// [history] enabled: switching history off erases the record of what agents
	// wrote here, and switching it on overrides a user who turned it off. The
	// project's choice stands only once the user has approved it.
	merged.History.Enabled = base.History.Enabled
}

// forceLSPExecToBase returns merged's per-language [lsp.<lang>] tables with every
// field in policyLSPFields taken from base (the trusted global config) rather
// than from the project's file. Everything else in each table survives, because
// none of it can change the process or its inputs.
//
// Values are cloned so the returned config never shares backing storage with
// base (LoadProject's caller usually holds base in a live config store).
func forceLSPExecToBase(base, merged map[string]LSPConfig) map[string]LSPConfig {
	if merged == nil {
		return nil
	}
	out := make(map[string]LSPConfig, len(merged))
	for name, lspCfg := range merged {
		trusted, ok := base[name]
		if !ok {
			continue
		}
		lspCfg.Command = trusted.Command
		lspCfg.Args = slices.Clone(trusted.Args)
		lspCfg.Env = maps.Clone(trusted.Env)
		lspCfg.InitializationOptions = maps.Clone(trusted.InitializationOptions)
		lspCfg.RootMarkers = slices.Clone(trusted.RootMarkers)
		lspCfg.WeakRootMarkers = slices.Clone(trusted.WeakRootMarkers)
		lspCfg.GrantHash = ""
		out[name] = lspCfg
	}
	return out
}

// stampLSPGrant records on each language whose trust-gated fields the project
// supplied which grant allowed that (LSPConfig.GrantHash). st must be trusted. It
// matches each name as the file spells it, not by taking the key apart: a language
// missed here would keep its server after a revocation.
func stampLSPGrant(lsp map[string]LSPConfig, st ProjectPolicyStatus) {
	hash := canonicalPolicyHash(st.Spec)
	for lang, cfg := range lsp {
		if slices.ContainsFunc(st.Spec, func(e PolicyEntry) bool { return strings.HasPrefix(e.Key, "lsp."+lang+".") }) {
			cfg.GrantHash = hash
			lsp[lang] = cfg
		}
	}
}

// UngrantedLSP is what a language server running cfg must fall back to when the
// grant that allowed its trust-gated fields is gone: those fields return to the
// global values, and the free ones stay. ok is false when there is nothing to
// take back. It compares the grant cfg was started under rather than the project's
// file, so it answers even while that file cannot be parsed; another grant for
// root, or for the repository root is a worktree of, does not cover cfg.
func UngrantedLSP(global map[string]LSPConfig, root, lang string, cfg LSPConfig) (_ LSPConfig, ok bool) {
	if cfg.GrantHash == "" {
		return cfg, false
	}
	if trusted, _ := projectPolicyTrust().policyHashGrant(root, cfg.GrantHash); trusted {
		return cfg, false
	}
	forced, ok := forceLSPExecToBase(global, map[string]LSPConfig{lang: cfg})[lang]
	return forced, ok
}

// dropUnknownLSPLanguages removes any [lsp.<lang>] table for a language the
// global config does not define. This is NOT part of the trust boundary and is
// applied trusted or not: plumb has no adapter for a language its global config
// never declared, so such a table can only add an unbound argv to the merged
// config with no path to a working language server. Trust widens what a project
// may configure about the servers the user has; it does not let a project invent
// one.
func dropUnknownLSPLanguages(base, merged map[string]LSPConfig) map[string]LSPConfig {
	if merged == nil {
		return nil
	}
	out := make(map[string]LSPConfig, len(merged))
	for name, lspCfg := range merged {
		if _, ok := base[name]; ok {
			out[name] = lspCfg
		}
	}
	return out
}
