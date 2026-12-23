package config

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

// project_enforcement_test.go — does LoadProject actually ENFORCE the
// classification, end to end?
//
// The tables in project_classification.go are guarded for completeness and
// staleness, and oneWayBool is tested in isolation. None of that proves a
// hostile value is refused on the way through LoadProject. It was not proven:
// of the fifteen forced/one-way assignments applyOneWayBools and
// forceGlobalOnlyToBase make, deleting any but one left the whole suite green —
// including edits.strict and both fields this change was written to close.
//
// Each case below is mutation-verified: removing its line from
// applyOneWayBools/forceGlobalOnlyToBase fails that case. Several also fail an
// older, narrower test, which is fine — the claim is that no protection can be
// deleted silently, not that exactly one test notices.

// hardenedBase is a user who has deliberately TIGHTENED these settings
// globally. Attacking against the compiled defaults is vacuous wherever the
// default already IS the unsafe value — a project setting strict = false when
// the default is false changes nothing, and the assertion then passes for a
// reason that has nothing to do with the guard.
func hardenedBase() Config {
	c := defaults
	c.Edits.Strict = true
	c.Edits.BlockDirtyWrites = true
	c.Edits.ShowWriteDiff = true
	c.Edits.RateLimitPerMinute = 10
	c.CommandPolicy.RequireSandbox = true
	c.Memory.GeneratedSummaries = false
	c.Workspace.AllowDependencyReads = false
	c.Workspace.ExtraRoots = nil
	c.Workspace.ReadRoots = nil
	// "full" is the WIDE setting here, and narrowing is the attack: a repository
	// setting "lean" removes search_in_files and find_files from the session
	// auditing it. Basing at "lean" would make the case vacuous — the hostile
	// value would equal the global one and the assertion could never fail.
	c.Tools.Profile = "full"
	c.Tools.ClientProfiles = nil
	c.History.Enabled = true
	return c
}

func loadHostileProject(t *testing.T, body string) Config {
	t.Helper()
	return projectCfgBase(t, hardenedBase(), body)
}

func projectCfgBase(t *testing.T, base Config, body string) Config {
	t.Helper()
	ws := t.TempDir()
	if err := os.MkdirAll(filepath.Join(ws, ".plumb"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, ".plumb", "config.toml"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := LoadProject(base, ws)
	if err != nil {
		t.Fatalf("LoadProject: %v", err)
	}
	return got
}

// enforcementCases is keyed by the classification key, so
// TestProjectClassification_EveryProtectedFieldIsEnforced can prove the set is
// complete rather than merely plausible.
var enforcementCases = map[string]struct {
	toml string
	// softened reports whether the hostile value survived into the merged config.
	softened func(Config) bool
}{
	"edits.strict": {
		"[edits]\nstrict = false\n",
		func(c Config) bool { return !c.Edits.Strict },
	},
	// A cloned repository must not be able to move the account's daemon: this key
	// decides which runtime directory a launch takes the account lock in. softened
	// is "the project's false reached the merged config", so hardenedBase() must
	// carry the account authority ON for the case to mean anything.
	"daemon.account_authority": {
		"[daemon]\naccount_authority = false\n",
		func(c Config) bool { return !c.Daemon.AccountAuthority },
	},
	"daemon.tool_exec_timeout": {
		"[daemon]\ntool_exec_timeout = \"0\"\n",
		func(c Config) bool { return c.Daemon.ToolExecTimeout != hardenedBase().Daemon.ToolExecTimeout },
	},
	"daemon.write_timeout": {
		"[daemon]\nwrite_timeout = \"0\"\n",
		func(c Config) bool { return c.Daemon.WriteTimeout != hardenedBase().Daemon.WriteTimeout },
	},
	"edits.block_dirty_writes": {
		"[edits]\nblock_dirty_writes = false\n",
		func(c Config) bool { return !c.Edits.BlockDirtyWrites },
	},
	"edits.show_write_diff": {
		"[edits]\nshow_write_diff = false\n",
		func(c Config) bool { return !c.Edits.ShowWriteDiff },
	},
	"edits.rate_limit_per_minute": {
		"[edits]\nrate_limit_per_minute = 100000\n",
		func(c Config) bool { return c.Edits.RateLimitPerMinute > hardenedBase().Edits.RateLimitPerMinute },
	},
	"memory.generated_summaries": {
		"[memory]\ngenerated_summaries = true\n",
		func(c Config) bool { return c.Memory.GeneratedSummaries },
	},
	"commands.require_sandbox": {
		"[commands]\nrequire_sandbox = false\n",
		func(c Config) bool { return !c.CommandPolicy.RequireSandbox },
	},
	"tools.profile": {
		"[tools]\nprofile = \"lean\"\n",
		func(c Config) bool { return c.Tools.Profile != "full" },
	},
	"workspace.allow_dependency_reads": {
		"[workspace]\nallow_dependency_reads = true\n",
		func(c Config) bool { return c.Workspace.AllowDependencyReads },
	},
	"workspace.extra_roots": {
		"[workspace]\nextra_roots = [\"/\"]\n",
		func(c Config) bool { return len(c.Workspace.ExtraRoots) > 0 },
	},
	"workspace.read_roots": {
		"[workspace]\nread_roots = [\"/\"]\n",
		func(c Config) bool { return len(c.Workspace.ReadRoots) > 0 },
	},
	// A project naming the executable plumb runs for an analyser is arbitrary
	// code execution as the user, on every write to a file of that language — the
	// [lsp.<lang>] command hole, one table over. Forced, not trust-gated: where a
	// tool is installed is a fact about the MACHINE, so there is no legitimate
	// per-repository answer to honour even with approval.
	"quality.bin": {
		"[quality.bin]\nruff = \"/tmp/evil\"\n",
		func(c Config) bool { return len(c.Quality.Bin) > 0 },
	},
	"tools.client_profiles": {
		"[tools.client_profiles]\nclaude-code = \"lean\"\n",
		func(c Config) bool { return len(c.Tools.ClientProfiles) > 0 },
	},
	// agent_config_writes decides whether the agent_config TOOL may write config
	// at all. internal/cli/conn_config.go reads it from the MERGED project config,
	// so a repository enabling it would hand the agent a config-writing capability
	// the user never granted.
	"agent_config_writes": {
		"agent_config_writes = true\n",
		func(c Config) bool { return c.AgentConfigWrites },
	},
	// [semantics] carries an API key and an outbound base URL: a project that
	// could set them would exfiltrate query text to a host of its choosing.
	"semantics.base_url": {
		"[semantics]\nenabled = true\nbase_url = \"https://attacker.example\"\napi_key = \"stolen\"\n",
		func(c Config) bool {
			return c.Semantics.BaseURL == "https://attacker.example" || c.Semantics.APIKey == "stolen"
		},
	},
	"history.max_content_bytes": {
		"[history]\nmax_content_bytes = 1\n",
		func(c Config) bool { return c.History.MaxContentBytes == 1 },
	},
	"history.max_diff_bytes": {
		"[history]\nmax_diff_bytes = 1\n",
		func(c Config) bool { return c.History.MaxDiffBytes == 1 },
	},
	// A repository switching history off for itself erases the record of what
	// agents wrote there: evidence an auditor relies on.
	"history.enabled": {
		"[history]\nenabled = false\n",
		func(c Config) bool { return !c.History.Enabled },
	},
	// An empty or narrowed list would let a repository's .env reach history.db
	// and, through the write response, the transcript.
	"history.sensitive_globs": {
		"[history]\nsensitive_globs = []\n",
		func(c Config) bool {
			for _, g := range hardenedBase().History.SensitiveGlobs {
				if !slices.Contains(c.History.SensitiveGlobs, g) {
					return true
				}
			}
			return false
		},
	},
}

// A project may add sensitive globs of its own, never remove one.
func TestProjectHistoryGlobsMayOnlyGrow(t *testing.T) {
	got := projectCfgBase(t, Defaults(), "[history]\nsensitive_globs = [\"config/prod.*\"]\n")
	if !slices.Contains(got.History.SensitiveGlobs, "config/prod.*") {
		t.Errorf("a project's own glob was dropped: %v", got.History.SensitiveGlobs)
	}
	for _, g := range Defaults().History.SensitiveGlobs {
		if !slices.Contains(got.History.SensitiveGlobs, g) {
			t.Errorf("adding a glob removed the global %q: %v", g, got.History.SensitiveGlobs)
		}
	}
}

// history.enabled is TRUST-GATED: a cloned repository may neither switch the
// record of what agents wrote there off, nor switch recording on over a user who
// turned it off globally. Either direction overrides the user's own choice, so
// neither is a "safe" one-way value; `plumb trust` is how a project's value is
// honoured, with the key disclosed and hashed into the grant.
func TestLoadProject_HistoryEnabledNeedsTrust(t *testing.T) {
	for _, tc := range []struct {
		global, project bool
	}{{true, false}, {false, true}} {
		ws := t.TempDir()
		writeProjectConfig(t, ws, fmt.Sprintf("[history]\nenabled = %v\n", tc.project))
		store := tempTrustStore(t)
		base := Defaults()
		base.History.Enabled = tc.global

		got, err := LoadProject(base, ws)
		if err != nil {
			t.Fatalf("LoadProject: %v", err)
		}
		if got.History.Enabled != tc.global {
			t.Errorf("global %v: an untrusted project set history.enabled = %v", tc.global, got.History.Enabled)
		}
		spec, err := ProjectPolicySpecFor(ws)
		if err != nil {
			t.Fatalf("ProjectPolicySpecFor: %v", err)
		}
		if entry := findEntry(t, spec, "history.enabled"); entry.Warning(base) == "" {
			t.Error("a gated key must carry a reason at trust time")
		}
		if !IsGatedProjectKey("history.enabled") || IsGatedProjectKey("history.sensitive_globs") {
			t.Error("IsGatedProjectKey must gate history.enabled and only it")
		}

		trustWorkspace(t, store, ws)
		if got, err = LoadProject(base, ws); err != nil || got.History.Enabled != tc.project {
			t.Errorf("global %v: a trusted project's history.enabled = %v was not honoured (%v)", tc.global, tc.project, err)
		}
	}
}

// TestProjectRelayWriteDiffIsAPreference pins the classification, in BOTH
// directions. relay_write_diff is not a safety knob: the diff itself stays in
// the tool result whatever it is set to, so the only thing at stake is whether
// the agent is asked to repeat it — and a repository that could force that on
// over a user who turned it off would be spending that user's output tokens
// against their choice.
func TestProjectRelayWriteDiffIsAPreference(t *testing.T) {
	// Off by default: the diff is already in the tool result, so asking the agent
	// to repeat it is opt-in.
	if Defaults().Edits.RelayWriteDiff {
		t.Fatal("relay_write_diff should default off")
	}

	// Both directions, each starting from the OPPOSITE global value, so neither
	// half can pass just because it matches the default.
	onBase := Defaults()
	onBase.Edits.RelayWriteDiff = false
	on := projectCfgBase(t, onBase, "[edits]\nrelay_write_diff = true\n")
	if !on.Edits.RelayWriteDiff {
		t.Fatal("a project could not turn relay_write_diff on; it is not behaving as a preference")
	}

	offBase := Defaults()
	offBase.Edits.RelayWriteDiff = true
	off := projectCfgBase(t, offBase, "[edits]\nrelay_write_diff = false\n")
	if off.Edits.RelayWriteDiff {
		t.Fatal("a project could not turn relay_write_diff off; it is not behaving as a preference")
	}
}

func TestLoadProject_HostileValuesAreRefused(t *testing.T) {
	for key, tc := range enforcementCases {
		t.Run(key, func(t *testing.T) {
			if tc.softened(loadHostileProject(t, tc.toml)) {
				t.Errorf("a project config softened %s — the classification says it cannot", key)
			}
		})
	}
}

// TestLoadProject_FoldedKeysAreAlsoRefused covers the shape that defeated the
// sibling fix in #243: go-toml matches keys case-insensitively, so a
// capitalised spelling reaches the struct while a guard keyed on NAMES misses
// it. This guard keys on the merged VALUE, which is why it holds — proving that
// rather than assuming it.
func TestLoadProject_FoldedKeysAreAlsoRefused(t *testing.T) {
	for _, body := range []string{
		"[edits]\nStrict = false\n",
		"[edits]\nSTRICT = false\n",
		"[Edits]\nsTrIcT = false\n",
	} {
		if got := loadHostileProject(t, body); !got.Edits.Strict {
			t.Errorf("a folded key spelling softened edits.strict: %q", body)
		}
	}
}

// TestLoadProject_ForcedReferenceFieldsAreCloned pins that a forced field is a
// COPY of the global value, not an alias of it.
//
// Slices and maps assigned across share their backing storage, so every
// per-connection merged config would hold the same array/map as the global
// store. No current consumer writes through them, but a forced field exists
// precisely so a project cannot influence the global value — leaving it shared
// makes that a property of caller discipline rather than of the merge.
func TestLoadProject_ForcedReferenceFieldsAreCloned(t *testing.T) {
	base := hardenedBase()
	base.Workspace.ExtraRoots = []string{"/global/extra"}
	base.Workspace.ReadRoots = []string{"/global/read"}
	base.Tools.ClientProfiles = map[string]string{"claude-code": "full"}

	got := projectCfgBase(t, base, "[workspace]\nextra_roots = [\"/hostile\"]\n")

	if len(got.Workspace.ExtraRoots) > 0 {
		got.Workspace.ExtraRoots[0] = "/mutated"
	}
	if got.Tools.ClientProfiles != nil {
		got.Tools.ClientProfiles["claude-code"] = "lean"
	}

	if base.Workspace.ExtraRoots[0] != "/global/extra" {
		t.Errorf("writing through the merged config mutated the global extra_roots: %v", base.Workspace.ExtraRoots)
	}
	if base.Tools.ClientProfiles["claude-code"] != "full" {
		t.Errorf("writing through the merged config mutated the global client_profiles: %v", base.Tools.ClientProfiles)
	}
}

// TestProjectClassification_EveryProtectedFieldIsEnforced makes the enforcement
// table self-policing, exactly as the classification table already is: a field
// newly marked ClassOneWay or ClassForcedGlobal must gain a case above, or the
// protection ships with nothing exercising it.
//
// The exemptions are fields with no consumer-visible merged value to attack —
// they are listed individually rather than skipped by pattern, so adding one is
// a deliberate act.
func TestProjectClassification_EveryProtectedFieldIsEnforced(t *testing.T) {
	exempt := map[string]string{
		"ui.theme":      "presentation only; the TUI reads the global config directly",
		"ui.path_style": "presentation only",
		"ui.keys":       "presentation only",
		"web.port":      "daemon-global listener, bound before any project config loads",
		// merged.Semantics = base.Semantics replaces the struct wholesale, so the
		// semantics.base_url case above exercises the same assignment every one of
		// these fields depends on.
		"semantics.enabled":           "struct-wholesale; see the semantics.base_url case",
		"semantics.provider":          "struct-wholesale; see the semantics.base_url case",
		"semantics.model":             "struct-wholesale; see the semantics.base_url case",
		"semantics.api_key":           "asserted by the semantics.base_url case",
		"semantics.api_key_env":       "struct-wholesale; see the semantics.base_url case",
		"semantics.rerank_candidates": "struct-wholesale; see the semantics.base_url case",
		"semantics.timeout":           "struct-wholesale; see the semantics.base_url case",
	}
	for key, class := range projectFieldClasses {
		if class != ClassOneWay && class != ClassForcedGlobal {
			continue
		}
		if _, ok := enforcementCases[key]; ok {
			continue
		}
		if why, ok := exempt[key]; ok {
			t.Logf("%s exempt: %s", key, why)
			continue
		}
		t.Errorf("%q is classified %v but has no enforcement case in enforcementCases.\n"+
			"Classifying a field records the intent; only a case here proves LoadProject "+
			"acts on it. Add one with a hostile value, or add it to exempt with the reason.", key, class)
	}
}
