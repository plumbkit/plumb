package lsppool

// homeguard_test.go — the identity machinery behind every $HOME workspace
// guard: how the home directory is determined (HomeDirs) and how a
// directory is compared against it (SameDirAs). The guards themselves are
// exercised where they live (pool_test.go, synthesise_root_test.go); this
// file pins the two properties nothing else held:
//
//   - SameDirAs fails OPEN on an empty home set — found as a surviving
//     mutation: flipping that branch to true was green across the entire repo.
//   - HomeDirs does not depend on $HOME alone — the daemon inherits the
//     client's environment, so an emptied or repointed $HOME must not disarm
//     the guard protecting the real home directory.

import (
	"os"
	"os/user"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/plumbkit/plumb/internal/sessionstate"
	"github.com/plumbkit/plumb/internal/testkit"
)

// TestSameDirAs_NoHomeFailsOpen pins the deliberate fail-open: when no home
// directory is determinable the guards go inert (return false), rather than
// treating EVERY directory as $HOME — which would refuse all detection on a
// machine with a broken environment. This branch had zero coverage: mutating
// it to fail-closed was green across the whole repo.
func TestSameDirAs_NoHomeFailsOpen(t *testing.T) {
	dir := testkit.TempDir(t)
	if SameDirAs(dir, nil) {
		t.Errorf("SameDirAs(%q, nil) = true; an empty home set must fail OPEN (guards inert), not claim every directory is $HOME", dir)
	}
	if SameDirAs(dir, []os.FileInfo{}) {
		t.Errorf("SameDirAs(%q, empty) = true; want false", dir)
	}
}

// TestSameDirAs_MatchesAnyOfSeveralHomes: the guard holds against EVERY home
// identity in the set, not just the first — that is what keeps a repointed
// $HOME from shadowing the real one.
func TestSameDirAs_MatchesAnyOfSeveralHomes(t *testing.T) {
	a, b := testkit.TempDir(t), testkit.TempDir(t)
	ai, err := os.Stat(a)
	if err != nil {
		t.Fatal(err)
	}
	bi, err := os.Stat(b)
	if err != nil {
		t.Fatal(err)
	}
	infos := []os.FileInfo{ai, bi}
	if !SameDirAs(a, infos) || !SameDirAs(b, infos) {
		t.Error("SameDirAs must match any identity in the set")
	}
	if SameDirAs(testkit.TempDir(t), infos) {
		t.Error("SameDirAs matched a directory in neither identity")
	}
}

// TestHomeDirInfos_SurvivesEmptyHOME: the guard's home identity does not hinge
// on the $HOME environment variable. The daemon inherits its environment from
// whichever client spawned it, so HOME="" (or unset) must fall back to the OS
// user database instead of silently disarming every $HOME guard.
func TestHomeDirInfos_SurvivesEmptyHOME(t *testing.T) {
	u, err := user.Current()
	if err != nil || u.HomeDir == "" {
		t.Skipf("no user database entry to fall back to: %v", err)
	}
	if _, err := os.Stat(u.HomeDir); err != nil {
		t.Skipf("user database home %q not stat-able: %v", u.HomeDir, err)
	}
	t.Setenv("HOME", "")
	if got := HomeDirs(); len(got) == 0 {
		t.Error("HomeDirs() = empty with HOME unset; must fall back to the OS user database (os/user.Current) so a client-controlled environment cannot disarm the guard")
	}
}

// TestHomeDirInfos_RealHomeGuardedDespiteRepointedHOME: repointing $HOME at a
// decoy directory must not remove the REAL home from the guarded set. Both
// identities are guarded: the decoy (it is the operative $HOME for a dotfiles
// checkout) and the user-database home (the directory actually holding the
// credentials the guard exists to protect).
func TestHomeDirInfos_RealHomeGuardedDespiteRepointedHOME(t *testing.T) {
	u, err := user.Current()
	if err != nil || u.HomeDir == "" {
		t.Skipf("no user database entry to cross-check: %v", err)
	}
	realHome, err := os.Stat(u.HomeDir)
	if err != nil {
		t.Skipf("user database home %q not stat-able: %v", u.HomeDir, err)
	}
	decoy := testkit.TempDir(t)
	t.Setenv("HOME", decoy)

	infos := HomeDirs()
	foundReal := false
	for _, info := range infos {
		if os.SameFile(info, realHome) {
			foundReal = true
		}
	}
	if !foundReal {
		t.Errorf("HomeDirs() with HOME=%q dropped the user-database home %q; a repointed $HOME must not unguard the real home directory", decoy, u.HomeDir)
	}
	if !SameDirAs(decoy, infos) {
		t.Errorf("HomeDirs() with HOME=%q does not guard the decoy; the operative $HOME must stay guarded too", decoy)
	}
}

// TestDetect_ResidualPlumbAtHomeIgnored is finding B2 on PR #288: detect
// consulted the .plumb marker BEFORE any home guard, so the bare ~/.plumb an
// earlier build's auto_attach_persist created kept resolving $HOME as the
// workspace — with auto_attach OFF, surviving every restart, making the
// SynthesiseRoot fix inert on any machine carrying the residue. At the home
// directory a .plumb now needs evidence of human intent (context.md or
// config.toml); a bare or purely machine-generated one is ignored.
func TestDetect_ResidualPlumbAtHomeIgnored(t *testing.T) {
	home := testkit.TempDir(t) // not t.TempDir: see the GOTMPDIR note in synthesise_root_test.go
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	testkit.Mkdir(t, filepath.Join(home, ".plumb"))
	// Daemon artefacts prove nothing about intent — they appear wherever a
	// session ran. The residue must stay residue with them present.
	testkit.WriteFile(t, filepath.Join(home, ".plumb", "topology.db"), "sqlite\n")
	sub := filepath.Join(home, "notes")
	testkit.Mkdir(t, sub)

	pool := detectTestPool()
	if root, _, err := pool.Detect(sub); err == nil {
		t.Fatalf("Detect(%q) = %q; a bare ~/.plumb (auto_attach_persist residue) must not resolve the home directory as a workspace", sub, root)
	}
	if root, _, err := pool.Detect(home); err == nil {
		t.Fatalf("Detect(%q) = %q; want an error for the residue marker", home, root)
	}
}

// TestDetect_DeliberatePlumbAtHomeHonoured is the control for the residue
// guard: a user who ran `plumb init` in their home directory has declared the
// intent the guard exists to demand, and that marker must keep working.
//
// context.md ONLY. An earlier version of this test also accepted config.toml,
// and review showed why that defeats the guard: config.toml is MACHINE-written
// by config.SetProjectValue, whose callers include the agent_config tool, the
// web settings API, and — with no opt-in at all — any project-scoped save in
// the TUI. A user who pinned $HOME once and then changed a single setting would
// have minted their own permanent proof of intent. The config.toml case below
// now asserts the OPPOSITE of what it used to, deliberately.
func TestDetect_DeliberatePlumbAtHomeHonoured(t *testing.T) {
	for _, tc := range []struct {
		evidence   string
		honoured   bool
		whyRefused string
	}{
		{evidence: "context.md", honoured: true},
		{evidence: "config.toml", honoured: false, whyRefused: "machine-written by SetProjectValue from the TUI, the web API and agent_config, so it proves nothing about intent"},
	} {
		t.Run(tc.evidence, func(t *testing.T) {
			home := testkit.TempDir(t)
			t.Setenv("HOME", home)
			t.Setenv("USERPROFILE", home)
			testkit.Mkdir(t, filepath.Join(home, ".plumb"))
			testkit.WriteFile(t, filepath.Join(home, ".plumb", tc.evidence), "# marker\n")
			sub := filepath.Join(home, "notes")
			testkit.Mkdir(t, sub)

			root, lang, err := detectTestPool().Detect(sub)
			if !tc.honoured {
				if err == nil {
					t.Errorf("Detect resolved %q as the workspace on the strength of a %s — %s",
						root, tc.evidence, tc.whyRefused)
				}
				return
			}
			if err != nil {
				t.Fatalf("Detect: %v — a deliberate ~/.plumb (%s) must be honoured", err, tc.evidence)
			}
			if root != home {
				t.Errorf("root = %q, want %q", root, home)
			}
			if lang != LanguageNone {
				t.Errorf("language = %q, want %q", lang, LanguageNone)
			}
		})
	}
}

// TestDetect_ReachingHomeStopsTheWalk is detect's half of finding S4: the old
// guard SKIPPED the home directory's markers but kept climbing, so a .git (or
// any marker) ABOVE the home directory resolved $HOME's parent as the
// workspace — wider than the $HOME capture the guard blocks. Reaching the
// home directory now terminates the walk with an error.
func TestDetect_ReachingHomeStopsTheWalk(t *testing.T) {
	base := testkit.TempDir(t)
	testkit.Mkdir(t, filepath.Join(base, ".git")) // a repo ABOVE the home directory
	home := filepath.Join(base, "home")
	testkit.Mkdir(t, home)
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	sub := filepath.Join(home, "notes")
	testkit.Mkdir(t, sub)

	if root, _, err := detectTestPool().Detect(sub); err == nil {
		t.Fatalf("Detect(%q) = %q; the walk must stop at the home directory, not resolve an ancestor above it", sub, root)
	}
}

// TestDetect_ProjectUnderResidualHomeStillResolves: the residue guard is about
// the home directory itself — a real project beneath it (where projects live)
// must be untouched by the ~/.plumb sitting above it.
func TestDetect_ProjectUnderResidualHomeStillResolves(t *testing.T) {
	home := testkit.TempDir(t)
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	testkit.Mkdir(t, filepath.Join(home, ".plumb")) // residue
	proj := filepath.Join(home, "Projects", "app")
	testkit.Mkdir(t, filepath.Join(proj, ".git"))
	sub := filepath.Join(proj, "internal")
	testkit.Mkdir(t, sub)

	root, _, err := detectTestPool().Detect(sub)
	if err != nil {
		t.Fatalf("Detect: %v", err)
	}
	if root != proj {
		t.Errorf("root = %q, want the project %q", root, proj)
	}
}

// TestHomeUnder_FixtureShapes pins homeUnder's probe semantics on fixtures:
// containment is answered by identity, for every suffix of home's components,
// regardless of how the candidate spells the route.
func TestHomeUnder_FixtureShapes(t *testing.T) {
	base := testkit.TempDir(t)
	home := filepath.Join(base, "home")
	testkit.Mkdir(t, home)
	testkit.Mkdir(t, filepath.Join(base, "a", "b"))
	deep := filepath.Join(base, "a", "b", "home2")
	testkit.Mkdir(t, deep)
	sibling := filepath.Join(base, "other")
	testkit.Mkdir(t, sibling)

	for _, tc := range []struct {
		name string
		dir  string
		want bool
	}{
		{"direct container", base, true},
		{"deep home", base, true},
		{"identity", home, true},
		{"identity with trailing slash", home + string(filepath.Separator), true},
		{"sibling is not a container", sibling, false},
		{"a directory under home is not a container", filepath.Join(home, "proj"), false},
		{"unrelated directory", testkit.TempDir(t), false},
		{"empty candidate", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			homeFor := home
			if tc.name == "deep home" {
				homeFor = deep
			}
			if got := homeUnder(tc.dir, homeFor); got != tc.want {
				t.Errorf("homeUnder(%q, %q) = %v, want %v", tc.dir, homeFor, got, tc.want)
			}
		})
	}
	if homeUnder("", home) {
		t.Error("homeUnder(\"\", home) = true; an empty candidate is never a container")
	}
	if homeUnder(base, "") {
		t.Error("homeUnder(base, \"\") = true; an empty home disables the predicate")
	}
}

// TestHomeUnder_SymlinkedSpellingOfContainer: a candidate reached THROUGH a
// symlink is still a container — the kernel resolves the probe join, which is
// the whole point of probing instead of walking.
func TestHomeUnder_SymlinkedSpellingOfContainer(t *testing.T) {
	base := testkit.TempDir(t)
	home := filepath.Join(base, "home")
	testkit.Mkdir(t, home)
	alias := filepath.Join(testkit.TempDir(t), "base-alias")
	if err := os.Symlink(base, alias); err != nil {
		t.Skipf("symlinks unsupported on this filesystem: %v", err)
	}
	if !homeUnder(alias, home) {
		t.Errorf("homeUnder(%q, %q) = false — a symlinked spelling of a container is still a container; the probe join is resolved by the kernel", alias, home)
	}
}

// TestHomeUnder_SymlinkInsideCandidate_DocumentedLimit pins the KNOWN limit of
// the shipped predicate: a symlink BELOW the candidate that reaches home under
// a name of its own is not caught, because the probe set only enumerates
// home's own component names (see homeUnder's doc comment and
// docs/threat-model.md). If a future guard closes this limit, update this
// test and the threat model together — silently changing either one is how
// the claim and the code drift apart.
func TestHomeUnder_SymlinkInsideCandidate_DocumentedLimit(t *testing.T) {
	base := testkit.TempDir(t)
	home := testkit.TempDir(t)
	link := filepath.Join(base, "sneaky")
	if err := os.Symlink(home, link); err != nil {
		t.Skipf("symlinks unsupported on this filesystem: %v", err)
	}
	if homeUnder(base, home) {
		t.Errorf("homeUnder caught a symlink-inside-the-candidate shape the shipped predicate documents as out of scope — update homeUnder's doc comment and docs/threat-model.md with the new coverage")
	}
}

// TestHomeUnder_MacOSSystemVolumeAliases runs the exact shapes issue #306 was
// defeated by, on a real macOS machine: /System/Volumes/Data CONTAINS $HOME
// while sharing an inode with neither /Users nor /, and
// /System/Volumes/Data/Users IS /Users (same inode) yet is not a lexical
// ancestor of $HOME's spelling. No fixture can reproduce firmlinks; both are
// probed live and skipped where the platform is absent.
func TestHomeUnder_MacOSSystemVolumeAliases(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("macOS firmlink shapes only")
	}
	if _, err := os.Stat("/System/Volumes/Data/Users"); err != nil {
		t.Skipf("no system-volume alias to probe: %v", err)
	}
	u, err := user.Current()
	if err != nil || u.HomeDir == "" {
		t.Skipf("no user-database home to contain: %v", err)
	}
	if _, err := os.Stat(u.HomeDir); err != nil {
		t.Skipf("home %q not stat-able: %v", u.HomeDir, err)
	}

	for _, dir := range []string{"/Users", "/", "/System/Volumes/Data", "/System/Volumes/Data/Users", filepath.Dir(u.HomeDir)} {
		if !homeUnder(dir, u.HomeDir) {
			t.Errorf("homeUnder(%q, %q) = false — a directory containing the home directory must be caught, whatever spelling names it (issue #306)", dir, u.HomeDir)
		}
	}
	if homeUnder(testkit.TempDir(t), u.HomeDir) {
		t.Error("homeUnder caught an ordinary temp directory — the predicate over-fires")
	}
}

// TestUndeclaredWideRootErr_OriginCarveOut pins the guard's decision table:
// refused for every weak origin, allowed for an explicit session_start (issue
// #182's contract), and never firing for an innocent directory.
func TestUndeclaredWideRootErr_OriginCarveOut(t *testing.T) {
	u, err := user.Current()
	if err != nil || u.HomeDir == "" {
		t.Skipf("no user-database home: %v", err)
	}
	wide := filepath.Dir(u.HomeDir)
	if wide == "/" || wide == "." || wide == "" {
		t.Skipf("home %q sits at the filesystem root; no container to test", u.HomeDir)
	}

	for _, origin := range []sessionstate.PinSource{sessionstate.PinSourceRoots, sessionstate.PinSourceUnknown} {
		if err := WideRootErr(wide, origin); err == nil {
			t.Errorf("WideRootErr(%q, %s) = nil — a root containing the home directory %q must be refused without a declaration", wide, origin, u.HomeDir)
		}
	}
	if err := WideRootErr(u.HomeDir, sessionstate.PinSourceRoots); err == nil {
		t.Errorf("WideRootErr(%q, roots) = nil — the home directory itself must be refused without a declaration", u.HomeDir)
	}
	if err := WideRootErr(wide, sessionstate.PinSourceSessionStart); err != nil {
		t.Errorf("WideRootErr(%q, session_start) = %v — an explicit declaration must succeed even for a wide root (issue #182)", wide, err)
	}
	proj := testkit.TempDir(t)
	for _, origin := range []sessionstate.PinSource{sessionstate.PinSourceRoots, sessionstate.PinSourceUnknown, sessionstate.PinSourceSessionStart} {
		if err := WideRootErr(proj, origin); err != nil {
			t.Errorf("WideRootErr(%q, %s) = %v — an ordinary directory is never refused", proj, origin, err)
		}
	}
}

// TestContainment_KeysOnDBHomeNotEnvHOME pins the keying decision of
// userDBHome: containment refuses a root by the OS user-database home, NOT by
// the client-repointable $HOME. Flipping the key to os.UserHomeDir left every
// shipped test green on a machine where the two agree (found by adversarial
// review); this test makes them disagree. A hermetic sandbox's checkout
// CONTAINS its repointed $HOME and must stay pinnable by a weak origin — the
// exact shape that broke the guard's first placement in detect() — while the
// decoy home itself and the real home's container stay refused.
func TestContainment_KeysOnDBHomeNotEnvHOME(t *testing.T) {
	u, err := user.Current()
	if err != nil || u.HomeDir == "" {
		t.Skipf("no user-database home: %v", err)
	}
	wide := filepath.Dir(u.HomeDir)
	if wide == "/" || wide == "." || wide == "" {
		t.Skipf("home %q sits at the filesystem root; no container to test", u.HomeDir)
	}

	candidate := testkit.TempDir(t) // the hermetic checkout
	decoyHome := filepath.Join(candidate, ".home")
	testkit.Mkdir(t, decoyHome)
	t.Setenv("HOME", decoyHome)
	t.Setenv("USERPROFILE", decoyHome)

	if err := WideRootErr(candidate, sessionstate.PinSourceUnknown); err != nil {
		t.Errorf("WideRootErr(%q, unknown) = %v — a checkout containing only a REPOINTED $HOME must stay pinnable; containment keys on the user-database home (HOME=$PWD/.home sandboxes, Bazel execroots, nix-shell, CI images)", candidate, err)
	}
	if err := WideRootErr(decoyHome, sessionstate.PinSourceUnknown); err == nil {
		t.Error("WideRootErr(decoy $HOME, unknown) = nil — the repointed $HOME is still a home directory by identity and must be refused")
	}
	if err := WideRootErr(wide, sessionstate.PinSourceUnknown); err == nil {
		t.Errorf("WideRootErr(%q, unknown) = nil — repointing $HOME must not unguard the machine's real home container %q", wide, u.HomeDir)
	}
}
