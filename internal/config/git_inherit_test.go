package config

import (
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"testing"

	"github.com/pelletier/go-toml/v2"
)

// git_inherit_test.go pins PLAN-575: where a workspace's [git] tiers come from
// when its own config does not grant them (git_inherit.go).

const pushGrant = "[git]\nallow_push = true\n"

// trustedProject writes body as dir's project config and trusts that content.
func trustedProject(t *testing.T, s *TrustStore, dir, body string) {
	t.Helper()
	writeProjectConfig(t, dir, body)
	trustForProject(t, s, dir)
}

func loadGit(t *testing.T, ws string) (GitConfig, ProjectPolicyStatus) {
	t.Helper()
	cfg, st, err := LoadProjectWithPolicy(Defaults(), ws)
	if err != nil {
		t.Fatalf("LoadProjectWithPolicy(%s): %v", ws, err)
	}
	return cfg.Git, st
}

func mkdir(t *testing.T, dir string) string {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestGitInherit_FromTheNearestTrustedProjectAbove(t *testing.T) {
	s := tempTrustStore(t)
	super := realTempDir(t)
	trustedProject(t, s, super, pushGrant)

	cases := map[string]string{
		// A worktree checked out inside a superproject,
		// whose own config says nothing about git.
		"no config":              "",
		"a config without [git]": "[tasks.go.env]\nGOTMPDIR = \"x\"\n",
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			wt := mkdir(t, filepath.Join(super, "wt-"+filepath.Base(t.Name())))
			if body != "" {
				writeProjectConfig(t, wt, body)
			}
			g, st := loadGit(t, wt)
			if !g.AllowPush || st.GitFrom != canonRoot(super) {
				t.Errorf("push = %v from %q; want the trusted superproject's grant, from %q", g.AllowPush, st.GitFrom, super)
			}
		})
	}
}

// An untrusted config cannot open a tier: not its own, and not by any
// inheritance. The base it narrows is the ancestor's.
func TestGitInherit_AnUntrustedConfigOnlyNarrows(t *testing.T) {
	s := tempTrustStore(t)
	super := realTempDir(t)
	trustedProject(t, s, super, "[git]\nallow_push = true\nallow_destructive = false\n")

	t.Run("cannot open a tier the ancestor keeps shut", func(t *testing.T) {
		wt := mkdir(t, filepath.Join(super, "opens"))
		writeProjectConfig(t, wt, "[git]\nallow_destructive = true\nprotected_branches = []\n")
		g, _ := loadGit(t, wt)
		if g.AllowDestructive {
			t.Error("an untrusted allow_destructive = true opened the tier")
		}
		if !reflect.DeepEqual(g.ProtectedBranches, []string{"main", "master"}) {
			t.Errorf("an untrusted empty protected_branches removed protection: %v", g.ProtectedBranches)
		}
	})
	t.Run("closes a tier the ancestor opens", func(t *testing.T) {
		wt := mkdir(t, filepath.Join(super, "closes"))
		writeProjectConfig(t, wt, "[git]\nallow_push = false\nprotected_branches = [\"release\"]\n")
		g, st := loadGit(t, wt)
		if g.AllowPush {
			t.Error("an untrusted allow_push = false did not close the inherited tier")
		}
		if !reflect.DeepEqual(g.ProtectedBranches, []string{"main", "master", "release"}) {
			t.Errorf("protected_branches = %v; a narrowing adds to the inherited list", g.ProtectedBranches)
		}
		if want := []string{"git.allow_push", "git.protected_branches"}; !reflect.DeepEqual(st.GitNarrowed, want) {
			t.Errorf("GitNarrowed = %v, want %v", st.GitNarrowed, want)
		}
	})
}

// A trusted workspace that sets any part of the tier set keeps its own set,
// filled from the global config, never mixed with the ancestor's. One that sets
// only non-tier keys inherits the whole set and keeps its own other settings.
func TestGitInherit_AWorkspacesOwnTrustedTierSetStandsWhole(t *testing.T) {
	s := tempTrustStore(t)
	super := realTempDir(t)
	trustedProject(t, s, super, "[git]\nallow_push = true\nallow_destructive = true\n")

	wt := mkdir(t, filepath.Join(super, "own-tiers"))
	trustedProject(t, s, wt, "[git]\nallow_destructive = false\ncommit_trailer = true\n")
	g, st := loadGit(t, wt)
	if g.AllowDestructive || g.AllowPush || st.GitFrom != "" {
		t.Errorf("a workspace with its own trusted tier key got the ancestor's set mixed in: %+v from %q", g, st.GitFrom)
	}

	wt = mkdir(t, filepath.Join(super, "trailer-only"))
	trustedProject(t, s, wt, "[git]\ncommit_trailer = true\n")
	g, st = loadGit(t, wt)
	if !g.AllowPush || !g.AllowDestructive || st.GitFrom != canonRoot(super) {
		t.Errorf("a workspace setting no tier did not inherit the ancestor's set: %+v from %q", g, st.GitFrom)
	}
	if !g.CommitTrailer {
		t.Error("the workspace's own non-tier [git] setting was lost")
	}
}

// TestGitInherit_NeverPushWithAListNeitherConfigPairedWithIt is the PR #740
// review's B1. Mixing tier keys between two configs let allow_push come from one
// and the protected-branch list from the other, so a force-push to main was
// allowed though neither config allowed it.
func TestGitInherit_NeverPushWithAListNeitherConfigPairedWithIt(t *testing.T) {
	cases := []struct{ name, ancestor, own string }{
		{
			"push from the workspace, the list from the ancestor",
			"[git]\nprotected_branches = [\"release\"]\n", "[git]\nallow_push = true\n",
		},
		{
			"push from the ancestor, an empty list from the workspace",
			pushGrant, "[git]\nprotected_branches = []\n",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s := tempTrustStore(t)
			super := realTempDir(t)
			trustedProject(t, s, super, c.ancestor)
			wt := mkdir(t, filepath.Join(super, "wt"))
			trustedProject(t, s, wt, c.own)
			g, _ := loadGit(t, wt)
			if g.AllowPush && !slices.Contains(g.ProtectedBranches, "main") {
				t.Errorf("push with main unprotected, from two configs neither of which allowed it: %+v", g)
			}
		})
	}
}

func TestGitInherit_NothingFromAnUntrustedOrSilentNearestProject(t *testing.T) {
	s := tempTrustStore(t)
	root := realTempDir(t)
	trustedProject(t, s, root, pushGrant)

	t.Run("untrusted ancestor", func(t *testing.T) {
		mid := mkdir(t, filepath.Join(root, "untrusted"))
		writeProjectConfig(t, mid, pushGrant) // asks, never trusted
		g, st := loadGit(t, mkdir(t, filepath.Join(mid, "wt")))
		if g.AllowPush || st.GitFrom != "" {
			t.Errorf("an untrusted ancestor's request was inherited: push = %v from %q", g.AllowPush, st.GitFrom)
		}
	})
	// The walk is one step: the nearest project decides. This is what keeps a
	// test workspace under <checkout>/.testcache from inheriting whatever a
	// developer trusted above the checkout.
	t.Run("nearest project sets no [git]", func(t *testing.T) {
		mid := mkdir(t, filepath.Join(root, "silent"))
		writeProjectConfig(t, mid, "[tasks.go.env]\nGOTMPDIR = \"x\"\n")
		g, st := loadGit(t, mkdir(t, filepath.Join(mid, ".testcache", "TestX", "001")))
		if g.AllowPush || st.GitFrom != "" {
			t.Errorf("a grant two projects up was inherited through a [git]-silent one: push = %v from %q", g.AllowPush, st.GitFrom)
		}
	})
	// Trusted, but for something other than [git]: still nothing to inherit, and
	// it must not be named as the source of a policy it never set.
	t.Run("nearest project is trusted but sets no [git]", func(t *testing.T) {
		mid := mkdir(t, filepath.Join(root, "trusted-silent"))
		trustedProject(t, s, mid, "[collab]\nmailbox = true\n")
		g, st := loadGit(t, mkdir(t, filepath.Join(mid, "wt")))
		if g.AllowPush || st.GitFrom != "" {
			t.Errorf("a trusted [git]-silent project was treated as a [git] source: push = %v from %q", g.AllowPush, st.GitFrom)
		}
	})
}

// A linked worktree outside its repository's tree inherits from the trusted
// checkout of its own repository family, found through the trust record.
func TestGitInherit_FromTheRepositoryFamily(t *testing.T) {
	requireGitBinary(t)
	s := tempTrustStore(t)
	root := realTempDir(t)
	main := filepath.Join(root, "main")
	initConfigRepo(t, main, pushGrant)
	trustForProject(t, s, main)
	wt := filepath.Join(root, "elsewhere", "wt") // not under main
	gitCmd(t, main, "worktree", "add", "-q", "-b", "feature", wt, "main")
	// The branch drops the config, so neither its own nor a shared grant applies.
	gitCmd(t, wt, "rm", "-q", ".plumb/config.toml")

	g, st := loadGit(t, wt)
	if !g.AllowPush || st.GitFrom != canonRoot(main) {
		t.Errorf("push = %v from %q; want the family checkout's grant, from %q", g.AllowPush, st.GitFrom, main)
	}

	// A plain directory beside it, not a worktree of that repository, gets
	// nothing: the family is git's answer, not a guess from the layout.
	g, st = loadGit(t, mkdir(t, filepath.Join(root, "elsewhere", "plain")))
	if g.AllowPush || st.GitFrom != "" {
		t.Errorf("a non-member inherited the family grant: push = %v from %q", g.AllowPush, st.GitFrom)
	}
}

// The environment still has the last word over an inherited tier.
func TestGitInherit_EnvironmentOverrideWins(t *testing.T) {
	s := tempTrustStore(t)
	super := realTempDir(t)
	trustedProject(t, s, super, pushGrant)
	t.Setenv("PLUMB_GIT_ALLOW_PUSH", "false")
	if g, _ := loadGit(t, mkdir(t, filepath.Join(super, "wt"))); g.AllowPush {
		t.Error("PLUMB_GIT_ALLOW_PUSH=false did not override the inherited grant")
	}
}

// Narrowing appends to protected_branches. Untrusted, that slice starts as the
// base config's own, which the caller holds in a live store, so the append must
// never write into it.
func TestGitInherit_NarrowingNeverWritesIntoTheBase(t *testing.T) {
	tempTrustStore(t)
	ws := projectConfigWorkspace(t, "[git]\nprotected_branches = [\"release\"]\n")
	base := Defaults()
	base.Git.ProtectedBranches = make([]string, 2, 8) // room to append in place
	copy(base.Git.ProtectedBranches, []string{"main", "master"})
	if _, _, err := LoadProjectWithPolicy(base, ws); err != nil {
		t.Fatal(err)
	}
	if got := base.Git.ProtectedBranches[:3]; got[2] != "" {
		t.Errorf("narrowing wrote into the base config's slice: %v", got)
	}
}

// TestRepositoryConfigSetsNoGitSoTestsInheritNothing guards the premise the
// one-step walk relies on. `make test` puts every t.TempDir() under the
// checkout's .testcache, whose nearest project above is this repository's own
// config. While that config sets no [git], no test inherits a grant a
// developer trusted further up (a superproject trusted with push). Give it
// a [git] block and tests would run with those grants on a developer machine
// and without them in CI.
func TestRepositoryConfigSetsNoGitSoTestsInheritNothing(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "..", ".plumb", "config.toml"))
	if err != nil {
		t.Skipf("no repository config: %v", err)
	}
	raw := map[string]any{}
	if err := toml.Unmarshal(data, &raw); err != nil {
		t.Fatal(err)
	}
	if keys := ownGitKeys(raw); len(keys) != 0 {
		t.Errorf("the repository's .plumb/config.toml sets [git] %v: tests under .testcache would inherit through it", keys)
	}
}

// The protected-branch list is a tier setting too: the ancestor's trusted list
// is the base a worktree inherits, and the worktree's own untrusted names are
// added to it.
func TestGitInherit_TheProtectedBranchListIsInherited(t *testing.T) {
	s := tempTrustStore(t)
	super := realTempDir(t)
	trustedProject(t, s, super, "[git]\nallow_push = true\nprotected_branches = [\"trunk\"]\n")

	g, _ := loadGit(t, mkdir(t, filepath.Join(super, "wt")))
	if !reflect.DeepEqual(g.ProtectedBranches, []string{"trunk"}) {
		t.Errorf("protected_branches = %v, want the ancestor's [trunk]", g.ProtectedBranches)
	}
	wt := mkdir(t, filepath.Join(super, "narrowing"))
	writeProjectConfig(t, wt, "[git]\nprotected_branches = [\"release\"]\n")
	if g, _ := loadGit(t, wt); !reflect.DeepEqual(g.ProtectedBranches, []string{"trunk", "release"}) {
		t.Errorf("protected_branches = %v, want the ancestor's list plus the worktree's [trunk release]", g.ProtectedBranches)
	}
}

// An ancestor whose trusted [git] sets no tier has none to hand down, and must
// not be named as the source of the global ones.
func TestGitInherit_AnAncestorWithoutTiersIsNoSource(t *testing.T) {
	s := tempTrustStore(t)
	super := realTempDir(t)
	trustedProject(t, s, super, "[git]\ncommit_trailer = true\n")
	if _, st := loadGit(t, mkdir(t, filepath.Join(super, "wt"))); st.GitFrom != "" {
		t.Errorf("GitFrom = %q for an ancestor that sets no tier", st.GitFrom)
	}
}

// Fold-variant tables can name a key twice. A false always wins, so map order
// never decides whether an untrusted narrowing applies.
func TestGitInherit_AFalseInAnySpellingNarrows(t *testing.T) {
	tempTrustStore(t)
	ws := projectConfigWorkspace(t, "[git]\nallow_push = false\n\n[GIT]\nallow_push = true\n")
	base := Defaults()
	base.Git.AllowPush = true
	for range 20 { // map iteration order varies run to run
		cfg, _, err := LoadProjectWithPolicy(base, ws)
		if err != nil {
			t.Skipf("this TOML decoder refuses fold-variant duplicate tables: %v", err)
		}
		if cfg.Git.AllowPush {
			t.Fatal("an untrusted allow_push = false in one spelling was lost to a true in another")
		}
	}
}
