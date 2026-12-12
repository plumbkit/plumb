package config

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/plumbkit/plumb/internal/paths"
)

// markProject makes root a configured project (a .plumb/config.toml in it).
func markProject(t *testing.T, root string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(root, ".plumb"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(ProjectConfigPath(root), nil, 0o644); err != nil {
		t.Fatal(err)
	}
}

// symlinkOrSkip links link to target, skipping where the platform cannot.
func symlinkOrSkip(t *testing.T, target, link string) {
	t.Helper()
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("symlink: %v", err)
	}
}

func TestProjectOfIsTheNearestConfiguredDirectory(t *testing.T) {
	// HOME bounds the walk, so the test sees only its own tree: a temporary
	// directory may lie inside a configured project (a checkout's own
	// .plumb/config.toml when TMPDIR is inside it).
	base := t.TempDir()
	t.Setenv("HOME", base)
	outer := filepath.Join(base, "proj")
	inner := filepath.Join(outer, "nested")
	deep := filepath.Join(inner, "a", "b")
	if err := os.MkdirAll(deep, 0o755); err != nil {
		t.Fatal(err)
	}
	if got := ProjectOf(deep); got != "" {
		t.Errorf("with no config anywhere, ProjectOf = %q, want none", got)
	}
	for _, root := range []string{outer, inner} {
		markProject(t, root)
	}
	if got, want := ProjectOf(deep), paths.Canonical(inner); got != want {
		t.Errorf("ProjectOf(deep) = %q, want the nested project %q", got, want)
	}
	if got, want := ProjectOf(inner), paths.Canonical(inner); got != want {
		t.Errorf("ProjectOf(inner) = %q, want itself %q", got, want)
	}
	if got, want := ProjectOf(filepath.Join(outer, "other")), paths.Canonical(outer); got != want {
		t.Errorf("ProjectOf(outer/other) = %q, want the outer project %q", got, want)
	}
	if h, err := os.UserHomeDir(); err == nil {
		if got := ProjectOf(h); got != "" {
			t.Errorf("ProjectOf(home) = %q: the home directory is never a project", got)
		}
	}
}

// The walk stops below the home directory: a .plumb/config.toml in home is a
// machine-wide config in the wrong place, not the project of every file under it.
func TestProjectOfStopsBelowHome(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	if err := os.MkdirAll(filepath.Join(home, ".plumb"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(ProjectConfigPath(home), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	sub := filepath.Join(home, "code", "repo")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	if got := ProjectOf(sub); got != "" {
		t.Errorf("ProjectOf(home/code/repo) = %q: home's own config is no project", got)
	}
	// Control: a project below home is found.
	if err := os.MkdirAll(filepath.Join(sub, ".plumb"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(ProjectConfigPath(sub), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if got, want := ProjectOf(sub), paths.Canonical(sub); got != want {
		t.Errorf("control: ProjectOf(sub) = %q, want %q", got, want)
	}
}

// A directory reached through a symlink belongs to the project around its
// target. A link in an outer project pointing into a nested strict project was
// judged by the OUTER project, so the nested project's strict mode was skipped
// for a write made through the link.
func TestProjectOfFollowsASymlinkIntoANestedProject(t *testing.T) {
	// A canonical base, so the only symlink in the fixture is the one under test.
	base := paths.Canonical(t.TempDir())
	t.Setenv("HOME", base)
	outer := filepath.Join(base, "proj")
	inner := filepath.Join(outer, "nested")
	target := filepath.Join(inner, "sub")
	if err := os.MkdirAll(target, 0o755); err != nil {
		t.Fatal(err)
	}
	markProject(t, outer)
	markProject(t, inner)
	link := filepath.Join(outer, "link")
	symlinkOrSkip(t, target, link)

	want := paths.Canonical(inner)
	// Control: the plain path is the nested project's, as it always was.
	if got := ProjectOf(target); got != want {
		t.Fatalf("control: ProjectOf(plain path) = %q, want the nested project %q", got, want)
	}
	if got := ProjectOf(link); got != want {
		t.Errorf("ProjectOf(symlink into the nested project) = %q, want %q, not the outer project around the link", got, want)
	}
	// A directory not yet created below the link lands in the same project.
	if got := ProjectOf(filepath.Join(link, "new", "dir")); got != want {
		t.Errorf("ProjectOf(not-yet-existing path below the link) = %q, want %q", got, want)
	}
	// The other direction: a link out of a nested project into the outer one is
	// the outer project's.
	if err := os.MkdirAll(filepath.Join(outer, "other"), 0o755); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(inner, "out")
	symlinkOrSkip(t, filepath.Join(outer, "other"), out)
	if got, want := ProjectOf(out), paths.Canonical(outer); got != want {
		t.Errorf("ProjectOf(symlink out of the nested project) = %q, want the outer project %q", got, want)
	}
}

// The home bound holds when HOME is itself reached through a symlink: the walk
// compares canonical spellings on both sides, so a config in the home directory
// is still no project.
func TestProjectOfStopsBelowHomeReachedThroughASymlink(t *testing.T) {
	base := paths.Canonical(t.TempDir())
	realHome := filepath.Join(base, "real-home")
	sub := filepath.Join(realHome, "code", "repo")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	markProject(t, realHome)
	homeLink := filepath.Join(base, "home-link")
	symlinkOrSkip(t, realHome, homeLink)
	t.Setenv("HOME", homeLink)

	if got := ProjectOf(sub); got != "" {
		t.Errorf("ProjectOf(real-home/code/repo) = %q: home's own config is no project, whichever way HOME is spelt", got)
	}
	// Control: a project below the symlinked home is found.
	markProject(t, sub)
	if got, want := ProjectOf(filepath.Join(homeLink, "code", "repo")), paths.Canonical(sub); got != want {
		t.Errorf("control: ProjectOf(through the home link) = %q, want %q", got, want)
	}
}

// nearestProjectAbove is the project strictly above a workspace, walked from the
// same symlink-free spelling ProjectOf uses: the [git] tiers a workspace inherits
// must come from the project around where it really is, not around a link to it.
func TestNearestProjectAboveFollowsASymlinkIntoANestedProject(t *testing.T) {
	base := paths.Canonical(t.TempDir())
	t.Setenv("HOME", base)
	outer := filepath.Join(base, "proj")
	inner := filepath.Join(outer, "nested")
	target := filepath.Join(inner, "sub")
	if err := os.MkdirAll(target, 0o755); err != nil {
		t.Fatal(err)
	}
	markProject(t, outer)
	markProject(t, inner)
	link := filepath.Join(outer, "link")
	symlinkOrSkip(t, target, link)

	// Controls: the plain path is judged by the nested project, and the project
	// holding the workspace itself is never "above" it.
	if got := nearestProjectAbove(target); got != paths.Canonical(inner) {
		t.Fatalf("control: nearestProjectAbove(plain path) = %q, want the nested project %q", got, paths.Canonical(inner))
	}
	if got := nearestProjectAbove(inner); got != paths.Canonical(outer) {
		t.Fatalf("control: nearestProjectAbove(a project's own root) = %q, want the project above it, %q", got, paths.Canonical(outer))
	}
	if got, want := nearestProjectAbove(link), paths.Canonical(inner); got != want {
		t.Errorf("nearestProjectAbove(symlink into the nested project) = %q, want %q, not the outer project around the link", got, want)
	}
}

// The home bound holds for nearestProjectAbove when HOME is reached through a
// symlink: a config in the home directory is a machine-wide one, not the project
// a workspace under it belongs to, whichever way HOME is spelt.
func TestNearestProjectAboveStopsBelowHomeReachedThroughASymlink(t *testing.T) {
	base := paths.Canonical(t.TempDir())
	realHome := filepath.Join(base, "real-home")
	sub := filepath.Join(realHome, "code", "repo", "pkg")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	markProject(t, realHome)
	homeLink := filepath.Join(base, "home-link")
	symlinkOrSkip(t, realHome, homeLink)
	t.Setenv("HOME", homeLink)

	if got := nearestProjectAbove(sub); got != "" {
		t.Errorf("nearestProjectAbove(real-home/code/repo/pkg) = %q: home's own config is no project, whichever way HOME is spelt", got)
	}
	// Control: a project between the workspace and home is still found.
	repo := filepath.Join(realHome, "code", "repo")
	markProject(t, repo)
	if got, want := nearestProjectAbove(sub), paths.Canonical(repo); got != want {
		t.Errorf("control: nearestProjectAbove(sub) = %q, want %q", got, want)
	}
}
