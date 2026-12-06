package config

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// git_inherit.go decides where a workspace's [git] tiers come from when its own
// project config does not grant them (PLAN-575, the owner's option B for
// PLAN-567 finding 4).
//
// The tiers used to come from the pinned workspace's own .plumb/config.toml or,
// failing that, the global config. So the same push was allowed pinned at a
// superproject whose trusted config sets allow_push, and refused pinned at a
// worktree checked out inside it (super/wt-NNN), whose checkout says nothing
// about git. Work moved into a worktree silently lost the policy the
// user had granted the tree around it.
//
// The rule:
//
//  1. Base. The nearest project config ABOVE the workspace, if it is trusted and
//     sets part of the tier set (the allow_* switches and protected_branches);
//     otherwise a trusted checkout of the workspace's own repository family (a
//     linked worktree's main checkout, found through the trust store's records,
//     as sharedWorktreeGrant finds a grant to share); otherwise the global
//     config, as before. The base's tier set is taken whole.
//  2. Own. A workspace whose own TRUSTED config sets any part of the tier set
//     keeps its own set, filled from the global config, exactly as before
//     inheritance existed. Sets are never mixed key by key (see
//     inheritGitPolicy).
//  3. Narrow. An untrusted request may only tighten: an allow_* it sets to false
//     turns that tier off, and protected_branches it names are added. It can
//     never open a tier. A narrowing grants nothing, so it needs no trust, and a
//     repository may always ask plumb to be more careful with it.
//
// Inheriting from an ancestor widens nothing that was already out of reach.
// A session pinned at the trusted ancestor runs the git tool, with the
// ancestor's whole tier set, on any repository inside it, because `repo`
// chooses where git runs, not which policy applies. A workspace pinned directly
// inside it now gets the same set.
//
// Inheriting from the family does reach further. A checkout's grant now covers
// its own repository's linked worktrees wherever they live, on any branch,
// where before only a worktree with identical config shared it. It is the same
// repository with the same remotes, the grant was made for that repository,
// and the worktree's branch can only narrow. `plumb trust` says so when it
// records a grant.
//
// The walk is deliberately one step: the NEAREST config above decides, and one
// that is untrusted or silent about [git] passes nothing on. A recursive walk
// would reach any trusted config up the tree. Every `make test` puts its
// t.TempDir() under the checkout's .testcache, so on a developer machine a test
// workspace sits inside whatever tree holds the checkout, which may well be
// trusted with push. Those tests would then run with the developer's grants,
// and pass or fail differently in CI. The nearest config above .testcache is
// the checkout's own, which sets no [git];
// TestRepositoryConfigSetsNoGitSoTestsInheritNothing pins that.
//
// [git] env and the non-tier settings (commit_trailer, the timeouts) are not
// inherited. env names commands git runs, so it stays with the config the user
// trusted for this exact workspace.

// gitTierKeys are the [git] switches that open a tier, lower-cased as the
// decoder folds them.
var gitTierKeys = []string{"allow_writes", "allow_destructive", "allow_push"}

// inheritGitPolicy applies the rule above to merged, which holds the
// workspace's own project layer with the trust decision already made, and
// records on st where the tiers came from.
//
// The tier set (the allow_* switches and protected_branches) is inherited WHOLE
// or not at all, never mixed key by key between two configs. Mixing let push
// come from one config and the protected-branch list from another, so neither
// could stop a force-push to main: an ancestor that protects only "release"
// with push off, under a workspace trusted for push that names no list, gave
// push with main unprotected (PR #740 review, B1). A trusted workspace that
// sets any part of the set therefore keeps its own, filled from the global
// config exactly as before inheritance existed. This is the rule
// forceCapabilityFieldsToBase already follows: whole, never field by field.
func inheritGitPolicy(base Config, workspace string, raw map[string]any, merged *Config, st *ProjectPolicyStatus) {
	own := ownGitKeys(raw)
	if !st.Trusted || !setsGitTiers(own) {
		if from, g, ok := inheritedGit(base, workspace); ok {
			for _, key := range gitTierKeys {
				*gitTier(&merged.Git, key) = *gitTier(&g, key)
			}
			merged.Git.ProtectedBranches = slices.Clone(g.ProtectedBranches)
			st.GitFrom = from
		}
	}
	if !st.Trusted {
		st.GitNarrowed = narrowGit(own, &merged.Git)
	}
}

// setsGitTiers reports whether a [git] table sets any part of the tier set.
func setsGitTiers(own map[string]any) bool {
	for _, key := range append(slices.Clone(gitTierKeys), "protected_branches") {
		if _, ok := own[key]; ok {
			return true
		}
	}
	return false
}

// inheritedGit returns the [git] block a workspace inherits and the directory
// whose config supplied it, or ok=false when nothing above or beside it grants
// one.
func inheritedGit(base Config, workspace string) (from string, g GitConfig, ok bool) {
	if dir := nearestProjectAbove(workspace); dir != "" {
		if g, ok := trustedGitOf(base, dir); ok {
			return dir, g, true
		}
	}
	for _, dir := range projectPolicyTrust().familyCheckouts(workspace) {
		if g, ok := trustedGitOf(base, dir); ok {
			return dir, g, true
		}
	}
	return "", GitConfig{}, false
}

// trustedGitOf loads dir's own project layer, without inheritance (so the walk
// is one step and cannot cycle), and returns its [git] block when that config
// sets part of the tier set and the request is trusted. One that sets only
// commit_trailer, env or a timeout has no tiers to hand down, and naming it as
// their source would be false.
func trustedGitOf(base Config, dir string) (GitConfig, bool) {
	cfg, st, raw, err := projectLayer(base, dir)
	if err != nil || !st.Trusted || !setsGitTiers(ownGitKeys(raw)) {
		return GitConfig{}, false
	}
	return cfg.Git, true
}

// nearestProjectAbove returns the closest directory strictly above workspace
// that holds a .plumb/config.toml, or "". The walk stops below the home
// directory and the filesystem root: a config there is a machine-wide one in
// the wrong place, not a project the workspace belongs to.
func nearestProjectAbove(workspace string) string {
	if workspace == "" {
		return ""
	}
	home := ""
	if h, err := os.UserHomeDir(); err == nil {
		home = canonRoot(h)
	}
	dir := canonRoot(workspace)
	for {
		parent := filepath.Dir(dir)
		if parent == dir || parent == home || filepath.Dir(parent) == parent {
			return ""
		}
		if fileExists(ProjectConfigPath(parent)) {
			return parent
		}
		dir = parent
	}
}

// ownGitKeys returns the workspace's own [git] keys, lower-cased as the decoder
// binds them, with their raw values. Fold-variant tables ([git] and [GIT]) can
// name one key twice. A false then wins over any other value, so map order can
// never decide whether a narrowing applies.
func ownGitKeys(raw map[string]any) map[string]any {
	out := map[string]any{}
	for _, table := range rawTables(raw, "git") {
		for k, v := range table {
			key := strings.ToLower(k)
			if prev, ok := out[key].(bool); ok && !prev {
				continue
			}
			out[key] = v
		}
	}
	return out
}

// narrowGit applies an untrusted request's tightening to g and returns the keys
// that narrowed it. Only a literal false closes a tier; any other value, true
// included, is ignored, because opening is exactly what an untrusted request may
// not do.
func narrowGit(own map[string]any, g *GitConfig) []string {
	var narrowed []string
	for _, key := range gitTierKeys {
		if v, ok := own[key].(bool); ok && !v && *gitTier(g, key) {
			*gitTier(g, key) = false
			narrowed = append(narrowed, "git."+key)
		}
	}
	if list, ok := own["protected_branches"].([]any); ok {
		// After forceCapabilityFieldsToBase the slice can still be the live base
		// config's, so an append must never write into its backing array.
		g.ProtectedBranches = slices.Clone(g.ProtectedBranches)
		for _, v := range list {
			if b, ok := v.(string); ok && b != "" && !slices.Contains(g.ProtectedBranches, b) {
				g.ProtectedBranches = append(g.ProtectedBranches, b)
				narrowed = append(narrowed, "git.protected_branches")
			}
		}
	}
	return slices.Compact(narrowed)
}

// gitTier returns the field behind one of gitTierKeys.
func gitTier(g *GitConfig, key string) *bool {
	switch key {
	case "allow_writes":
		return &g.AllowWrites
	case "allow_destructive":
		return &g.AllowDestructive
	default:
		return &g.AllowPush
	}
}
