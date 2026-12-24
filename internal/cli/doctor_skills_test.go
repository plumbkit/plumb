package cli

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/plumbkit/plumb/internal/clientsetup"
	"github.com/plumbkit/plumb/internal/testkit"
)

// TestSkillFreshnessResult covers every state the doctor pass can see. The
// drift case must stay informational (ok, no warn, no fix): stale skills are
// not a broken integration, they are content one `plumb skills sync` away, so
// a "!" would inflate doctor's warning count for a repair. Unregistered and
// no-channel clients produce no line at all — the grade must never suggest
// syncing a client whose config does not use plumb.
func TestSkillFreshnessResult(t *testing.T) {
	register := func(t *testing.T, dir string) (clientsetup.Target, string) {
		t.Helper()
		cfg := filepath.Join(dir, "mcp.json")
		skillsDir := filepath.Join(dir, "skills")
		if _, _, err := clientsetup.ClaudeDesktop.IntoFn(cfg, "/opt/plumb"); err != nil {
			t.Fatal(err)
		}
		return skillsTarget(cfg, skillsDir), skillsDir
	}

	t.Run("unregistered client produces no line", func(t *testing.T) {
		dir := t.TempDir()
		cfg := filepath.Join(dir, "mcp.json")
		if err := os.WriteFile(cfg, []byte(`{"mcpServers":{}}`), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, ok := skillFreshnessResult(skillsTarget(cfg, filepath.Join(dir, "skills"))); ok {
			t.Error("a client whose config does not register plumb must produce no line")
		}
	})

	t.Run("absent config produces no line", func(t *testing.T) {
		dir := t.TempDir()
		if _, ok := skillFreshnessResult(skillsTarget(filepath.Join(dir, "mcp.json"), t.TempDir())); ok {
			t.Error("a client with no config file must produce no line")
		}
	})

	t.Run("missing skills are informational", func(t *testing.T) {
		target, _ := register(t, t.TempDir())
		res, ok := skillFreshnessResult(target)
		if !ok {
			t.Fatal("a registered client with no skills installed must produce a line")
		}
		if !res.ok || res.warn || res.fix != "" {
			t.Errorf("skill drift must be informational (clean pass, no fix): %+v", res)
		}
		if res.subOf != target.Name {
			t.Errorf("subOf = %q, want the client row %q — an unlinked sub renders as a stray top-level row", res.subOf, target.Name)
		}
		if !strings.Contains(res.detail, "plumb skills sync test-client") {
			t.Errorf("detail must name the fix: %q", res.detail)
		}
	})

	t.Run("current skills produce no line", func(t *testing.T) {
		target, skillsDir := register(t, t.TempDir())
		writeShippedSkills(t, skillsDir)
		if _, ok := skillFreshnessResult(target); ok {
			t.Error("a client with current skills must produce no line")
		}
	})

	t.Run("one stale skill is reported", func(t *testing.T) {
		target, skillsDir := register(t, t.TempDir())
		writeShippedSkills(t, skillsDir)
		stale := filepath.Join(skillsDir, clientsetup.Skills()[0].Name, "SKILL.md")
		if err := os.WriteFile(stale, []byte("stale\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		res, ok := skillFreshnessResult(target)
		if !ok {
			t.Fatal("a stale skill must produce a line")
		}
		if !strings.Contains(res.detail, "1 stale") {
			t.Errorf("detail should count the stale skill: %q", res.detail)
		}
		if !strings.Contains(res.detail, "unknown version / hand-edited") {
			t.Errorf("a markerless stale skill must report its provenance as unknown: %q", res.detail)
		}
	})

	t.Run("stale skill reports its installing version", func(t *testing.T) {
		pinVersion(t, "0.16.3")
		target, skillsDir := register(t, t.TempDir())
		writeShippedSkills(t, skillsDir)
		stale := filepath.Join(skillsDir, clientsetup.Skills()[0].Name, "SKILL.md")
		if err := os.WriteFile(stale, []byte("<!-- plumb: 0.15.1 -->\nstale\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		res, ok := skillFreshnessResult(target)
		if !ok {
			t.Fatal("a stale skill must produce a line")
		}
		if !strings.Contains(res.detail, "installed by 0.15.1") {
			t.Errorf("detail must name the installing version: %q", res.detail)
		}
	})

	t.Run("no skill channel produces no line", func(t *testing.T) {
		dir := t.TempDir()
		cfg := filepath.Join(dir, "mcp.json")
		if _, _, err := clientsetup.ClaudeDesktop.IntoFn(cfg, "/opt/plumb"); err != nil {
			t.Fatal(err)
		}
		target := clientsetup.Target{
			Use: "plain", Name: "Plain Client",
			PathFn:    func() (string, error) { return cfg, nil },
			ExtractFn: clientsetup.ClaudeDesktopCommandExtractor,
		}
		if _, ok := skillFreshnessResult(target); ok {
			t.Error("a client with no skill channel must produce no line")
		}
	})
}

// TestDoctorSeesSkillDrift is the cross-check that the doctor grade and the
// status table read the same classification: drift the doctor reports must be
// exactly what skillStateAt sees, so a fix (`plumb skills sync`) cannot leave
// doctor still complaining.
func TestDoctorSeesSkillDrift(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	target := clientsetup.Qwen
	if _, _, err := target.IntoFn(mustPath(t, target.PathFn), "/opt/plumb"); err != nil {
		t.Fatal(err)
	}

	res, ok := skillFreshnessResult(target)
	if !ok {
		t.Fatal("a registered client with no skills installed must produce a line")
	}
	if !strings.Contains(res.detail, strconv.Itoa(len(clientsetup.Skills()))+" skill(s) missing") {
		t.Errorf("detail should count every embedded skill as missing: %q", res.detail)
	}

	testkit.CaptureStdout(t, func() {
		if _, err := runRoot(t, "skills", "sync", "qwen"); err != nil {
			t.Fatal(err)
		}
	})
	if _, ok := skillFreshnessResult(target); ok {
		t.Error("current skills must produce no doctor line")
	}
}

// skillsTarget is a skill-capable client with its config and skills directory at
// the given paths.
func skillsTarget(cfgPath, skillsDir string) clientsetup.Target {
	target := clientsetup.ClaudeDesktop
	target.Use, target.Name = "test-client", "Test Client"
	target.PathFn = func() (string, error) { return cfgPath, nil }
	target.SkillsDirFn = func() (string, error) { return skillsDir, nil }
	return target
}

// writeShippedSkills puts every shipped skill in dir, as it is in the binary.
func writeShippedSkills(t *testing.T, dir string) {
	t.Helper()
	for _, s := range clientsetup.Skills() {
		testkit.WriteFile(t, filepath.Join(dir, s.Name, "SKILL.md"), s.Content)
		for _, ref := range s.References {
			testkit.WriteFile(t, filepath.Join(dir, s.Name, "references", ref.Name), ref.Content)
		}
	}
}

func pinVersion(t *testing.T, v string) {
	t.Helper()
	old := Version
	Version = v
	t.Cleanup(func() { Version = old })
}
