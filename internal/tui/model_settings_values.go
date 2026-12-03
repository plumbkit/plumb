package tui

// model_settings_values.go — value adjustment for the focused row (←→) and the
// per-field mapper tables (numbers, cycles, toggles, durations) plus the status
// / label helpers.

import (
	"fmt"
	"strconv"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/plumbkit/plumb/internal/config"
)

// adjustSetting changes the focused row's value by dir (−1 / +1). Dispatch is
// kind-driven so adding a setting only extends the field mappers, not this
// switch (keeping every handler well under gocyclo 15).
func (m Model) adjustSetting(dir int) (Model, tea.Cmd) {
	if m.settingsCursor < 0 || m.settingsCursor >= len(m.settingsItems) {
		return m, nil
	}
	it := m.settingsItems[m.settingsCursor]
	switch it.kind {
	case settingToggle:
		if it.lspLang != "" {
			return m.toggleLSP(it), nil
		}
		return m.toggleBool(it.key, it.value == "on"), nil
	case settingNumber:
		return m.setNumber(it, dir), nil
	case settingCycle:
		return m.adjustCycle(it, dir)
	default:
		return m, nil
	}
}

// adjustCycle routes cycle rows. The global-only cycles (log level applies live,
// log format / path style, the cache/lsp durations) keep their bespoke setters
// and are only ever reached in Global scope; every project-overridable string
// cycle (quality mode) flows through the scope-aware setCycle.
func (m Model) adjustCycle(it settingItem, dir int) (Model, tea.Cmd) {
	if it.lspLang != "" {
		return m.setLSPCycle(it, dir), nil
	}
	switch it.key {
	case skLogLevel:
		return m.setLogLevel(cycleOption(logLevelOptions, m.settingsCfg.LogLevel, dir))
	case skLogFormat:
		return m.setLogFormat(cycleOption(logFormatOptions, m.settingsCfg.LogFormat, dir)), nil
	case skPathStyle:
		return m.setPathStyle(cycleOption(pathStyleOptions, m.settingsCfg.UI.PathStyle, dir)), nil
	case skCacheTTL, skLSPTimeout, skSemTimeout, skXcodeTimeout, skGitWriteTimeout, skGitDetachAfter:
		return m.setDuration(it.key, dir), nil
	default:
		return m.setCycle(it, dir), nil
	}
}

// setNumber adjusts a numeric field by its per-field step and persists it in the
// current scope (global config or the workspace's project config). The current
// value is read from the focused row, so it reflects the merged effective value
// in a workspace scope, not the global snapshot.
func (m Model) setNumber(it settingItem, dir int) Model {
	step, label := numberMeta(it.key)
	if it.key == skTopoMaxFileSize { // the only int64 field
		var cur int64
		_, _ = fmt.Sscanf(it.value, "%d", &cur)
		n := max(cur+int64(dir*step), 0)
		if m.applyScopedSetting(it.key, n, func(c *config.Config) { c.Topology.MaxFileSizeBytes = n }) {
			m.settingsStatus = m.scopedStatus(it.key, fmt.Sprintf("%s → %d", label, n))
		}
		return m
	}
	cur := 0
	if it.value != "off" { // rate limit renders 0 as "off"
		_, _ = fmt.Sscanf(it.value, "%d", &cur)
	}
	n := max(cur+dir*step, 0)
	apply := func(c *config.Config) {
		if p := intField(c, it.key); p != nil {
			*p = n
		}
	}
	if m.applyScopedSetting(it.key, n, apply) {
		m.settingsStatus = m.scopedStatus(it.key, fmt.Sprintf("%s → %d", label, n))
	}
	return m
}

// setCycle cycles a generic string-enum field from its current effective value
// and persists it in the current scope.
func (m Model) setCycle(it settingItem, dir int) Model {
	opts, set, label := cycleMeta(it.key)
	if set == nil {
		return m
	}
	next := cycleOption(opts, it.value, dir)
	if m.applyScopedSetting(it.key, next, func(c *config.Config) { set(c, next) }) {
		m.settingsStatus = m.scopedStatus(it.key, label+" → "+next)
	}
	return m
}

// setLSPCycle cycles a per-language [lsp.<lang>] enum row (currently the
// diagnostics knob) through its option set and persists it via the scope-aware
// LSP writer. The current value is read from the focused row, so it reflects the
// merged effective value in a workspace scope.
func (m Model) setLSPCycle(it settingItem, dir int) Model {
	next := cycleOption(it.options, it.value, dir)
	if m.applyScopedLSP(it, lspCycleValue(it.key, next)) {
		m.settingsStatus = m.scopedStatus(it.key, it.lspLang+" "+it.label+" → "+next)
	}
	return m
}

// lspCycleValue is the typed value a per-language cycle row stores: the server
// cap is an int (its options are all integers), the rest are strings.
func lspCycleValue(key settingKey, option string) any {
	if key == skLSPMaxWorkspaces {
		n, _ := strconv.Atoi(option)
		return n
	}
	return option
}

// numberMetaTable holds the adjust step and status label for each numeric
// setting. A table (rather than a switch) keeps numberMeta trivial as rows grow.
var numberMetaTable = map[settingKey]struct {
	step  int
	label string
}{
	skRateLimit:                  {10, "rate limit"},
	skCacheMaxSize:               {100, "cache max_size"},
	skWebPort:                    {1, "web port"},
	skPostWriteDiagMs:            {50, "post-write diag (ms)"},
	skPostWriteCrossFileSettleMs: {50, "cross-file settle (ms)"},
	skConcurrentSkewMs:           {25, "concurrent skew (ms)"},
	skTopoMaxFileSize:            {65536, "max file size (B)"},
	skTopoExtractTimeoutSec:      {5, "extract timeout (s)"},
	skTopoResyncBatch:            {25, "resync batch"},
	skTopoResyncPauseMs:          {5, "resync pause (ms)"},
	skTopoResyncIntervalMin:      {5, "resync interval (min)"},
	skQualityTimeoutMs:           {500, "quality timeout (ms)"},
	skQualityMaxFindings:         {1, "max findings/file"},
	skIdleThresholdMin:           {5, "idle threshold (min)"},
	skEvictionTTLMin:             {5, "eviction ttl (min)"},
	skPersistStateTTLMin:         {60, "persist state ttl (min)"},
	skChildScanDepth:             {1, "child scan depth"},
	skSemRerankCandidates:        {10, "rerank candidates"},
	skMemoryHintBudgetBytes:      {128, "hint budget (B)"},
	skMemoryEpisodicBudgetBytes:  {256, "episodic budget (B)"},
	skMemoryMaxHints:             {1, "max hints"},
	skMemoryIdleSummaryMin:       {5, "idle summary (min)"},
	skMemoryGeneratedKeep:        {10, "generated keep"},
	skContextHoldoutPercent:      {10, "context hint holdout (%)"},
	skCollabHintBudgetBytes:      {128, "collab hint budget (B)"},
	skCollabIntentTTLMin:         {30, "collab intent ttl (min)"},
	skCollabNoteTTLMin:           {30, "collab note ttl (min)"},
	skCollabMaxExchanges:         {1, "collab max exchanges"},
	skCollabChatBudgetBytes:      {256, "collab chat budget (B)"},
	skCollabMaxWaitSec:           {5, "collab max wait (s)"},
	skCollabWakeWindowSec:        {30, "collab wake window (s)"},
	skCollabWakePeerWindowSec:    {300, "collab wake peer max (s)"},
}

// numberMeta returns the adjust step and status label for a numeric setting.
func numberMeta(key settingKey) (int, string) {
	if m, ok := numberMetaTable[key]; ok {
		return m.step, m.label
	}
	return 1, ""
}

// intField returns a pointer to the int config field a numeric row edits
// (excluding the two bespoke ones and the int64 topology cap). Split across two
// functions to stay within the gocyclo-15 contract.
func intField(c *config.Config, key settingKey) *int {
	switch key {
	case skRateLimit:
		return &c.Edits.RateLimitPerMinute
	case skCacheMaxSize:
		return &c.Cache.MaxSize
	case skWebPort:
		return &c.Web.Port
	case skPostWriteDiagMs:
		return &c.Edits.PostWriteDiagnosticsMs
	case skPostWriteCrossFileSettleMs:
		return &c.Edits.PostWriteCrossFileSettleMs
	case skConcurrentSkewMs:
		return &c.Edits.ConcurrentWriteSkewMs
	case skTopoExtractTimeoutSec:
		return &c.Topology.ExtractTimeoutSeconds
	case skTopoResyncBatch:
		return &c.Topology.ResyncBatch
	case skTopoResyncPauseMs:
		return &c.Topology.ResyncPauseMs
	case skTopoResyncIntervalMin:
		return &c.Topology.ResyncIntervalMinutes
	case skQualityTimeoutMs:
		return &c.Quality.TimeoutMs
	case skQualityMaxFindings:
		return &c.Quality.MaxFindingsPerFile
	default:
		return intFieldMore(c, key)
	}
}

func intFieldMore(c *config.Config, key settingKey) *int {
	switch key {
	case skIdleThresholdMin:
		return &c.Session.IdleThresholdMinutes
	case skEvictionTTLMin:
		return &c.Session.EvictionTTLMinutes
	case skPersistStateTTLMin:
		return &c.Session.PersistStateTTLMinutes
	case skChildScanDepth:
		return &c.Workspace.ChildScanDepth
	case skSemRerankCandidates:
		return &c.Semantics.RerankCandidates
	case skMemoryHintBudgetBytes:
		return &c.Memory.HintBudgetBytes
	case skMemoryEpisodicBudgetBytes:
		return &c.Memory.EpisodicBudgetBytes
	case skMemoryMaxHints:
		return &c.Memory.MaxHints
	case skMemoryIdleSummaryMin:
		return &c.Memory.IdleSummaryMinutes
	case skMemoryGeneratedKeep:
		return &c.Memory.GeneratedMemoryKeep
	default:
		return intFieldCollab(c, key)
	}
}

// intFieldCollab returns a pointer to the int config field a [collab] (or the
// one [context]) number row edits. Split out from intFieldMore to stay within the gocyclo-15 contract.
func intFieldCollab(c *config.Config, key settingKey) *int {
	switch key {
	case skContextHoldoutPercent:
		return &c.Context.HoldoutPercent
	case skCollabHintBudgetBytes:
		return &c.Collab.HintBudgetBytes
	case skCollabIntentTTLMin:
		return &c.Collab.IntentTTLMinutes
	case skCollabNoteTTLMin:
		return &c.Collab.NoteTTLMinutes
	case skCollabMaxExchanges:
		return &c.Collab.MaxExchanges
	case skCollabChatBudgetBytes:
		return &c.Collab.ChatBudgetBytes
	case skCollabMaxWaitSec:
		return &c.Collab.MaxWaitSeconds
	case skCollabWakeWindowSec:
		return &c.Collab.WakeWindowSeconds
	case skCollabWakePeerWindowSec:
		return &c.Collab.WakePeerWindowSeconds
	default:
		return nil
	}
}

// cycleMeta returns the option set, setter, and label for a generic string-enum
// setting. The current value comes from the focused row, so this need not read
// any config snapshot (which would be the global one, wrong in a workspace scope).
func cycleMeta(key settingKey) ([]string, func(*config.Config, string), string) {
	switch key {
	case skQualityMode:
		return qualityModeOptions, func(c *config.Config, v string) { c.Quality.Mode = v }, "quality mode"
	case skSemProvider:
		return config.SemanticsProviders, func(c *config.Config, v string) { c.Semantics.Provider = v }, "provider"
	default:
		return nil, nil, ""
	}
}

func (m Model) setLogFormat(format string) Model {
	if m.persist(func(c *config.Config) { c.LogFormat = format }) {
		m.settingsCfg.LogFormat = format
		m.refreshSettingsItems()
		m.settingsStatus = settingStatus(skLogFormat, "log format → "+format)
	}
	return m
}

// toggleBool flips a boolean setting (cur is the current effective value from
// the focused row) and persists it in the current scope.
func (m Model) toggleBool(key settingKey, cur bool) Model {
	v := !cur
	apply := func(c *config.Config) {
		if p := boolField(c, key); p != nil {
			*p = v
		}
	}
	if m.applyScopedSetting(key, v, apply) {
		m.settingsStatus = m.scopedStatus(key, toggleLabel(key)+" "+onOff(v))
	}
	return m
}

// boolField returns a pointer to the bool config field a toggle row edits. Split
// across two functions to stay within the gocyclo-15 contract.
func boolField(c *config.Config, key settingKey) *bool {
	switch key {
	case skStrict:
		return &c.Edits.Strict
	case skShowWriteDiff:
		return &c.Edits.ShowWriteDiff
	case skRelayWriteDiff:
		return &c.Edits.RelayWriteDiff
	case skBlockDirtyWrites:
		return &c.Edits.BlockDirtyWrites
	case skFsync:
		return &c.Edits.Fsync
	case skPostWriteCrossFile:
		return &c.Edits.PostWriteCrossFile
	case skTopology:
		return &c.Topology.Enabled
	case skTopoResyncOnAttach:
		return &c.Topology.ResyncOnAttach
	case skTopoWatch:
		return &c.Topology.Watch
	case skQuality:
		return &c.Quality.Enabled
	case skRefuseHomeRoots:
		return &c.Walk.RefuseHomeRoots
	default:
		return boolFieldMore(c, key)
	}
}

func boolFieldMore(c *config.Config, key settingKey) *bool {
	switch key {
	case skAutoAttachPersist:
		return &c.Workspace.AutoAttachPersist
	case skAllowDependencyReads:
		return &c.Workspace.AllowDependencyReads
	case skDiscoverSiblings:
		return &c.Workspace.DiscoverSiblings
	case skAgentConfigWrites:
		return &c.AgentConfigWrites
	case skDaemonAccountAuthority:
		return &c.Daemon.AccountAuthority
	case skAutoAttach:
		return &c.Workspace.AutoAttach
	case skSemEnabled:
		return &c.Semantics.Enabled
	case skMemoryEnabled:
		return &c.Memory.Enabled
	case skMemoryGeneratedSummaries:
		return &c.Memory.GeneratedSummaries
	case skMemoryInjectHints:
		return &c.Memory.InjectHints
	case skPersistState:
		return &c.Session.PersistState
	case skRastroEnabled:
		return &c.Rastro.Enabled
	case skXcodeAutoBuildServer:
		return &c.Xcode.AutoBuildServer
	default:
		return boolFieldGit(c, key)
	}
}

// boolFieldGit returns a pointer to the bool config field a [git] toggle row
// edits. Split out from boolFieldMore to stay within the gocyclo-15 contract.
func boolFieldGit(c *config.Config, key settingKey) *bool {
	switch key {
	case skGitWrites:
		return &c.Git.AllowWrites
	case skGitDestructive:
		return &c.Git.AllowDestructive
	case skGitPush:
		return &c.Git.AllowPush
	case skGitCommitTrailer:
		return &c.Git.CommitTrailer
	default:
		return boolFieldCollab(c, key)
	}
}

// boolFieldCollab returns a pointer to the bool config field a [collab] toggle
// row edits. Split out from boolFieldMore to stay within the gocyclo-15 contract.
func boolFieldCollab(c *config.Config, key settingKey) *bool {
	switch key {
	case skCollabPeerAwareness:
		return &c.Collab.PeerAwareness
	case skCollabIntents:
		return &c.Collab.Intents
	case skContextHints:
		return &c.Context.Hints
	case skCollabMailbox:
		return &c.Collab.Mailbox
	case skCollabCrossProject:
		return &c.Collab.CrossProject
	case skCollabKnowledgeHandoff:
		return &c.Collab.KnowledgeHandoff
	case skCollabKeepDelivered:
		return &c.Collab.KeepDeliveredNotes
	default:
		return nil
	}
}

// durField returns the duration config field a cycle row edits and its presets.
func durField(c *config.Config, key settingKey) (*config.Duration, []string) {
	switch key {
	case skCacheTTL:
		return &c.Cache.TTL, cacheTTLOptions
	case skLSPTimeout:
		return &c.LSPQuery.Timeout, lspTimeoutOptions
	case skSemTimeout:
		return &c.Semantics.Timeout, lspTimeoutOptions
	case skXcodeTimeout:
		return &c.Xcode.Timeout, xcodeTimeoutOptions
	case skGitWriteTimeout:
		return &c.Git.WriteTimeout, gitWriteTimeoutOptions
	case skGitDetachAfter:
		return &c.Git.DetachAfter, gitDetachAfterOptions
	default:
		return nil, nil
	}
}

func (m Model) setDuration(key settingKey, dir int) Model {
	ptr, presets := durField(&m.settingsCfg, key)
	if ptr == nil {
		return m
	}
	next := cycleOption(presets, durValue(*ptr, presets), dir)
	d, err := time.ParseDuration(next)
	if err != nil {
		return m
	}
	if m.persist(func(c *config.Config) { p, _ := durField(c, key); p.Duration = d }) {
		ptr.Duration = d
		m.refreshSettingsItems()
		m.settingsStatus = settingStatus(key, durLabel(key)+" → "+next)
	}
	return m
}

func durLabel(key settingKey) string {
	switch key {
	case skCacheTTL:
		return "cache ttl"
	case skLSPTimeout:
		return "lsp query timeout"
	case skSemTimeout:
		return "semantics timeout"
	case skXcodeTimeout:
		return "xcode timeout"
	case skGitWriteTimeout:
		return "git write timeout"
	case skGitDetachAfter:
		return "git detach after"
	default:
		return ""
	}
}

// cycleOption returns the option dir steps away from cur, wrapping around.
func cycleOption(opts []string, cur string, dir int) string {
	idx := 0
	for i, o := range opts {
		if o == cur {
			idx = i
			break
		}
	}
	idx = (idx + dir) % len(opts)
	if idx < 0 {
		idx += len(opts)
	}
	return opts[idx]
}

func (m Model) setPathStyle(style string) Model {
	if m.persist(func(c *config.Config) { c.UI.PathStyle = style }) {
		m.settingsCfg.UI.PathStyle = style
		m.refreshSettingsItems()
		m.settingsStatus = settingStatus(skPathStyle, "path style → "+style)
	}
	return m
}

// settingStatus formats the transient status line for a changed setting,
// reflecting when the change takes effect. Driven by reloadTierFor so the
// wording always matches the row's reload-tier marker.
func settingStatus(key settingKey, change string) string {
	switch reloadTierFor(key) {
	case config.ReloadNextSession:
		return change + " · applies to new sessions"
	case config.ReloadRestart:
		return change + " · applies on next daemon start"
	default:
		return change + " · applied live"
	}
}

func toggleLabel(key settingKey) string {
	switch key {
	case skStrict:
		return "strict edits"
	case skShowWriteDiff:
		return "show write diff"
	case skRelayWriteDiff:
		return "relay write diff"
	case skTopology:
		return "topology"
	case skTopoResyncOnAttach:
		return "resync on attach"
	case skTopoWatch:
		return "watch files"
	case skQuality:
		return "quality analysis"
	case skRefuseHomeRoots:
		return "refuse home roots"
	case skAutoAttachPersist:
		return "auto_attach_persist"
	case skAllowDependencyReads:
		return "allow_dependency_reads"
	case skDiscoverSiblings:
		return "discover_siblings"
	case skAutoAttach:
		return "workspace auto-attach"
	case skSemEnabled:
		return "semantics"
	default:
		return toggleLabelGit(key)
	}
}

// toggleLabelGit labels the [git] toggle rows. Split out from toggleLabel to
// stay within the gocyclo-15 contract.
func toggleLabelGit(key settingKey) string {
	switch key {
	case skGitWrites:
		return "git allow writes"
	case skGitDestructive:
		return "git allow destructive"
	case skGitPush:
		return "git allow push"
	case skGitCommitTrailer:
		return "git commit trailer"
	default:
		return toggleLabelMore(key)
	}
}

func toggleLabelMore(key settingKey) string {
	switch key {
	case skBlockDirtyWrites:
		return "block dirty writes"
	case skFsync:
		return "fsync before ack"
	case skPostWriteCrossFile:
		return "cross-file diag"
	case skMemoryEnabled:
		return "memory index"
	case skMemoryGeneratedSummaries:
		return "generated summaries"
	case skMemoryInjectHints:
		return "inject hints"
	case skPersistState:
		return "persist session state"
	case skCollabPeerAwareness:
		return "peer awareness"
	case skCollabIntents:
		return "intents"
	case skContextHints:
		return "context hints"
	case skCollabMailbox:
		return "mailbox"
	case skCollabCrossProject:
		return "cross-project"
	case skCollabKnowledgeHandoff:
		return "knowledge handoff"
	case skCollabKeepDelivered:
		return "keep delivered notes"
	default:
		return toggleLabelRest(key)
	}
}

// toggleLabelRest is the third link in the chain. The switch is split purely to
// keep each function under the cyclomatic cap as settings are added; the order
// carries no meaning.
func toggleLabelRest(key settingKey) string {
	switch key {
	case skXcodeAutoBuildServer:
		return "xcode auto build server"
	case skDaemonAccountAuthority:
		return "account authority"
	default:
		return ""
	}
}
