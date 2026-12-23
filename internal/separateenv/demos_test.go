package separateenv

import (
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// The demos in docs/demos start and stop the account's plumb daemon, so
// common.sh carries a copy of this package's rule in bash. These tests hold the
// copy to the shared vectors, and the scripts to what they promise around it:
// a refusal, or a profile or daemon already here, means no plumb command that
// changes anything. Every plumb the scripts call here is a stub, so no daemon
// starts and the tests may run anywhere. The demos themselves run against a real
// plumb in `make docker-cleanroom`.

var demoScripts = []string{"two-agents-one-file.sh", "daemon-respawn.sh"}

// What the real commands print when the account has neither.
const (
	noProfile = "Error: no plumb service profile"
	noDaemon  = "none — no plumb daemon is running"
)

// demo is one run of a demo script against stubs. The zero value of each field
// is the ordinary case: Linux, declared a VM, plumb not in use, a driver that
// succeeds.
type demo struct {
	goos       string            // GOOS the stub uname reports
	env        map[string]string // nil: PLUMB_SEPARATE_ENV=vm
	readable   []string          // container markers that exist
	profile    bool              // a service profile exists already
	showSays   string            // what `service show` prints without a profile
	daemonSays string            // what `debug daemons` prints
	realPython bool              // run the real driver, not a stub
	serve      string            // shell the stub `plumb serve` runs before it fails
	driverExit string            // the stub driver's exit status
}

type demoResult struct {
	exit    int
	out     string
	calls   []string // the plumb commands run, in order
	profile bool     // a service profile is there afterwards
	tmp     string   // the DEMO_TMP the driver saw
}

func (r demoResult) changed() bool {
	return slices.ContainsFunc(r.calls, func(c string) bool {
		return c != "service show" && c != "debug daemons"
	})
}

func runDemo(t *testing.T, script string, d demo) demoResult {
	t.Helper()
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("bash not found on PATH")
	}
	dir := t.TempDir()
	path := func(name string) string { return filepath.Join(dir, name) }
	write := func(name, body string) {
		t.Helper()
		if err := os.WriteFile(path(name), []byte(body), 0o700); err != nil { //nolint:gosec // stubs have to be executable
			t.Fatal(err)
		}
	}
	for _, sub := range []string{"bin", "demos", "markers", "home"} {
		if err := os.Mkdir(path(sub), 0o700); err != nil {
			t.Fatal(err)
		}
	}

	// The scripts, looking for the container markers below dir, not at the root,
	// so the answer does not depend on where this test runs.
	for _, name := range []string{"common.sh", "demo_agent.py", script} {
		raw, err := os.ReadFile(filepath.Join("..", "..", "docs", "demos", name))
		if err != nil {
			t.Fatal(err)
		}
		body := string(raw)
		if name == "common.sh" {
			for _, marker := range ContainerMarkers() {
				if !strings.Contains(body, marker) {
					t.Fatalf("common.sh does not look for %s", marker)
				}
				body = strings.ReplaceAll(body, marker, path("markers/"+filepath.Base(marker)))
			}
		}
		write("demos/"+name, body)
	}
	for _, marker := range d.readable {
		write("markers/"+filepath.Base(marker), "")
	}

	uname := map[string]string{"": "Linux", "linux": "Linux", "darwin": "Darwin", "windows": "MINGW64_NT"}[d.goos]
	if uname == "" {
		t.Fatalf("no uname for GOOS %q", d.goos)
	}
	write("bin/uname", "#!/bin/sh\necho "+uname+"\n")
	write("bin/plumb", `#!/bin/sh
echo "$*" >> "$STUB_CALLS"
case "$*" in
  "service show")
    [ -f "$STUB_PROFILE" ] || { echo "$STUB_SHOW" >&2; exit 1; }
    echo "$STUB_PROFILE"
    echo 'executable = "/somewhere/plumb"' ;;
  "service install") : > "$STUB_PROFILE" ;;
  "debug daemons") echo "$STUB_DAEMONS" ;;
  "serve") `+orElse(d.serve, ":")+`; echo "stub: the server says why" >&2; exit 7 ;;
esac
`)
	if d.realPython {
		python, err := exec.LookPath("python3")
		if err != nil {
			t.Skip("python3 not found on PATH")
		}
		write("bin/python3", "#!/bin/sh\nexec '"+python+"' \"$@\"\n")
	} else {
		write("bin/python3", "#!/bin/sh\necho \"DEMO_TMP=$DEMO_TMP\"\n[ -d \"$DEMO_WS\" ] || exit 99\nexit "+orElse(d.driverExit, "0")+"\n")
	}
	if d.profile {
		write("service.toml", "")
	}

	env := d.env
	if env == nil {
		env = map[string]string{"PLUMB_SEPARATE_ENV": "vm"}
	}
	cmd := exec.Command(bash, path("demos/"+script)) //nolint:gosec // a copy of a script from this repo
	cmd.Dir = dir
	cmd.Env = []string{
		"PATH=" + path("bin") + ":/usr/bin:/bin",
		"HOME=" + path("home"),
		"PLUMB_BIN=" + path("bin/plumb"),
		"STUB_CALLS=" + path("calls"),
		"STUB_PROFILE=" + path("service.toml"),
		"STUB_SHOW=" + orElse(d.showSays, noProfile),
		"STUB_DAEMONS=" + orElse(d.daemonSays, noDaemon),
	}
	for k, v := range env {
		cmd.Env = append(cmd.Env, k+"="+v)
	}
	out, err := cmd.CombinedOutput()
	var exit *exec.ExitError
	if err != nil && !errors.As(err, &exit) {
		t.Fatal(err)
	}

	r := demoResult{exit: cmd.ProcessState.ExitCode(), out: string(out)}
	if calls, err := os.ReadFile(path("calls")); err == nil {
		r.calls = strings.Split(strings.TrimSpace(string(calls)), "\n")
	}
	_, err = os.Stat(path("service.toml"))
	r.profile = err == nil
	if m := regexp.MustCompile(`DEMO_TMP=(\S+)`).FindStringSubmatch(r.out); m != nil {
		r.tmp = m[1]
	}
	return r
}

func orElse(s, fallback string) string {
	if s == "" {
		return fallback
	}
	return s
}

// TestDemos_EveryScriptIsCovered keeps demoScripts, and the cleanroom image that
// runs the real thing, from missing a demo added later.
func TestDemos_EveryScriptIsCovered(t *testing.T) {
	found, err := filepath.Glob(filepath.Join("..", "..", "docs", "demos", "*.sh"))
	if err != nil {
		t.Fatal(err)
	}
	image, err := os.ReadFile(filepath.Join("..", "..", "build", "docker", "cleanroom.Dockerfile"))
	if err != nil {
		t.Fatal(err)
	}
	for _, file := range found {
		name := filepath.Base(file)
		if name == "common.sh" {
			continue
		}
		if !slices.Contains(demoScripts, name) {
			t.Errorf("%s is not in demoScripts", name)
		}
		if !strings.Contains(string(image), "bash /opt/demos/"+name) {
			t.Errorf("cleanroom.Dockerfile does not run %s", name)
		}
	}
}

func TestDemos_FollowTheSharedVectors(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("testdata", "vectors.json"))
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Cases []vector `json:"cases"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	if len(doc.Cases) == 0 {
		t.Fatal("no vectors")
	}
	for _, c := range doc.Cases {
		t.Run(c.Name, func(t *testing.T) {
			goos := c.Platform
			if goos == "win32" {
				goos = "windows"
			}
			// Both scripts source the one guard; that each does so is
			// TestDemos_RefuseOnADeveloperMachine's job.
			r := runDemo(t, demoScripts[0], demo{goos: goos, env: c.Env, readable: c.Readable})
			if c.Expect != nil {
				if r.exit != 0 {
					t.Fatalf("exit %d in a separate environment (%s), want 0:\n%s", r.exit, *c.Expect, r.out)
				}
				return
			}
			if r.exit != 2 || len(r.calls) != 0 {
				t.Fatalf("exit %d after plumb calls %q, want a refusal (2) and none:\n%s", r.exit, r.calls, r.out)
			}
		})
	}
}

func TestDemos_RefuseOnADeveloperMachine(t *testing.T) {
	for _, script := range demoScripts {
		t.Run(script, func(t *testing.T) {
			r := runDemo(t, script, demo{goos: "darwin", env: map[string]string{}})
			if r.exit != 2 || len(r.calls) != 0 || r.tmp != "" {
				t.Fatalf("exit %d, plumb calls %q, driver ran: %t; want exit 2 and nothing run:\n%s",
					r.exit, r.calls, r.tmp != "", r.out)
			}
			if !strings.Contains(r.out, "make docker-cleanroom") {
				t.Errorf("the refusal does not say how to run it instead:\n%s", r.out)
			}
		})
	}
}

func TestDemos_LeaveAPlumbInUseAlone(t *testing.T) {
	for name, d := range map[string]demo{
		"a profile":                     {profile: true},
		"a profile that cannot be read": {showSays: "Error: open service.toml: permission denied"},
		"a daemon without a profile":    {daemonSays: "OK — 1 plumb daemon (32), holding the launch authority"},
		"a process table unread":        {daemonSays: "unknown — cannot read the process table"},
	} {
		t.Run(name, func(t *testing.T) {
			for _, script := range demoScripts {
				t.Run(script, func(t *testing.T) {
					r := runDemo(t, script, d)
					if r.exit != 1 || r.changed() || r.tmp != "" {
						t.Fatalf("exit %d, plumb calls %q, driver ran: %t; want exit 1 and only questions asked:\n%s",
							r.exit, r.calls, r.tmp != "", r.out)
					}
					if r.profile != d.profile {
						t.Errorf("a profile is there: %t, before: %t", r.profile, d.profile)
					}
					if !strings.Contains(r.out, "already in use") {
						t.Errorf("the refusal does not say why:\n%s", r.out)
					}
				})
			}
		})
	}
}

func TestDemos_InstallThenCleanUp(t *testing.T) {
	for name, want := range map[string]string{"driver passes": "0", "driver fails": "5"} {
		t.Run(name, func(t *testing.T) {
			for _, script := range demoScripts {
				t.Run(script, func(t *testing.T) {
					r := runDemo(t, script, demo{driverExit: want})
					if got := string(rune('0' + r.exit)); got != want {
						t.Errorf("exit %d, want the driver's own, %s:\n%s", r.exit, want, r.out)
					}
					install := slices.Index(r.calls, "service install")
					if install < 0 || r.calls[len(r.calls)-1] != "stop --force" {
						t.Errorf("plumb calls %q: want `service install`, and `stop --force` last", r.calls)
					}
					if r.profile {
						t.Error("the demo left its service profile behind")
					}
					if r.tmp == "" {
						t.Fatalf("the driver never ran:\n%s", r.out)
					}
					if _, err := os.Stat(r.tmp); !errors.Is(err, os.ErrNotExist) {
						t.Errorf("the demo left %s behind (stat: %v)", r.tmp, err)
					}
				})
			}
		})
	}
}

// TestDemos_ShowTheServersOwnError: a demo whose server gave up used to say only
// that the connection had closed.
func TestDemos_ShowTheServersOwnError(t *testing.T) {
	for name, serve := range map[string]string{
		"at once": ":",
		// Its stdin is closed before it answers, so the next write must fail.
		"between two messages": `read -r _; exec 0<&-; echo '{"jsonrpc":"2.0","id":1,"result":{}}'`,
	} {
		t.Run(name, func(t *testing.T) {
			for _, script := range demoScripts {
				t.Run(script, func(t *testing.T) {
					r := runDemo(t, script, demo{realPython: true, serve: serve})
					if r.exit == 0 {
						t.Fatalf("a demo whose server exited passed:\n%s", r.out)
					}
					for _, want := range []string{"stub: the server says why", "exit status 7"} {
						if !strings.Contains(r.out, want) {
							t.Errorf("output lacks %q:\n%s", want, r.out)
						}
					}
					if strings.Contains(r.out, "Traceback") || strings.Contains(r.out, "Exception ignored") {
						t.Errorf("a Python error hides the server's:\n%s", r.out)
					}
				})
			}
		})
	}
}
