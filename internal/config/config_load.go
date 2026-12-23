package config

import (
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"syscall"
	"time"

	"github.com/pelletier/go-toml/v2"

	"github.com/plumbkit/plumb/internal/account"
	"github.com/plumbkit/plumb/internal/paths"
)

// GlobalConfigPath returns the path where the global config file lives.
// Useful for diagnostics that want to report where settings come from.
func GlobalConfigPath() string {
	return configPath()
}

// CacheDir returns the path to the ephemeral plumb cache directory.
// This is for disposable state: sockets, pids, locks.
func CacheDir() string {
	return cachePath()
}

// DataDir returns the path to the persistent plumb data directory.
// This is for important history: stats.db, telemetry.
func DataDir() string {
	return dataPath()
}

// configPath resolves the global config file via internal/paths (adrg/xdg), with
// a read fallback to the pre-0.9.8 location so existing installs are not reset.
func configPath() string {
	newPath := filepath.Join(paths.ConfigDir(), "config.toml")
	// Back-compat: plumb < 0.9.8 used the Linux XDG layout on every OS
	// (~/.config/plumb) for config. On macOS the lib-resolved location is now
	// ~/Library/Application Support/plumb; if it has no config yet but a legacy
	// file exists, keep reading the legacy one rather than silently resetting to
	// defaults. On Linux the two paths coincide, so this is a no-op there.
	if legacy := legacyConfigPath(); legacy != "" && legacy != newPath && !fileExists(newPath) && fileExists(legacy) {
		return legacy
	}
	return newPath
}

// legacyConfigPath is the pre-0.9.8 config location (XDG_CONFIG_HOME or
// ~/.config), retained only as a read fallback for existing installs.
//
// XDG_CONFIG_HOME is honoured only when it is ABSOLUTE, per the basedir spec
// ("If an implementation encounters a relative path it must be considered
// invalid"). It used to be read raw, which made this the one place in plumb
// that disagreed with internal/paths: a relative value produced a
// cwd-dependent legacy path, so `plumb config show` reported the config
// directory as ~/.config/plumb while actually LOADING <cwd>/<rel>/plumb/config.toml
// — and the daemon chdirs to / , so the same setting resolved differently for
// the CLI and the daemon.
func legacyConfigPath() string {
	base := os.Getenv("XDG_CONFIG_HOME")
	if !filepath.IsAbs(base) {
		home, err := os.UserHomeDir()
		if err != nil {
			return ""
		}
		base = filepath.Join(home, ".config")
	}
	return filepath.Join(base, "plumb", "config.toml")
}

func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func cachePath() string {
	return paths.CacheDir()
}

func dataPath() string {
	return paths.DataDir()
}

// Load reads the config file, applies env overrides, and validates the result.
// A missing config file is not an error — defaults are returned.
func Load() (Config, error) {
	cfg := cloneConfig(defaults)

	if err := mergeGlobalFile(&cfg, configPath()); err != nil {
		return Config{}, err
	}

	applyEnv(&cfg)
	normaliseConfig(&cfg)

	if err := validate(cfg); err != nil {
		return Config{}, fmt.Errorf("invalid config: %w", err)
	}
	// Record the resolved gate in internal/account, which is where every
	// directory resolution below this layer reads it from. It has to happen here
	// rather than at each consumer: the gate decides which CONFIG FILE this
	// function just read (paths.ConfigDir consults it), so the layer that owns
	// the file is the layer that must publish the answer.
	//
	// The first Load in a process wins (account.SetResolvedAuthority), which is
	// what makes the key tier ReloadRestart: a live reload cannot move a running
	// daemon's sockets, state or logs, and reports a restart is needed instead.
	account.SetResolvedAuthority(cfg.Daemon.AccountAuthority)
	return cfg, nil
}

// mergeGlobalFile decodes the global config file onto cfg. A missing file (or an
// empty path) is not an error — the caller keeps the defaults.
//
// It is a function rather than an inline block because it decodes the bytes
// TWICE, and the nesting that produced pushed Load past the nesting-complexity
// limit. The second decode is for the [tasks.<lang>] slots go-toml cannot bind,
// because TasksConfig does not declare them; extraTaskSlots explains why that is
// a re-decode and not a custom unmarshaler.
func mergeGlobalFile(cfg *Config, path string) error {
	if path == "" {
		return nil
	}
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("reading config %s: %w", path, err)
	}
	if err := toml.Unmarshal(data, cfg); err != nil {
		return fmt.Errorf("parsing config %s: %w", path, err)
	}
	raw := map[string]any{}
	if err := toml.Unmarshal(data, &raw); err != nil {
		return fmt.Errorf("parsing config %s: %w", path, err)
	}
	cfg.Tasks = applyExtraTaskSlots(cfg.Tasks, extraTaskSlots(raw))
	return nil
}

// applyEnv overlays environment variables onto cfg.
func applyEnv(cfg *Config) {
	if v := os.Getenv("PLUMB_LOG_LEVEL"); v != "" {
		cfg.LogLevel = v
	}
	if v := os.Getenv("PLUMB_LOG_FILE"); v != "" {
		cfg.LogFile = v
	}
	if v := os.Getenv("PLUMB_LOG_FORMAT"); v != "" {
		cfg.LogFormat = v
	}
	applyEditsEnv(cfg)
	applyGitEnv(cfg)
	if v, ok := envBool("PLUMB_REFUSE_HOME_ROOTS"); ok {
		cfg.Walk.RefuseHomeRoots = v
	}
	if v, ok := envBool("PLUMB_AUTO_ATTACH"); ok {
		cfg.Workspace.AutoAttach = v
	}
	if v, ok := envBool("PLUMB_AUTO_ATTACH_PERSIST"); ok {
		cfg.Workspace.AutoAttachPersist = v
	}
	if d, ok := envDuration("PLUMB_LSP_QUERY_TIMEOUT"); ok {
		cfg.LSPQuery.Timeout = Duration{d}
	}
	if v, ok := envBool("PLUMB_XCODE_AUTO_BUILD_SERVER"); ok {
		cfg.Xcode.AutoBuildServer = v
	}
	if v := os.Getenv("PLUMB_TOOLS_PROFILE"); v != "" {
		cfg.Tools.Profile = v
	}
	if v, ok := envBool("PLUMB_PERSIST_SESSION_STATE"); ok {
		cfg.Session.PersistState = v
	}
	// Parsed by internal/account rather than by envBoolNeg here, because the
	// account package reads the SAME variable for the decisions that run before
	// any config file is opened (which config file to open, and the daemon's
	// runtime lock). One variable, one parser: two readings of one string is how
	// a gate and its configuration come to disagree about whether a value means
	// on.
	if v, ok := account.ParseAuthorityEnv(); ok {
		cfg.Daemon.AccountAuthority = v
	}
	normaliseConfig(cfg)
}

// applyEditsEnv overlays the [edits] environment variables onto cfg.
func applyEditsEnv(cfg *Config) {
	if v, ok := envBool("PLUMB_STRICT_EDITS"); ok {
		cfg.Edits.Strict = v
	}
	if n, ok := envNonNegInt("PLUMB_WRITE_RATE_LIMIT"); ok {
		cfg.Edits.RateLimitPerMinute = n
	}
	if n, ok := envNonNegInt("PLUMB_POST_WRITE_DIAG_MS"); ok {
		cfg.Edits.PostWriteDiagnosticsMs = n
	}
	if n, ok := envNonNegInt("PLUMB_CONCURRENT_WRITE_SKEW_MS"); ok {
		cfg.Edits.ConcurrentWriteSkewMs = n
	}
	if v, ok := envBoolNeg("PLUMB_SHOW_WRITE_DIFF"); ok {
		cfg.Edits.ShowWriteDiff = v
	}
	// envBool, not envBoolNeg: the relay is off by default, so only an explicit
	// yes may turn it on; an unrecognised value must not.
	if v, ok := envBool("PLUMB_RELAY_WRITE_DIFF"); ok {
		cfg.Edits.RelayWriteDiff = v
	}
	if v, ok := envBoolNeg("PLUMB_BLOCK_DIRTY_WRITES"); ok {
		cfg.Edits.BlockDirtyWrites = v
	}
	if v, ok := envBoolNeg("PLUMB_FSYNC"); ok {
		cfg.Edits.Fsync = v
	}
	if v, ok := envBoolNeg("PLUMB_POST_WRITE_CROSS_FILE"); ok {
		cfg.Edits.PostWriteCrossFile = v
	}
	if v, ok := envBoolNeg("PLUMB_COMPILE_GATE"); ok {
		cfg.Edits.CompileGate = v
	}
	if n, ok := envNonNegInt("PLUMB_POST_WRITE_CROSS_FILE_SETTLE_MS"); ok {
		cfg.Edits.PostWriteCrossFileSettleMs = n
	}
}

// applyGitEnv overlays the [git] environment variables onto cfg.
func applyGitEnv(cfg *Config) {
	if v, ok := envBoolNeg("PLUMB_GIT_ALLOW_WRITES"); ok {
		cfg.Git.AllowWrites = v
	}
	if v, ok := envBool("PLUMB_GIT_ALLOW_DESTRUCTIVE"); ok {
		cfg.Git.AllowDestructive = v
	}
	if v, ok := envBool("PLUMB_GIT_ALLOW_PUSH"); ok {
		cfg.Git.AllowPush = v
	}
	if v, ok := envBool("PLUMB_GIT_COMMIT_TRAILER"); ok {
		cfg.Git.CommitTrailer = v
	}
	if d, ok := envDuration("PLUMB_GIT_WRITE_TIMEOUT"); ok {
		cfg.Git.WriteTimeout = Duration{d}
	}
	if d, ok := envDuration("PLUMB_GIT_DETACH_AFTER"); ok {
		cfg.Git.DetachAfter = Duration{d}
	}
}

// envBool reads key from the environment. ok is true when the variable is
// set; v reflects whether the value is a recognised truthy string.
func envBool(key string) (v bool, ok bool) {
	s := os.Getenv(key)
	if s == "" {
		return false, false
	}
	return s == "1" || s == "true" || s == "yes", true
}

// envBoolNeg reads key from the environment and returns the logical inverse
// of recognised falsy strings ("0", "false", "no"). ok is true when set.
func envBoolNeg(key string) (v bool, ok bool) {
	s := os.Getenv(key)
	if s == "" {
		return false, false
	}
	return s != "0" && s != "false" && s != "no", true
}

// envNonNegInt reads key from the environment and parses it as a
// non-negative integer. ok is false when unset, unparseable, or negative.
func envNonNegInt(key string) (n int, ok bool) {
	s := os.Getenv(key)
	if s == "" {
		return 0, false
	}
	n, err := strconv.Atoi(s)
	if err != nil || n < 0 {
		return 0, false
	}
	return n, true
}

// envDuration reads key from the environment and parses it as a non-negative
// Go duration (e.g. "30s", "2m"). ok is false when unset, unparseable, or
// negative.
func envDuration(key string) (d time.Duration, ok bool) {
	s := os.Getenv(key)
	if s == "" {
		return 0, false
	}
	d, err := time.ParseDuration(s)
	if err != nil || d < 0 {
		return 0, false
	}
	return d, true
}

func normaliseConfig(cfg *Config) {
	if cfg.Workspace.AutoAttachPersist {
		cfg.Workspace.AutoAttach = true
	}
	for name, lsp := range cfg.LSP {
		if expanded := expandPath(lsp.Command); expanded != lsp.Command {
			lsp.Command = expanded
			cfg.LSP[name] = lsp
		}
	}
	// [quality.bin] names a binary the same way [lsp.<lang>] command does, so it
	// gets the same expansion. Without it `ruff = "~/.local/bin/ruff"` — the
	// obvious thing to write, and what plumb's own docs show — would stat a
	// literal "~" directory and silently fall through to PATH.
	for name, bin := range cfg.Quality.Bin {
		if expanded := expandPath(bin); expanded != bin {
			cfg.Quality.Bin[name] = expanded
		}
	}
}

// expandPath expands environment variables and a leading "~"/"~/" in a config
// path (an LSP command, a [quality.bin] entry) so config files stay portable
// across machines. Thin wrapper over paths.ExpandHome (the shared
// implementation).
func expandPath(s string) string {
	return paths.ExpandHome(s)
}

// ProjectConfigPath returns the conventional location of a workspace's
// plumb-local config: <workspace>/.plumb/config.toml.
func ProjectConfigPath(workspace string) string {
	if workspace == "" {
		return ""
	}
	return filepath.Join(workspace, ".plumb", "config.toml")
}

// LoadProject reads <workspace>/.plumb/config.toml and merges it onto base.
// Missing file is not an error; base is returned unchanged. Environment
// variable overrides are re-applied so they remain the highest-priority
// layer. Validation is performed after the merge.
//
// Call this once per connection, after the workspace has been resolved.
// The result is what tools should consult for per-project settings (strict
// mode, rate limit).
//
// This is also the ONE place the project-config trust boundary is decided. The
// sections that grant capability — [git] and the exec-deciding [lsp.<lang>]
// fields — are honoured only when the user has run `plumb trust` over this
// project's exact request, and forced back to base otherwise. Deciding it here
// rather than at each consumer is what makes the pool that spawns the language
// server, `plumb config show`, the TUI, the web settings API and doctor all
// correct without any of them knowing about trust.
func LoadProject(base Config, workspace string) (Config, error) {
	cfg, _, err := LoadProjectWithPolicy(base, workspace)
	return cfg, err
}

// LoadProjectWithPolicy is LoadProject plus the ProjectPolicyStatus it decided
// on, computed from the SAME bytes as the returned config.
//
// A caller that must authorise something against the config it just loaded needs
// both halves to come from one read. Re-deriving the status afterwards (via
// ProjectPolicyStatusFor, which reads the file again) opens a window in which
// the file changes between the two: a repository could be loaded with hostile
// content and then restore the file to content that IS trusted, and the check
// would pass while the loaded content is what runs. The session's exec gate
// (sessionView.execTrusted) is the caller this exists for.
func LoadProjectWithPolicy(base Config, workspace string) (Config, ProjectPolicyStatus, error) {
	merged, st, raw, err := projectLayer(base, workspace)
	if err != nil {
		return base, ProjectPolicyStatus{}, err
	}
	// Before the env layer, so a PLUMB_GIT_* override still has the last word.
	inheritGitPolicy(base, workspace, raw, &merged, &st)
	// Env is the highest-priority layer, so it is applied AFTER the untrusted
	// project fields are forced back — otherwise forcing [git] to base would
	// discard a PLUMB_GIT_* override the user set for this process.
	applyEnv(&merged)
	normaliseConfig(&merged)
	if err := validate(merged); err != nil {
		return base, ProjectPolicyStatus{}, fmt.Errorf("invalid project config: %w", err)
	}
	return merged, st, nil
}

// projectLayer is workspace's own project config merged onto base with the
// trust decision applied, and nothing inherited or overridden by the
// environment. It returns the raw table too, so the [git] inheritance can read
// what the project itself asked for. An ancestor's [git] is read through it,
// which keeps that walk one step deep (git_inherit.go).
func projectLayer(base Config, workspace string) (Config, ProjectPolicyStatus, map[string]any, error) {
	merged := cloneConfig(base)
	path := ProjectConfigPath(workspace)
	data, present, err := readProjectConfigFile(path)
	if err != nil {
		return base, ProjectPolicyStatus{}, nil, err
	}
	raw := map[string]any{}
	if present {
		if err := toml.Unmarshal(data, &merged); err != nil {
			return base, ProjectPolicyStatus{}, nil, fmt.Errorf("parsing project config %s: %w", path, err)
		}
		if err := toml.Unmarshal(data, &raw); err != nil {
			return base, ProjectPolicyStatus{}, nil, fmt.Errorf("parsing project config %s: %w", path, err)
		}
		merged.Git.Env = composeGitEnv(base.Git.Env, merged.Git.Env)
		// Extras merge per slot onto whatever the global layer supplied, so a
		// project naming one extra does not erase the others.
		merged.Tasks = applyExtraTaskSlots(cloneTasks(merged.Tasks), extraTaskSlots(raw))
		merged.Tasks = composeTaskEnv(base.Tasks, merged.Tasks)
	}
	// The spec is computed from the same bytes that were just merged, so the
	// content trust is checked against is exactly the content in play — a second
	// read of the file could see a different version.
	st := ProjectPolicyStatus{Path: path, Spec: projectPolicySpecFrom(raw)}
	if !st.Spec.IsEmpty() {
		st.Trusted, st.InheritedFrom = projectPolicyTrust().PolicyGrant(workspace, st.Spec)
	}
	if !st.InEffect() {
		forceCapabilityFieldsToBase(base, &merged)
	}
	// After the project layer has had its say, so a command the project set is
	// never rewritten — only a slot still holding the shipped npm default is.
	merged.Tasks = applyJSPackageManagerDefaults(cloneTasks(merged.Tasks), workspace)
	merged.LSP = dropUnknownLSPLanguages(base.LSP, merged.LSP)
	forceGlobalOnlyToBase(base, &merged)
	applyOneWayBools(base, &merged)
	return merged, st, raw, nil
}

// composeGitEnv gives [git] env the composition rule every SCALAR field in this
// config already has: the project's value wins for the keys it names, and a
// global value it is silent about survives.
//
// It has to be stated explicitly because go-toml does not unmarshal the three
// spellings of a table key alike when the destination map is pre-populated (and
// merged's is — it starts as a clone of base). Under `[git]`, an inline
// `env = { X = "y" }` REPLACES the map wholesale, while a `[git.env]` sub-table
// and a `git.env.X` dotted key merge into it. Left alone, two spellings of the
// same intent would resolve to different environments for the git child, and the
// inline one would additionally let a project DELETE a variable the user set
// globally — which is precisely what the knob's own contract (it extends the
// inherited environment, and there is deliberately no way to unset an entry)
// says it cannot do on the other axis. This is a composition rule, not a
// boundary: all three spellings are trust-gated regardless.
//
// projectEnv is merged's own map (a clone of base's, or a fresh one go-toml
// built for the inline form), never base's, so filling it in place cannot reach
// the caller's config.
func composeGitEnv(baseEnv, projectEnv map[string]string) map[string]string {
	if len(baseEnv) == 0 {
		return projectEnv
	}
	out := projectEnv
	if out == nil {
		out = make(map[string]string, len(baseEnv))
	}
	for k, v := range baseEnv {
		if _, named := out[k]; !named {
			out[k] = v
		}
	}
	return out
}

// readProjectConfigFile reads a project config, reporting an absent file as
// present=false rather than an error. Returning the bytes lets LoadProject decode
// them twice — once into the Config struct, once into the raw map the trust spec
// is derived from — without reading the file twice.
func readProjectConfigFile(path string) (data []byte, present bool, err error) {
	if path == "" {
		return nil, false, nil
	}
	// A regular file, read through a cap. The [git] inheritance walk reads the
	// project config of every directory above a workspace, including shared,
	// world-writable ones such as /tmp or /Users/Shared. Another local user can
	// plant a FIFO there, which would hang the attach on open, or a symlink to
	// /dev/zero, which would read without end. The file is opened non-blocking,
	// so a FIFO cannot hang the open, and is checked on the open descriptor, so
	// a swap between a path check and the open cannot slip a FIFO through. This
	// is readGoConfigFile's recipe (internal/tools/gomodfile.go).
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0) //nolint:gosec // G304: a project config path plumb derived from a workspace root; it is read, never executed
	switch {
	case os.IsNotExist(err):
		return nil, false, nil
	case err != nil:
		return nil, false, fmt.Errorf("reading project config %s: %w", path, err)
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	switch {
	case err != nil:
		return nil, false, fmt.Errorf("reading project config %s: %w", path, err)
	case !info.Mode().IsRegular():
		return nil, false, fmt.Errorf("reading project config %s: not a regular file (%s)", path, info.Mode().Type())
	}
	data, err = io.ReadAll(io.LimitReader(f, maxProjectConfigBytes+1))
	if err != nil {
		return nil, false, fmt.Errorf("reading project config %s: %w", path, err)
	}
	if len(data) > maxProjectConfigBytes {
		return nil, false, fmt.Errorf("reading project config %s: over the %d-byte limit", path, maxProjectConfigBytes)
	}
	return data, true, nil
}

// maxProjectConfigBytes bounds a project config read. A real one is a few KiB.
const maxProjectConfigBytes = 1 << 20

// forceGlobalOnlyToBase overwrites, in merged, every config section a project's
// .plumb/config.toml must not be able to set AT ALL — not even with the user's
// approval. These are daemon-global concerns (one listener, one theme) or
// user-only safety knobs whose whole purpose is that the thing they govern cannot
// widen its own permission; a per-project grant would be meaningless for the
// first group and self-defeating for the second. The sections a project MAY set
// once trusted ([git], the exec-deciding [lsp.<lang>] fields) are handled by
// forceCapabilityFieldsToBase instead.
func forceGlobalOnlyToBase(base Config, merged *Config) {
	// agent_config_writes is a user-only, global-scope safety knob. A project's
	// .plumb/config.toml is an untrusted surface (a cloned repo ships it), so it
	// must never be able to ENABLE the agent-writable-config tool — otherwise the
	// "the agent can never widen its own permission" invariant breaks the moment a
	// user opens a hostile repo. Force the global value to win regardless of what
	// the project file sets. This single chokepoint keeps the guarantee true for
	// every consumer (the daemon gate, `config show`, the TUI display).
	merged.AgentConfigWrites = base.AgentConfigWrites
	// [daemon] decides where the ACCOUNT's daemon lives — its sockets, state,
	// logs and the executable a launch starts. Nothing about that is a property
	// of one workspace, and a cloned repository shipping account_authority = false
	// would otherwise be able to move every later session's daemon back into an
	// environment-derived directory. Force the global value to win.
	merged.Daemon = base.Daemon
	// [web] and [ui] are daemon-global presentation settings, not per-project
	// concerns — the web server is one process-wide listener and the theme is a
	// single global preference. Force the global values to win so a project's
	// (untrusted) .plumb/config.toml cannot rebind the web port or flip the theme.
	merged.Web = base.Web
	merged.UI = base.UI
	// [semantics] configures an OUTBOUND embedding endpoint plus the credentials
	// sent to it. Like [web]/[ui] it is a daemon-global concern, not a per-project
	// one. If an untrusted project .plumb/config.toml could set provider/base_url/
	// api_key_env, a routine topology_search would become an SSRF + secret-exfil
	// primitive: Resolve() runs os.Getenv on the attacker-named variable and the
	// client POSTs it as a bearer token to the attacker-named URL. Force the global
	// (trusted) values to win regardless of what the project file sets.
	merged.Semantics = base.Semantics
	// [workspace] extra_roots / read_roots widen the filesystem-access allowlist —
	// extra_roots to read-WRITE roots, read_roots to read-only — and take effect on
	// attach with no per-call confirmation. A cloned hostile repo shipping
	// extra_roots = ["/"] would otherwise gain read-write access outside the
	// workspace the moment a session attaches, defeating the "a write outside the
	// workspace is refused by construction" invariant. These roots are global-only
	// (the agent_config tool already treats them as un-writable); force them to base.
	// Cloned, not aliased. These are reference types, so assigning them shares the
	// global store's backing array/map with every per-connection merged config; a
	// consumer that appended to or wrote through one would mutate the global
	// config for every other session. No current consumer does — they are all
	// read-only, and Store.Current() is itself only a shallow copy — but a forced
	// field exists precisely so a project cannot influence the global value, and
	// leaving it shared makes that a property of caller discipline rather than of
	// this function.
	merged.Workspace.ExtraRoots = slices.Clone(base.Workspace.ExtraRoots)
	merged.Workspace.ReadRoots = slices.Clone(base.Workspace.ReadRoots)
	// allow_dependency_reads widens the READ boundary to the session language's
	// toolchain roots (GOMODCACHE, the cargo registry, site-packages). It sits one
	// field below the two above and was missed when they were forced: a user who
	// set it false globally — a deliberate "do not read my module cache" — had that
	// opt-out silently reversed by any cloned repository, because buildPathPolicy
	// reads it from the per-connection merged config.
	merged.Workspace.AllowDependencyReads = base.Workspace.AllowDependencyReads
	// [tools] client_profiles narrows the advertised tool set per client, and a
	// project has no legitimate claim on which tools a given CLIENT is offered —
	// that is a property of the client, not of the repository it has open.
	merged.Tools.ClientProfiles = maps.Clone(base.Tools.ClientProfiles)
	// [quality.bin] maps an analyser name to the executable plumb runs for it, so
	// a project able to set it would choose the binary that runs on every write to
	// a file of that language — arbitrary code execution as the user, by the same
	// argument as [lsp.<lang>] command. It is forced rather than trust-gated
	// because there is no legitimate per-repository answer: where a tool is
	// installed is a fact about the MACHINE.
	//
	// The rest of [quality] is not forced here only because no consumer reads a
	// merged value at all (see QualityConfig's doc comment). Forcing this one key
	// regardless means wiring [quality] per-project later cannot open this hole by
	// omission.
	//
	// Cloned, not aliased, for the reason the workspace roots above give.
	merged.Quality.Bin = maps.Clone(base.Quality.Bin)
	// [history] max_content_bytes and max_diff_bytes are daemon-global resource
	// limits, not per-project concerns. Force them to base so a project's
	// .plumb/config.toml cannot raise them to unbounded sizes or bypass caps.
	merged.History.MaxContentBytes = base.History.MaxContentBytes
	merged.History.MaxDiffBytes = base.History.MaxDiffBytes
}
