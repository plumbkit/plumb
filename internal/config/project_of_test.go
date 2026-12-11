package config

import (
	"os"
	"path/filepath"
	"testing"
)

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
		if err := os.MkdirAll(filepath.Join(root, ".plumb"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(ProjectConfigPath(root), nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if got, want := ProjectOf(deep), canonRoot(inner); got != want {
		t.Errorf("ProjectOf(deep) = %q, want the nested project %q", got, want)
	}
	if got, want := ProjectOf(inner), canonRoot(inner); got != want {
		t.Errorf("ProjectOf(inner) = %q, want itself %q", got, want)
	}
	if got, want := ProjectOf(filepath.Join(outer, "other")), canonRoot(outer); got != want {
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
	if got, want := ProjectOf(sub), canonRoot(sub); got != want {
		t.Errorf("control: ProjectOf(sub) = %q, want %q", got, want)
	}
}
