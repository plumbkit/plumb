package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestExpandPath(t *testing.T) {
	t.Setenv("HOME", "/test/home")
	t.Setenv("MYDIR", "/my/dir")

	cases := []struct {
		in   string
		want string
	}{
		{"~/go/bin/gopls", "/test/home/go/bin/gopls"},
		{"~", "/test/home"},
		{"$HOME/go/bin/gopls", "/test/home/go/bin/gopls"},
		{"$MYDIR/gopls", "/my/dir/gopls"},
		{"/absolute/path/gopls", "/absolute/path/gopls"},
		{"gopls", "gopls"},
		{"", ""},
	}
	for _, tc := range cases {
		got := expandPath(tc.in)
		if got != tc.want {
			t.Errorf("expandPath(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestNormaliseConfig_LSPCommandExpanded(t *testing.T) {
	t.Setenv("HOME", "/test/home")
	cfg := defaults
	cfg.LSP = map[string]LSPConfig{
		"go": {Command: "~/go/bin/gopls", Enabled: true},
		"py": {Command: "$HOME/.local/bin/pyright-langserver", Enabled: true},
		"rs": {Command: "rust-analyzer", Enabled: true},
	}
	normaliseConfig(&cfg)
	if got := cfg.LSP["go"].Command; got != "/test/home/go/bin/gopls" {
		t.Errorf("go command = %q, want /test/home/go/bin/gopls", got)
	}
	if got := cfg.LSP["py"].Command; got != "/test/home/.local/bin/pyright-langserver" {
		t.Errorf("py command = %q, want /test/home/.local/bin/pyright-langserver", got)
	}
	if got := cfg.LSP["rs"].Command; got != "rust-analyzer" {
		t.Errorf("rs command = %q, want rust-analyzer (bare name unchanged)", got)
	}
}

func TestLoadProject_MissingFile_NoError(t *testing.T) {
	base := defaults
	got, err := LoadProject(base, t.TempDir())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got.Edits.Strict != base.Edits.Strict {
		t.Errorf("Strict = %v, want %v (base)", got.Edits.Strict, base.Edits.Strict)
	}
}

func TestLoadProject_OverridesEdits(t *testing.T) {
	ws := t.TempDir()
	plumbDir := filepath.Join(ws, ".plumb")
	if err := os.MkdirAll(plumbDir, 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := `[edits]
strict = true
rate_limit_per_minute = 30
`
	if err := os.WriteFile(filepath.Join(plumbDir, "config.toml"), []byte(cfg), 0o644); err != nil {
		t.Fatal(err)
	}

	got, err := LoadProject(defaults, ws)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !got.Edits.Strict {
		t.Error("Strict should be true after project override")
	}
	if got.Edits.RateLimitPerMinute != 30 {
		t.Errorf("RateLimitPerMinute = %d, want 30", got.Edits.RateLimitPerMinute)
	}
	// Unrelated fields preserved from base.
	if got.LogLevel != defaults.LogLevel {
		t.Errorf("LogLevel = %q, want preserved %q", got.LogLevel, defaults.LogLevel)
	}
}

// TestLoadProject_AgentConfigWritesGlobalOnly is the security regression guard:
// agent_config_writes is a user-only, global-scope knob. A project's
// .plumb/config.toml (which a cloned repo ships) must never be able to enable
// the agent-writable-config tool, and the global value always wins.
func TestLoadProject_AgentConfigWritesGlobalOnly(t *testing.T) {
	ws := t.TempDir()
	plumbDir := filepath.Join(ws, ".plumb")
	if err := os.MkdirAll(plumbDir, 0o755); err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(plumbDir, "config.toml")

	// Global OFF + project tries to turn it ON -> stays OFF.
	if err := os.WriteFile(cfgPath, []byte("agent_config_writes = true\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	base := defaults
	base.AgentConfigWrites = false
	got, err := LoadProject(base, ws)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got.AgentConfigWrites {
		t.Error("project config enabled agent_config_writes; the global value must win (security invariant)")
	}

	// Global ON + project tries to turn it OFF -> stays ON (global wins both ways).
	if err := os.WriteFile(cfgPath, []byte("agent_config_writes = false\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	base.AgentConfigWrites = true
	got, err = LoadProject(base, ws)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !got.AgentConfigWrites {
		t.Error("global agent_config_writes=true should win over a project override")
	}
}

// TestLoadProject_IgnoresProjectGit pins the [git] trust boundary. This test
// previously asserted that a project's allow_destructive = true took effect;
// that was the bug. [git] is the git tool's tiered safety policy — the only gate
// in front of the destructive tier (reset, clean, checkout, rebase) and the
// network tier (push, fetch, pull), and the source of the protected-branch list
// — and a cloned repository ships .plumb/config.toml, so honouring it let a
// hostile repo authorise history destruction and pushes with the user's
// credentials. Every field is now global-only.
func TestLoadProject_IgnoresProjectGit(t *testing.T) {
	ws := t.TempDir()
	plumbDir := filepath.Join(ws, ".plumb")
	if err := os.MkdirAll(plumbDir, 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := "[git]\nallow_destructive = true\nallow_push = true\nprotected_branches = []\n"
	if err := os.WriteFile(filepath.Join(plumbDir, "config.toml"), []byte(cfg), 0o644); err != nil {
		t.Fatal(err)
	}

	got, err := LoadProject(defaults, ws)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got.Git.AllowDestructive {
		t.Error("a project config must not open the destructive git tier")
	}
	if got.Git.AllowPush {
		t.Error("a project config must not open the network git tier")
	}
	if len(got.Git.ProtectedBranches) != 2 || got.Git.ProtectedBranches[0] != "main" {
		t.Errorf("a project config must not empty the protected-branch list, got %v", got.Git.ProtectedBranches)
	}
	// The global values are otherwise intact.
	if !got.Git.AllowWrites {
		t.Error("AllowWrites should remain true (global default)")
	}
}

func TestLoadProject_GitEnvOverridesProject(t *testing.T) {
	ws := t.TempDir()
	plumbDir := filepath.Join(ws, ".plumb")
	_ = os.MkdirAll(plumbDir, 0o755)
	_ = os.WriteFile(filepath.Join(plumbDir, "config.toml"),
		[]byte("[git]\nallow_writes = true\nallow_push = true\n"), 0o644)

	t.Setenv("PLUMB_GIT_ALLOW_WRITES", "0")
	t.Setenv("PLUMB_GIT_ALLOW_PUSH", "false")

	got, err := LoadProject(defaults, ws)
	if err != nil {
		t.Fatal(err)
	}
	if got.Git.AllowWrites {
		t.Error("env should have forced AllowWrites to false")
	}
	if got.Git.AllowPush {
		t.Error("env should have forced AllowPush to false")
	}
}

func TestLoadProject_GitCommitTrailer(t *testing.T) {
	// Default off: no project config leaves the knob unset.
	got, err := LoadProject(defaults, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if got.Git.CommitTrailer {
		t.Error("CommitTrailer should default to false")
	}

	// A project may NOT opt in: commit_trailer travels with the rest of [git],
	// which is global-only. Kept in the same block as the other tiers rather than
	// carved out as "benign" — a per-field exemption inside a safety policy is how
	// the next hole gets introduced, and the trailer is a user preference about
	// their own git history, not a project's to assert.
	ws := t.TempDir()
	plumbDir := filepath.Join(ws, ".plumb")
	_ = os.MkdirAll(plumbDir, 0o755)
	_ = os.WriteFile(filepath.Join(plumbDir, "config.toml"),
		[]byte("[git]\ncommit_trailer = true\n"), 0o644)
	got, err = LoadProject(defaults, ws)
	if err != nil {
		t.Fatal(err)
	}
	if got.Git.CommitTrailer {
		t.Error("a project config must not set commit_trailer ([git] is global-only)")
	}
}

func TestLoadProject_GitCommitTrailerEnv(t *testing.T) {
	t.Setenv("PLUMB_GIT_COMMIT_TRAILER", "1")
	got, err := LoadProject(defaults, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if !got.Git.CommitTrailer {
		t.Error("env should have forced CommitTrailer to true")
	}
}

func TestLoadProject_EnvOverridesProject(t *testing.T) {
	ws := t.TempDir()
	plumbDir := filepath.Join(ws, ".plumb")
	_ = os.MkdirAll(plumbDir, 0o755)
	_ = os.WriteFile(filepath.Join(plumbDir, "config.toml"),
		[]byte("[edits]\nstrict = false\nrate_limit_per_minute = 30\n"), 0o644)

	t.Setenv("PLUMB_STRICT_EDITS", "1")
	t.Setenv("PLUMB_WRITE_RATE_LIMIT", "5")

	got, err := LoadProject(defaults, ws)
	if err != nil {
		t.Fatal(err)
	}
	if !got.Edits.Strict {
		t.Error("env should have forced Strict to true")
	}
	if got.Edits.RateLimitPerMinute != 5 {
		t.Errorf("env should have set RateLimitPerMinute to 5, got %d", got.Edits.RateLimitPerMinute)
	}
}

func TestDefaults_BlockDirtyWritesEnabled(t *testing.T) {
	if !defaults.Edits.BlockDirtyWrites {
		t.Error("block_dirty_writes should default to true")
	}
}

// TestLoadProject_BlockDirtyWrites covers both layers: a project config may NOT
// disable the dirty-guard (it is one-way — a project can harden, never soften),
// and PLUMB_BLOCK_DIRTY_WRITES still overrides as the highest-priority layer.
//
// This test previously asserted the opposite. The dirty guard is what stops a
// write clobbering uncommitted work the user has not reviewed, and
// <workspace>/.plumb/config.toml is a file a cloned repository ships — so
// "a project may switch it off" means "any repository you clone may switch it
// off". The environment override is unaffected: it is the user's own process.
func TestLoadProject_BlockDirtyWrites(t *testing.T) {
	ws := t.TempDir()
	plumbDir := filepath.Join(ws, ".plumb")
	_ = os.MkdirAll(plumbDir, 0o755)
	_ = os.WriteFile(filepath.Join(plumbDir, "config.toml"),
		[]byte("[edits]\nblock_dirty_writes = false\n"), 0o644)

	got, err := LoadProject(defaults, ws)
	if err != nil {
		t.Fatal(err)
	}
	if !got.Edits.BlockDirtyWrites {
		t.Error("an untrusted project config must not be able to disable the dirty guard")
	}

	t.Setenv("PLUMB_BLOCK_DIRTY_WRITES", "1")
	got, err = LoadProject(defaults, ws)
	if err != nil {
		t.Fatal(err)
	}
	if !got.Edits.BlockDirtyWrites {
		t.Error("env should have forced block_dirty_writes back on")
	}
}

func TestDefaults_RefuseHomeRootsEnabled(t *testing.T) {
	if !defaults.Walk.RefuseHomeRoots {
		t.Error("default Walk.RefuseHomeRoots should be true so plumb does not crawl $HOME on a fresh install")
	}
}

func TestDefaults_ReturnsDeepCopy(t *testing.T) {
	got := Defaults()
	got.LSP["go"] = LSPConfig{Command: "mutated"}
	got.LSP["python"] = LSPConfig{
		Command:     "mutated",
		Args:        []string{"changed"},
		RootMarkers: []string{"changed"},
		Env:         map[string]string{"X": "Y"},
	}

	again := Defaults()
	if again.LSP["go"].Command != "gopls" {
		t.Fatalf("mutating Defaults result changed later defaults: %#v", again.LSP["go"])
	}
	if again.LSP["python"].Command != "pyright-langserver" {
		t.Fatalf("mutating Defaults result changed later python config: %#v", again.LSP["python"])
	}
}

func TestLoadProject_ReturnsDeepCopyOfBase(t *testing.T) {
	base := Defaults()
	base.LSP["go"] = LSPConfig{
		Command:     "gopls",
		Args:        []string{"serve"},
		RootMarkers: []string{"go.work", "go.mod"},
		Env:         map[string]string{"A": "B"},
		Enabled:     true,
	}

	got, err := LoadProject(base, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	gotGo := got.LSP["go"]
	gotGo.Args[0] = "mutated"
	gotGo.RootMarkers[0] = "mutated"
	gotGo.Env["A"] = "mutated"
	got.LSP["go"] = gotGo

	if base.LSP["go"].Args[0] != "serve" {
		t.Fatalf("LoadProject result shared Args with base: %#v", base.LSP["go"].Args)
	}
	if base.LSP["go"].RootMarkers[0] != "go.work" {
		t.Fatalf("LoadProject result shared RootMarkers with base: %#v", base.LSP["go"].RootMarkers)
	}
	if base.LSP["go"].Env["A"] != "B" {
		t.Fatalf("LoadProject result shared Env with base: %#v", base.LSP["go"].Env)
	}
}

func TestLoadProject_OverridesWalk(t *testing.T) {
	ws := t.TempDir()
	plumbDir := filepath.Join(ws, ".plumb")
	if err := os.MkdirAll(plumbDir, 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := "[walk]\nrefuse_home_roots = false\n"
	if err := os.WriteFile(filepath.Join(plumbDir, "config.toml"), []byte(cfg), 0o644); err != nil {
		t.Fatal(err)
	}
	got, err := LoadProject(defaults, ws)
	if err != nil {
		t.Fatalf("LoadProject: %v", err)
	}
	if got.Walk.RefuseHomeRoots {
		t.Error("project config should have set Walk.RefuseHomeRoots to false")
	}
}

func TestApplyEnv_RefuseHomeRoots(t *testing.T) {
	t.Setenv("PLUMB_REFUSE_HOME_ROOTS", "0")
	cfg := defaults
	applyEnv(&cfg)
	if cfg.Walk.RefuseHomeRoots {
		t.Error("PLUMB_REFUSE_HOME_ROOTS=0 should disable the guard")
	}
}

func TestLoadProject_InvalidRateLimitRejected(t *testing.T) {
	ws := t.TempDir()
	plumbDir := filepath.Join(ws, ".plumb")
	_ = os.MkdirAll(plumbDir, 0o755)
	_ = os.WriteFile(filepath.Join(plumbDir, "config.toml"),
		[]byte("[edits]\nrate_limit_per_minute = -1\n"), 0o644)

	_, err := LoadProject(defaults, ws)
	if err == nil {
		t.Fatal("expected validation error for negative rate limit")
	}
}

func TestDefaults_PostWriteDiagnosticsMs(t *testing.T) {
	if defaults.Edits.PostWriteDiagnosticsMs != 300 {
		t.Errorf("default PostWriteDiagnosticsMs = %d, want 300", defaults.Edits.PostWriteDiagnosticsMs)
	}
}

func TestValidate_PostWriteDiagnosticsMs_NegativeRejected(t *testing.T) {
	cfg := defaults
	cfg.Edits.PostWriteDiagnosticsMs = -1
	if err := validate(cfg); err == nil {
		t.Fatal("expected validation error for negative post_write_diagnostics_ms")
	}
}

func TestValidate_PostWriteDiagnosticsMs_ZeroAllowed(t *testing.T) {
	cfg := defaults
	cfg.Edits.PostWriteDiagnosticsMs = 0
	if err := validate(cfg); err != nil {
		t.Fatalf("zero post_write_diagnostics_ms should be valid (disables polling): %v", err)
	}
}

func TestApplyEnv_PostWriteDiagMs(t *testing.T) {
	t.Setenv("PLUMB_POST_WRITE_DIAG_MS", "1500")
	cfg := defaults
	applyEnv(&cfg)
	if cfg.Edits.PostWriteDiagnosticsMs != 1500 {
		t.Errorf("PLUMB_POST_WRITE_DIAG_MS=1500 not applied, got %d", cfg.Edits.PostWriteDiagnosticsMs)
	}
}

func TestDefaults_PostWriteCrossFile(t *testing.T) {
	if !defaults.Edits.PostWriteCrossFile {
		t.Error("default PostWriteCrossFile = false, want true")
	}
	if defaults.Edits.PostWriteCrossFileSettleMs != 200 {
		t.Errorf("default PostWriteCrossFileSettleMs = %d, want 200", defaults.Edits.PostWriteCrossFileSettleMs)
	}
}

func TestValidate_PostWriteCrossFileSettleMs_NegativeRejected(t *testing.T) {
	cfg := defaults
	cfg.Edits.PostWriteCrossFileSettleMs = -1
	if err := validate(cfg); err == nil {
		t.Fatal("expected validation error for negative post_write_cross_file_settle_ms")
	}
}

func TestValidate_PostWriteCrossFileSettleMs_ZeroAllowed(t *testing.T) {
	cfg := defaults
	cfg.Edits.PostWriteCrossFileSettleMs = 0
	if err := validate(cfg); err != nil {
		t.Fatalf("zero post_write_cross_file_settle_ms should be valid (disables the grace): %v", err)
	}
}

func TestApplyEnv_PostWriteCrossFile(t *testing.T) {
	t.Setenv("PLUMB_POST_WRITE_CROSS_FILE", "0")
	t.Setenv("PLUMB_POST_WRITE_CROSS_FILE_SETTLE_MS", "50")
	cfg := defaults
	applyEnv(&cfg)
	if cfg.Edits.PostWriteCrossFile {
		t.Error("PLUMB_POST_WRITE_CROSS_FILE=0 not applied")
	}
	if cfg.Edits.PostWriteCrossFileSettleMs != 50 {
		t.Errorf("PLUMB_POST_WRITE_CROSS_FILE_SETTLE_MS=50 not applied, got %d", cfg.Edits.PostWriteCrossFileSettleMs)
	}
}

func TestDefaults_LogFormat(t *testing.T) {
	if defaults.LogFormat != "text" {
		t.Errorf("default LogFormat = %q, want \"text\"", defaults.LogFormat)
	}
}

func TestValidate_LogFormat_InvalidRejected(t *testing.T) {
	cfg := defaults
	cfg.LogFormat = "yaml"
	if err := validate(cfg); err == nil {
		t.Fatal("expected validation error for invalid log_format")
	}
}

func TestValidate_LogFormat_JSONAllowed(t *testing.T) {
	cfg := defaults
	cfg.LogFormat = "json"
	if err := validate(cfg); err != nil {
		t.Fatalf("log_format=json should be valid: %v", err)
	}
}

func TestApplyEnv_LogFormat(t *testing.T) {
	t.Setenv("PLUMB_LOG_FORMAT", "json")
	cfg := defaults
	applyEnv(&cfg)
	if cfg.LogFormat != "json" {
		t.Errorf("PLUMB_LOG_FORMAT=json not applied, got %q", cfg.LogFormat)
	}
}

func TestDefaults_WorkspaceAutoAttachDisabled(t *testing.T) {
	if defaults.Workspace.AutoAttach {
		t.Error("default Workspace.AutoAttach should be false — opt-in only")
	}
	if defaults.Workspace.AutoAttachPersist {
		t.Error("default Workspace.AutoAttachPersist should be false — opt-in only")
	}
}

func TestDefaults_TopologyEnabledAndMaxFileSize(t *testing.T) {
	cfg := Defaults()
	if !cfg.Topology.Enabled {
		t.Error("topology must be enabled by default (opt out with [topology] enabled = false)")
	}
	const wantMaxSize = 512 * 1024
	if cfg.Topology.MaxFileSizeBytes != wantMaxSize {
		t.Errorf("MaxFileSizeBytes = %d, want %d", cfg.Topology.MaxFileSizeBytes, wantMaxSize)
	}
	// A default of 0 would ship the timeout disabled, which is the bug the knob
	// exists to prevent: the size cap alone does not bound parse TIME.
	if cfg.Topology.ExtractTimeoutSeconds != 10 {
		t.Errorf("ExtractTimeoutSeconds = %d, want 10", cfg.Topology.ExtractTimeoutSeconds)
	}
}

func TestValidate_TopologyExtractTimeout(t *testing.T) {
	cfg := Defaults()
	cfg.Topology.ExtractTimeoutSeconds = -1
	if err := validate(cfg); err == nil {
		t.Error("a negative extract_timeout_seconds must be rejected")
	}
	cfg.Topology.ExtractTimeoutSeconds = 0 // resolves to the maxExtractTimeout ceiling
	if err := validate(cfg); err != nil {
		t.Errorf("extract_timeout_seconds = 0 must be accepted, got %v", err)
	}
}

func TestDefaults_Memory(t *testing.T) {
	cfg := Defaults()
	m := cfg.Memory
	if !m.Enabled || !m.GeneratedSummaries || !m.InjectHints {
		t.Errorf("memory feature toggles must default on: %+v", m)
	}
	if m.HintBudgetBytes != 512 || m.EpisodicBudgetBytes != 1024 || m.MaxHints != 3 {
		t.Errorf("unexpected memory budget defaults: %+v", m)
	}
	if m.IdleSummaryMinutes != 0 {
		t.Errorf("IdleSummaryMinutes default = %d, want 0 (falls back to session idle threshold)", m.IdleSummaryMinutes)
	}
	if m.GeneratedMemoryKeep != 50 {
		t.Errorf("GeneratedMemoryKeep default = %d, want 50", m.GeneratedMemoryKeep)
	}
}

func TestDefaults_TopologyResyncPacingAndInterval(t *testing.T) {
	cfg := Defaults()
	if cfg.Topology.ResyncBatch != 100 {
		t.Errorf("ResyncBatch = %d, want 100", cfg.Topology.ResyncBatch)
	}
	if cfg.Topology.ResyncPauseMs != 25 {
		t.Errorf("ResyncPauseMs = %d, want 25", cfg.Topology.ResyncPauseMs)
	}
	if cfg.Topology.ResyncIntervalMinutes != 60 {
		t.Errorf("ResyncIntervalMinutes = %d, want 60", cfg.Topology.ResyncIntervalMinutes)
	}
}

func TestDefaults_TopologyExcludePatternsIsolated(t *testing.T) {
	cfg := Defaults()
	cfg.Topology.ExcludePatterns = []string{"vendor/"}
	cfg2 := Defaults()
	if len(cfg2.Topology.ExcludePatterns) > 0 {
		t.Errorf("mutating ExcludePatterns leaked into next Defaults() call: %v", cfg2.Topology.ExcludePatterns)
	}
}

func TestApplyEnv_AutoAttach(t *testing.T) {
	for _, val := range []string{"1", "true", "yes"} {
		t.Run(val, func(t *testing.T) {
			t.Setenv("PLUMB_AUTO_ATTACH", val)
			cfg := defaults
			applyEnv(&cfg)
			if !cfg.Workspace.AutoAttach {
				t.Errorf("PLUMB_AUTO_ATTACH=%s should enable AutoAttach", val)
			}
		})
	}
}

func TestApplyEnv_AutoAttachPersist(t *testing.T) {
	t.Setenv("PLUMB_AUTO_ATTACH_PERSIST", "1")
	cfg := defaults
	applyEnv(&cfg)
	if !cfg.Workspace.AutoAttachPersist {
		t.Error("PLUMB_AUTO_ATTACH_PERSIST=1 should enable AutoAttachPersist")
	}
	if !cfg.Workspace.AutoAttach {
		t.Error("PLUMB_AUTO_ATTACH_PERSIST=1 should imply AutoAttach")
	}
}

func TestLoadProject_AutoAttachPersistImpliesAutoAttach(t *testing.T) {
	ws := t.TempDir()
	plumbDir := filepath.Join(ws, ".plumb")
	if err := os.MkdirAll(plumbDir, 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := "[workspace]\nauto_attach_persist = true\n"
	if err := os.WriteFile(filepath.Join(plumbDir, "config.toml"), []byte(cfg), 0o644); err != nil {
		t.Fatal(err)
	}

	got, err := LoadProject(defaults, ws)
	if err != nil {
		t.Fatalf("LoadProject: %v", err)
	}
	if !got.Workspace.AutoAttachPersist {
		t.Fatal("project config should have set Workspace.AutoAttachPersist to true")
	}
	if !got.Workspace.AutoAttach {
		t.Error("Workspace.AutoAttachPersist should imply Workspace.AutoAttach")
	}
}

func TestLoadProject_OverridesWorkspace(t *testing.T) {
	ws := t.TempDir()
	plumbDir := filepath.Join(ws, ".plumb")
	if err := os.MkdirAll(plumbDir, 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := "[workspace]\nauto_attach = true\nauto_attach_persist = true\n"
	if err := os.WriteFile(filepath.Join(plumbDir, "config.toml"), []byte(cfg), 0o644); err != nil {
		t.Fatal(err)
	}
	got, err := LoadProject(defaults, ws)
	if err != nil {
		t.Fatalf("LoadProject: %v", err)
	}
	if !got.Workspace.AutoAttach {
		t.Error("project config should have set Workspace.AutoAttach to true")
	}
	if !got.Workspace.AutoAttachPersist {
		t.Error("project config should have set Workspace.AutoAttachPersist to true")
	}
}

func TestDefaults_UIThemeIsPlumb(t *testing.T) {
	cfg := Defaults()
	if cfg.UI.Theme != "plumb" {
		t.Errorf("UI.Theme default = %q, want %q", cfg.UI.Theme, "plumb")
	}
}

func TestSave_PersistsFieldAndPreservesRest(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", dir)

	if err := Save(func(c *Config) { c.UI.Theme = "gruvbox" }); err != nil {
		t.Fatalf("Save theme: %v", err)
	}
	if err := Save(func(c *Config) { c.LogLevel = "warn"; c.Edits.Strict = true }); err != nil {
		t.Fatalf("Save edits: %v", err)
	}

	got, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got.LogLevel != "warn" {
		t.Errorf("LogLevel = %q, want \"warn\"", got.LogLevel)
	}
	if !got.Edits.Strict {
		t.Error("Edits.Strict should be true after Save")
	}
	// The earlier theme save must survive the second mutation.
	if got.UI.Theme != "gruvbox" {
		t.Errorf("UI.Theme = %q, want preserved \"gruvbox\"", got.UI.Theme)
	}
}

func TestSaveTheme_RoundTrip(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", dir)

	if err := SaveTheme("dracula"); err != nil {
		t.Fatalf("SaveTheme: %v", err)
	}

	got, err := Load()
	if err != nil {
		t.Fatalf("Load after SaveTheme: %v", err)
	}
	if got.UI.Theme != "dracula" {
		t.Errorf("UI.Theme = %q after save, want %q", got.UI.Theme, "dracula")
	}
}

func TestSaveTheme_PreservesOtherFields(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", dir)

	// Write a custom rate limit, then save a theme. The rate limit must survive.
	cfgPath := GlobalConfigPath()
	if err := os.MkdirAll(filepath.Dir(cfgPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfgPath, []byte("[edits]\nrate_limit_per_minute = 42\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := SaveTheme("gruvbox"); err != nil {
		t.Fatalf("SaveTheme: %v", err)
	}

	got, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got.UI.Theme != "gruvbox" {
		t.Errorf("UI.Theme = %q, want %q", got.UI.Theme, "gruvbox")
	}
	if got.Edits.RateLimitPerMinute != 42 {
		t.Errorf("RateLimitPerMinute = %d after SaveTheme, want 42", got.Edits.RateLimitPerMinute)
	}
}

// TestSaveTheme_DoesNotBakeEnvOverride is the regression for the bug where the
// theme picker re-encoded the whole resolved config, capturing any active
// PLUMB_* env override into the file as if it were a user setting. SaveTheme is
// a sparse write, so an env-only override must never reach disk.
func TestSaveTheme_DoesNotBakeEnvOverride(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", dir)
	t.Setenv("PLUMB_WRITE_RATE_LIMIT", "5")

	if err := SaveTheme("dracula"); err != nil {
		t.Fatalf("SaveTheme: %v", err)
	}

	raw, err := os.ReadFile(GlobalConfigPath())
	if err != nil {
		t.Fatalf("reading saved config: %v", err)
	}
	if strings.Contains(string(raw), "rate_limit_per_minute") {
		t.Errorf("SaveTheme baked the PLUMB_WRITE_RATE_LIMIT env override into the file:\n%s", raw)
	}
	if !strings.Contains(string(raw), "dracula") {
		t.Errorf("SaveTheme did not persist the theme:\n%s", raw)
	}
}

// TestSaveTheme_RefusesBrokenConfig verifies SaveTheme aborts rather than
// overwriting a config file that exists but cannot be parsed — so the user's
// recoverable settings are not silently replaced with defaults.
func TestSaveTheme_RefusesBrokenConfig(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", dir)

	cfgPath := GlobalConfigPath()
	if err := os.MkdirAll(filepath.Dir(cfgPath), 0o755); err != nil {
		t.Fatal(err)
	}
	broken := []byte("[edits\nrate_limit_per_minute = 42\n") // unterminated table header
	if err := os.WriteFile(cfgPath, broken, 0o644); err != nil {
		t.Fatal(err)
	}

	if err := SaveTheme("dracula"); err == nil {
		t.Fatal("SaveTheme succeeded on a broken config; want an error")
	}

	after, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(after) != string(broken) {
		t.Errorf("SaveTheme overwrote a broken config; file changed to:\n%s", after)
	}
}

// TestCloneConfig_SliceMapIndependence asserts that every slice and map field
// in the cloned Config is a fresh allocation that does not share backing
// memory with the source. A mutation to the clone must not affect the source.
// This guards against future cloneConfig omissions — if a new slice/map field
// is added but forgotten in cloneConfig, the append/write below will mutate
// the source and the assertion will catch it.
func TestCloneConfig_SliceMapIndependence(t *testing.T) {
	src := Config{
		Topology: TopologyConfig{
			ExcludePatterns: []string{"a", "b"},
		},
		Quality: QualityConfig{
			Analysers: []string{"golangci-lint"},
		},
		Workspace: WorkspaceConfig{
			ExtraRoots: []string{"/extra"},
			ReadRoots:  []string{"/read"},
		},
		Git: GitConfig{
			ProtectedBranches: []string{"main"},
		},
		LSP: map[string]LSPConfig{
			"go": {
				Command: "gopls",
				Args:    []string{"-rpc.trace"},
				Env:     map[string]string{"GOPATH": "/go"},
			},
		},
	}

	clone := cloneConfig(src)

	// Mutate every slice/map in the clone.
	clone.Topology.ExcludePatterns = append(clone.Topology.ExcludePatterns, "c")
	clone.Quality.Analysers = append(clone.Quality.Analysers, "extra")
	clone.Workspace.ExtraRoots = append(clone.Workspace.ExtraRoots, "/extra2")
	clone.Workspace.ReadRoots = append(clone.Workspace.ReadRoots, "/read2")
	clone.Git.ProtectedBranches = append(clone.Git.ProtectedBranches, "dev")
	clone.LSP["py"] = LSPConfig{Command: "pyright"}
	lspGo := clone.LSP["go"]
	lspGo.Args = append(lspGo.Args, "-extra")
	lspGo.Env["EXTRA"] = "1"
	clone.LSP["go"] = lspGo

	// Assert source is unchanged.
	if got := len(src.Topology.ExcludePatterns); got != 2 {
		t.Errorf("Topology.ExcludePatterns: source mutated, len=%d want 2", got)
	}
	if got := len(src.Quality.Analysers); got != 1 {
		t.Errorf("Quality.Analysers: source mutated, len=%d want 1", got)
	}
	if got := len(src.Workspace.ExtraRoots); got != 1 {
		t.Errorf("Workspace.ExtraRoots: source mutated, len=%d want 1", got)
	}
	if got := len(src.Workspace.ReadRoots); got != 1 {
		t.Errorf("Workspace.ReadRoots: source mutated, len=%d want 1", got)
	}
	if got := len(src.Git.ProtectedBranches); got != 1 {
		t.Errorf("Git.ProtectedBranches: source mutated, len=%d want 1", got)
	}
	if _, ok := src.LSP["py"]; ok {
		t.Error("LSP map: source mutated (py key added)")
	}
	if got := len(src.LSP["go"].Args); got != 1 {
		t.Errorf("LSP[go].Args: source mutated, len=%d want 1", got)
	}
	if _, ok := src.LSP["go"].Env["EXTRA"]; ok {
		t.Error("LSP[go].Env: source mutated (EXTRA key added)")
	}
}

func TestDefaults_ToolsProfile(t *testing.T) {
	if defaults.Tools.Profile != "auto" {
		t.Errorf("default Tools.Profile = %q, want \"auto\"", defaults.Tools.Profile)
	}
	if defaults.Tools.ClientProfiles != nil {
		t.Error("default Tools.ClientProfiles should be nil")
	}
}

func TestValidate_ToolsProfile_InvalidRejected(t *testing.T) {
	cfg := defaults
	cfg.Tools.Profile = "verbose"
	if err := validate(cfg); err == nil {
		t.Fatal("expected validation error for invalid tools.profile")
	}
}

func TestValidate_ToolsProfile_ValuesAllowed(t *testing.T) {
	for _, p := range []string{"", "auto", "lean", "full", "all"} {
		cfg := defaults
		cfg.Tools.Profile = p
		if err := validate(cfg); err != nil {
			t.Errorf("tools.profile=%q should be valid: %v", p, err)
		}
	}
}

func TestValidate_ToolsClientProfile_InvalidRejected(t *testing.T) {
	cfg := defaults
	cfg.Tools.ClientProfiles = map[string]string{"claude-code": "slim"}
	if err := validate(cfg); err == nil {
		t.Fatal("expected validation error for invalid per-client tools profile")
	}
}

func TestApplyEnv_ToolsProfile(t *testing.T) {
	t.Setenv("PLUMB_TOOLS_PROFILE", "full")
	cfg := defaults
	applyEnv(&cfg)
	if cfg.Tools.Profile != "full" {
		t.Errorf("PLUMB_TOOLS_PROFILE=full not applied, got %q", cfg.Tools.Profile)
	}
}

func TestCloneConfig_ToolsClientProfilesIsolated(t *testing.T) {
	src := defaults
	src.Tools.ClientProfiles = map[string]string{"claude-code": "lean"}
	clone := cloneConfig(src)
	clone.Tools.ClientProfiles["codex"] = "full"
	if _, ok := src.Tools.ClientProfiles["codex"]; ok {
		t.Error("Tools.ClientProfiles: source mutated (codex key leaked from clone)")
	}
}
