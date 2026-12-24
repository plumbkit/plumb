package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/plumbkit/plumb/internal/clientsetup"
	"github.com/plumbkit/plumb/internal/render"
	"github.com/plumbkit/plumb/internal/service"
)

// fakeBrew lays out a stand-in Homebrew prefix: a keg per version of formula
// plumb, each with an executable bin/plumb, and the opt link Homebrew points at
// the current one.
type fakeBrew struct {
	t    *testing.T
	root string
}

func newFakeBrew(t *testing.T) fakeBrew {
	t.Helper()
	// Resolved, so the paths a test expects are the ones HomebrewStable builds
	// even where the temp directory sits behind a link (/var on macOS).
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return fakeBrew{t: t, root: root}
}

// keg installs version and returns its bin/plumb.
func (b fakeBrew) keg(version string) string {
	b.t.Helper()
	bin := filepath.Join(b.root, "Cellar", "plumb", version, "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		b.t.Fatal(err)
	}
	exe := filepath.Join(bin, "plumb")
	if err := os.WriteFile(exe, []byte("#!/bin/sh\n"), 0o755); err != nil { //nolint:gosec // G306: a stand-in binary must be executable
		b.t.Fatal(err)
	}
	return exe
}

// current points opt/plumb at version's keg, as an install or upgrade does.
func (b fakeBrew) current(version string) string {
	b.t.Helper()
	opt := filepath.Join(b.root, "opt", "plumb")
	if err := os.MkdirAll(filepath.Dir(opt), 0o755); err != nil {
		b.t.Fatal(err)
	}
	_ = os.Remove(opt)
	if err := os.Symlink(filepath.Join("..", "Cellar", "plumb", version), opt); err != nil {
		b.t.Fatal(err)
	}
	return filepath.Join(opt, "bin", "plumb")
}

func installFrom(t *testing.T, exe string) {
	t.Helper()
	old := selfExecutable
	selfExecutable = func() (string, error) { return exe, nil }
	t.Cleanup(func() { selfExecutable = old })
}

func loadInstalledProfile(t *testing.T) service.Profile {
	t.Helper()
	p, err := service.Load()
	if err != nil {
		t.Fatalf("service.Load: %v", err)
	}
	return p
}

// On Linux os.Executable reports the keg even through the bin/ shim. A profile
// recording it would start the old version after an upgrade and nothing after
// a cleanup, so install records the formula's version-independent path.
func TestServiceInstall_FromAHomebrewKegRecordsTheStablePath(t *testing.T) {
	serviceInstallEnv(t)
	b := newFakeBrew(t)
	keg := b.keg("0.30.0")
	stable := b.current("0.30.0")
	installFrom(t, keg)

	if err := runServiceInstall(nil, nil); err != nil {
		t.Fatalf("runServiceInstall: %v", err)
	}
	if got := loadInstalledProfile(t).Executable; got != stable {
		t.Errorf("executable = %q, want the stable %q, not the keg %q", got, stable, keg)
	}
}

// A profile an earlier install pinned to a keg is repaired by the next install,
// which is the remedy doctor names.
func TestServiceInstall_RepairsAProfilePinnedToAKeg(t *testing.T) {
	u := serviceInstallEnv(t)
	b := newFakeBrew(t)
	keg := b.keg("0.30.0")
	stable := b.current("0.30.0")
	writeProfile(t, service.Default(u, keg, "/install/bin:/usr/bin"))
	installFrom(t, keg)

	if err := runServiceInstall(nil, nil); err != nil {
		t.Fatalf("runServiceInstall: %v", err)
	}
	if got := loadInstalledProfile(t).Executable; got != stable {
		t.Errorf("executable = %q, want the repaired stable %q", got, stable)
	}
}

// After an upgrade and a cleanup the recorded keg is gone. The launch starts
// the formula's current version rather than refusing or starting the old one.
func TestResolveLaunchSpec_AKegProfileLaunchesTheFormulasCurrentVersion(t *testing.T) {
	p := withCanonicalService(t)
	b := newFakeBrew(t)
	b.keg("0.30.1")
	stable := b.current("0.30.1")
	p.Executable = filepath.Join(b.root, "Cellar", "plumb", "0.30.0", "bin", "plumb") // cleaned up
	writeProfile(t, p)

	spec, err := resolveLaunchSpec()
	if err != nil {
		t.Fatalf("resolveLaunchSpec: %v", err)
	}
	if spec.Executable != stable {
		t.Errorf("executable = %q, want the current version %q", spec.Executable, stable)
	}
}

// An upgraded keg that still exists (before a cleanup) is the old version: the
// launch must not start it.
func TestResolveLaunchSpec_AnOldKegStillOnDiskIsNotStarted(t *testing.T) {
	p := withCanonicalService(t)
	b := newFakeBrew(t)
	old := b.keg("0.30.0")
	b.keg("0.30.1")
	stable := b.current("0.30.1")
	p.Executable = old
	writeProfile(t, p)

	spec, err := resolveLaunchSpec()
	if err != nil {
		t.Fatalf("resolveLaunchSpec: %v", err)
	}
	if spec.Executable != stable {
		t.Errorf("executable = %q, want the current version %q, not the old keg", spec.Executable, stable)
	}
}

// A client config is a record of this binary too, run later by the client. On
// Linux it would otherwise name the keg, and the client would keep starting the
// old `plumb serve` after an upgrade, then nothing after a cleanup.
func TestSetupTarget_FromAHomebrewKegRecordsTheStablePathInTheClientConfig(t *testing.T) {
	serviceInstallEnv(t)
	home := t.TempDir()
	t.Setenv("HOME", home) // where CodexConfigPath resolves
	t.Setenv("CODEX_HOME", "")
	b := newFakeBrew(t)
	keg := b.keg("0.30.0")
	stable := b.current("0.30.0")
	installFrom(t, keg)

	if err := clientsetup.Register(clientsetup.Codex); err != nil {
		t.Fatalf("Register(codex): %v", err)
	}
	cfgPath, err := clientsetup.Codex.PathFn()
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatalf("reading the codex config: %v", err)
	}
	if !strings.Contains(string(data), stable) || strings.Contains(string(data), keg) {
		t.Errorf("the codex config does not record the stable %s instead of the keg %s:\n%s", stable, keg, data)
	}
	if got := loadInstalledProfile(t).Executable; got != stable {
		t.Errorf("profile executable = %q, want %q", got, stable)
	}
}

func TestCheckServiceProfile(t *testing.T) {
	t.Run("none recorded fails and names plumb setup", func(t *testing.T) {
		serviceInstallEnv(t)
		r := onlyResult(t, checkServiceProfile())
		if r.ok || !strings.Contains(r.fix, "plumb setup") {
			t.Errorf("got %+v; want a failure whose fix names `plumb setup`", r)
		}
	})
	t.Run("a usable profile passes", func(t *testing.T) {
		withCanonicalService(t)
		r := onlyResult(t, checkServiceProfile())
		if !r.ok || r.warn {
			t.Errorf("got %+v; want a clean pass", r)
		}
	})
	t.Run("a keg path warns and names the stable path", func(t *testing.T) {
		p := withCanonicalService(t)
		b := newFakeBrew(t)
		p.Executable = b.keg("0.30.0")
		stable := b.current("0.30.0")
		writeProfile(t, p)
		r := onlyResult(t, checkServiceProfile())
		if !r.ok || !r.warn || !strings.Contains(r.detail, render.ContractPath(stable)) {
			t.Errorf("got %+v; want a warning naming the stable path %s", r, stable)
		}
	})
	t.Run("an unreadable profile fails and names service install", func(t *testing.T) {
		withCanonicalService(t)
		path, err := service.Path()
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("executable = [not toml"), 0o600); err != nil {
			t.Fatal(err)
		}
		r := onlyResult(t, checkServiceProfile())
		if r.ok || !strings.Contains(r.fix, "plumb service install") {
			t.Errorf("got %+v; want a failure naming `plumb service install`", r)
		}
	})
	t.Run("a missing executable fails", func(t *testing.T) {
		p := withCanonicalService(t)
		p.Executable = filepath.Join(t.TempDir(), "gone")
		writeProfile(t, p)
		if r := onlyResult(t, checkServiceProfile()); r.ok {
			t.Errorf("got %+v; want a failure", r)
		}
	})
	t.Run("legacy mode omits the row", func(t *testing.T) {
		withTempRuntime(t)
		t.Setenv("PLUMB_ACCOUNT_AUTHORITY", "")
		if got := checkServiceProfile(); len(got) != 0 {
			t.Errorf("got %+v; want no row in legacy mode", got)
		}
	})
}

func onlyResult(t *testing.T, rs []checkResult) checkResult {
	t.Helper()
	if len(rs) != 1 {
		t.Fatalf("got %d results, want exactly 1: %+v", len(rs), rs)
	}
	return rs[0]
}
