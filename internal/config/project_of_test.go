package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestProjectOfIsTheNearestConfiguredDirectory(t *testing.T) {
	outer := t.TempDir()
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
