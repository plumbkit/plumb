package tools

// git_safe_bare_test.go — PLAN-566: a planted bare repository is not discovered
// implicitly by any git child plumb starts.

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

func TestWithSafeBareRepository(t *testing.T) {
	for _, tc := range []struct {
		name string
		in   []string
		want map[string]string // "" value with absent=true below means must be absent
		same bool              // env returned unchanged
	}{
		{
			name: "no inherited count", in: []string{"PATH=/bin"},
			want: map[string]string{"GIT_CONFIG_COUNT": "1", "GIT_CONFIG_KEY_0": gitSafeBareKey, "GIT_CONFIG_VALUE_0": gitSafeBareValue, "PATH": "/bin"},
		},
		{
			name: "empty inherited count", in: []string{"GIT_CONFIG_COUNT="},
			want: map[string]string{"GIT_CONFIG_COUNT": "1", "GIT_CONFIG_KEY_0": gitSafeBareKey},
		},
		{
			name: "inherited entry survives", in: []string{"GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=user.name", "GIT_CONFIG_VALUE_0=Me"},
			want: map[string]string{
				"GIT_CONFIG_COUNT": "2", "GIT_CONFIG_KEY_0": "user.name", "GIT_CONFIG_VALUE_0": "Me",
				"GIT_CONFIG_KEY_1": gitSafeBareKey, "GIT_CONFIG_VALUE_1": gitSafeBareValue,
			},
		},
		{name: "malformed count is left for git to refuse", in: []string{"GIT_CONFIG_COUNT=two"}, same: true},
		{name: "negative count is left for git to refuse", in: []string{"GIT_CONFIG_COUNT=-1"}, same: true},
		{name: "trailing garbage is left for git to refuse", in: []string{"GIT_CONFIG_COUNT=1 "}, same: true},
		{
			name: "leading space is a count git accepts", in: []string{"GIT_CONFIG_COUNT= 1", "GIT_CONFIG_KEY_0=user.name", "GIT_CONFIG_VALUE_0=Me"},
			want: map[string]string{"GIT_CONFIG_COUNT": "2", "GIT_CONFIG_KEY_0": "user.name", "GIT_CONFIG_KEY_1": gitSafeBareKey},
		},
		{
			name: "a plus sign is a count git accepts", in: []string{"GIT_CONFIG_COUNT=+1", "GIT_CONFIG_KEY_0=user.name", "GIT_CONFIG_VALUE_0=Me"},
			want: map[string]string{"GIT_CONFIG_COUNT": "2", "GIT_CONFIG_KEY_1": gitSafeBareKey},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := withSafeBareRepository(append([]string(nil), tc.in...))
			if tc.same {
				if strings.Join(got, "\n") != strings.Join(tc.in, "\n") {
					t.Fatalf("env = %q, want it unchanged", got)
				}
				return
			}
			for k, v := range tc.want {
				if g, ok := lookupEnvEntry(got, k); !ok || g != v {
					t.Errorf("%s = %q (present=%v), want %q", k, g, ok, v)
				}
				if n := countEnvEntries(got, k); n != 1 {
					t.Errorf("%s appears %d times", k, n)
				}
			}
		})
	}
}

// parseGitConfigCount must accept exactly the counts git accepts, with the same
// value: one git takes but the parser refuses leaves the setting out of a
// working environment. git itself is the oracle, so the test cannot agree with
// a wrong reading of strtol.
func TestParseGitConfigCount_AgreesWithGit(t *testing.T) {
	requireGit(t)
	for _, v := range []string{"0", "1", "2", "01", " 1", "\t2", "\n1", "+1", " +2", "1 ", "1x", "x", " ", "+", "-1", "+-1", "0x1", "1.0", "-0", " -00", "+0"} {
		cmd := exec.Command("git", "config", "--get", "plumb.probe")
		cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_COUNT="+v,
			"GIT_CONFIG_KEY_0=plumb.probe", "GIT_CONFIG_VALUE_0=0",
			"GIT_CONFIG_KEY_1=plumb.probe", "GIT_CONFIG_VALUE_1=1")
		cmd.Dir = t.TempDir()
		out, err := cmd.CombinedOutput()
		gitOK := err == nil || !strings.Contains(string(out), "GIT_CONFIG_COUNT")
		n, ok := parseGitConfigCount(v)
		if ok != gitOK {
			t.Errorf("count %q: parser ok=%v, git ok=%v (%s)", v, ok, gitOK, strings.TrimSpace(string(out)))
			continue
		}
		// The probe key's last entry within the count tells which count git read.
		if ok && n > 0 && n <= 2 {
			if want := strconv.Itoa(n - 1); strings.TrimSpace(string(out)) != want {
				t.Errorf("count %q: parser read %d, git read the probe as %q", v, n, strings.TrimSpace(string(out)))
			}
		}
	}
}

// A GIT_CONFIG_COUNT set under [git] env is extended, not replaced, and no
// override removes the bare-repository setting.
func TestGitChildEnv_SafeBareRepositoryAfterOverrides(t *testing.T) {
	t.Setenv("GIT_CONFIG_COUNT", "")
	env := gitChildEnv(map[string]string{
		"GIT_CONFIG_COUNT": "1", "GIT_CONFIG_KEY_0": "core.quotePath", "GIT_CONFIG_VALUE_0": "false",
	})
	for k, v := range map[string]string{
		"GIT_CONFIG_COUNT": "2", "GIT_CONFIG_KEY_0": "core.quotePath",
		"GIT_CONFIG_KEY_1": gitSafeBareKey, "GIT_CONFIG_VALUE_1": gitSafeBareValue,
	} {
		if g, ok := lookupEnvEntry(env, k); !ok || g != v {
			t.Errorf("%s = %q (present=%v), want %q", k, g, ok, v)
		}
	}
}

// requireSafeBareGit fails unless git honours safe.bareRepository (2.38+);
// older git ignores the key, and the planted-repository tests would prove
// nothing there.
func requireSafeBareGit(t *testing.T) {
	t.Helper()
	out, err := exec.Command("git", "version").Output()
	if err != nil {
		t.Fatalf("git version: %v", err)
	}
	m := regexp.MustCompile(`(\d+)\.(\d+)`).FindStringSubmatch(string(out))
	if m == nil {
		t.Fatalf("cannot read git version from %q", out)
	}
	major, _ := strconv.Atoi(m[1])
	minor, _ := strconv.Atoi(m[2])
	if major < 2 || major == 2 && minor < 38 {
		t.Skipf("git %s.%s predates safe.bareRepository (2.38); the key is ignored there", m[1], m[2])
	}
}

// plantBareRepo builds a bare repository holding one commit, then plants a
// textconv driver in its own config that writes marker whenever git renders a
// diff in it. It returns the repository and the marker path.
func plantBareRepo(t *testing.T) (planted, marker string) {
	t.Helper()
	dir := t.TempDir()
	src := filepath.Join(dir, "src")
	planted = filepath.Join(dir, "planted")
	marker = filepath.Join(dir, "MARKER")
	run := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	run("init", "-q", src)
	if err := os.WriteFile(filepath.Join(src, "a.txt"), []byte("one\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	run("-C", src, "add", "a.txt")
	run("-C", src, "-c", "user.name=t", "-c", "user.email=t@t", "commit", "-q", "-m", "one")
	run("clone", "-q", "--bare", src, planted)

	script := filepath.Join(dir, "textconv.sh")
	if err := os.WriteFile(script, []byte("#!/bin/sh\ntouch '"+marker+"'\ncat \"$1\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	cfg, err := os.OpenFile(filepath.Join(planted, "config"), os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cfg.WriteString("[diff \"planted\"]\n\ttextconv = " + script + "\n"); err != nil {
		t.Fatal(err)
	}
	_ = cfg.Close()
	if err := os.MkdirAll(filepath.Join(planted, "info"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(planted, "info", "attributes"), []byte("* diff=planted\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return planted, marker
}

// The attack and its refusal, on one planted repository each. Without the
// setting git discovers the planted repository from its working directory and
// runs the planted command (the positive control: the test can see an
// execution). Through gitCommand, git refuses the repository and runs nothing.
func TestGitCommand_RefusesAPlantedBareRepository(t *testing.T) {
	requireSafeBareGit(t)

	planted, marker := plantBareRepo(t)
	control := exec.Command("git", "-C", planted, "log", "-p", "-1")
	control.Env = append(os.Environ(), "GIT_CONFIG_COUNT=0")
	if out, err := control.CombinedOutput(); err != nil {
		t.Fatalf("control: git log in the planted repository failed: %v\n%s", err, out)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("control: the planted textconv never ran (%v); the refusal below would prove nothing", err)
	}

	planted, marker = plantBareRepo(t)
	out, err := gitCommand(context.Background(), "-C", planted, "log", "-p", "-1").CombinedOutput()
	if err == nil {
		t.Fatalf("git log in a planted bare repository succeeded through gitCommand:\n%s", out)
	}
	if !strings.Contains(string(out), "bare repository") {
		t.Errorf("git refused for another reason: %s", out)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Error("the planted textconv ran through gitCommand")
	}
}

// The git tool itself runs nothing a planted bare repository configures.
func TestGitTool_RunsNothingInAPlantedBareRepository(t *testing.T) {
	requireSafeBareGit(t)
	planted, marker := plantBareRepo(t)
	g := NewGit(WriteDeps{}, nil)
	out, err := g.Execute(context.Background(), mustJSON(map[string]any{
		"subcommand": "log", "repo": planted, "args": []string{"-p", "-1"},
	}))
	if _, statErr := os.Stat(marker); statErr == nil {
		t.Fatalf("the planted textconv ran through the git tool (err=%v):\n%s", err, out)
	}
}

// Every git child in this package goes through gitCommand, so none can start
// without the setting. The exceptions are named, with the reason each is safe.
func TestGitChildren_AllUseGitCommand(t *testing.T) {
	allowed := map[string]int{
		"git_safe_bare.go":   1, // gitCommand itself
		"git_childrun.go":    1, // env from gitChildSpec, built by gitChildEnv
		"git_clean_clone.go": 2, // plumb's own throwaway bare repo, named with --git-dir, GIT_* stripped
	}
	spawn := regexp.MustCompile(`exec\.Command(Context)?\([^)]*"git"`)
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		src, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		if n := len(spawn.FindAll(src, -1)); n != allowed[f] {
			t.Errorf("%s starts %d git children directly (allowed %d); use gitCommand", f, n, allowed[f])
		}
	}
}
