package separateenv

import (
	"cmp"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// The demos in docs/demos start and stop the account's plumb daemon, so
// common.sh carries a copy of this package's rule in bash. These tests hold the
// copy to the shared vectors, and the scripts to what they promise around it:
// a refusal, or a profile or daemon already here, means no plumb command that
// changes anything. A script here finds only stubs and a few file commands on
// its PATH, so it cannot reach a real plumb and the tests may run anywhere. The
// demos themselves run against a real plumb in `make docker-cleanroom`.

var demoScripts = []string{"two-agents-one-file.sh", "daemon-respawn.sh"}

// What the real commands print when the account has neither.
const (
	noProfile = "Error: no plumb service profile"
	noDaemon  = "none — no plumb daemon is running"
)

// plumbStub answers as plumb does, and notes how it was called.
const plumbStub = `#!/bin/sh
echo "$0" > "$STUB_DIR/ran"
echo "$*" >> "$STUB_DIR/calls"
case "$*" in
  "service show")
    [ -f "$STUB_DIR/service.toml" ] || { echo "$STUB_SHOW" >&2; exit 1; }
    echo "WARN plumb: a warning comes first" >&2
    echo "$STUB_DIR/service.toml"
    echo 'HTTPS_PROXY = "http://user:secret@proxy.invalid"' ;;
  "service install") [ -z "$STUB_NO_INSTALL" ] || exit 4; : > "$STUB_DIR/service.toml" ;;
  "debug daemons") echo "$STUB_DAEMONS" ;;
  "serve") eval "$STUB_SERVE"; echo "stub: the server says why" >&2; exit 7 ;;
esac
`

// demo is one run of a demo script against stubs. The zero value of each field
// is the ordinary case: Linux, declared a VM, PLUMB_BIN set, plumb not in use, a
// driver that succeeds.
type demo struct {
	goos       string            // GOOS the stub uname reports
	env        map[string]string // nil: PLUMB_SEPARATE_ENV=vm
	markers    func(path string) error
	readable   []string // container markers that are readable files
	noBin      bool     // PLUMB_BIN is not set
	tools      []string // of "plumb" on PATH, "repo" around the script, and "go"
	goFails    bool     // the build fails
	profile    bool     // a service profile exists already
	showSays   string   // what `service show` prints without a profile
	daemonSays string   // what `debug daemons` prints
	noInstall  bool     // `service install` fails
	realPython bool     // run the real driver, not a stub
	serve      string   // shell the stub `plumb serve` runs before it fails
	driverExit int      // the stub driver's exit status
}

type demoResult struct {
	exit     int
	out      string
	plumb    string   // the last plumb run, relative to the test's directory
	calls    []string // the plumb commands run, in order
	drove    bool     // the driver ran
	profile  bool     // a service profile is there afterwards
	leftover []string // what else the demo left behind
}

// onlyAsked reports whether every plumb command run was a question.
func (r demoResult) onlyAsked() bool {
	return !slices.ContainsFunc(r.calls, func(c string) bool {
		return c != "service show" && c != "debug daemons"
	})
}

// demoDir is the directory one demo runs in, with the stubs it finds.
type demoDir struct {
	t   *testing.T
	dir string
}

func (d demoDir) path(name string) string { return filepath.Join(d.dir, name) }

func (d demoDir) write(name, body string) {
	d.t.Helper()
	if err := os.MkdirAll(filepath.Dir(d.path(name)), 0o700); err != nil {
		d.t.Fatal(err)
	}
	if err := os.WriteFile(d.path(name), []byte(body), 0o700); err != nil { //nolint:gosec // stubs have to be executable
		d.t.Fatal(err)
	}
}

// copyDemo copies the script and what it shares, made to look for the container
// markers below d, not at the root, so the answer does not depend on where this
// test runs.
func (d demoDir) copyDemo(script string) {
	d.t.Helper()
	for _, name := range []string{"common.sh", "demo_agent.py", script} {
		raw, err := os.ReadFile(filepath.Join("..", "..", "docs", "demos", name))
		if err != nil {
			d.t.Fatal(err)
		}
		body := string(raw)
		if name == "common.sh" {
			for _, marker := range ContainerMarkers() {
				if !strings.Contains(body, marker) {
					d.t.Fatalf("common.sh does not look for %s", marker)
				}
				body = strings.ReplaceAll(body, marker, "'"+d.marker(marker)+"'")
			}
		}
		d.write("demos/"+name, body)
	}
}

func (d demoDir) marker(root string) string { return d.path("markers/" + filepath.Base(root)) }

// findTool finds a real command, the system's own first: one earlier on the
// caller's PATH may be a wrapper that runs the next of its name on PATH, which in
// a demo is the wrapper written here, and the two would call each other. An agent's
// shell can hold such an rm. python3 stays the caller's choice: the system's own can
// be an old one, or a shim that does not run.
func findTool(name string) (string, error) {
	if name == "python3" {
		return exec.LookPath(name)
	}
	for _, dir := range []string{"/bin", "/usr/bin"} {
		if found, err := exec.LookPath(filepath.Join(dir, name)); err == nil {
			return found, nil
		}
	}
	return exec.LookPath(name)
}

// tool puts a real command on the script's PATH, and skips without it.
func (d demoDir) tool(name string) {
	d.t.Helper()
	found, err := findTool(name)
	if err != nil {
		d.t.Skipf("%s not found", name)
	}
	if name == "python3" { // which may be a shim that needs the usual PATH
		out, err := exec.Command(found, "-c", "import sys; print(sys.executable)").Output() //nolint:gosec // found on PATH
		if err != nil {
			d.t.Skipf("python3 does not run: %v", err)
		}
		found = strings.TrimSpace(string(out))
	}
	d.write("bin/"+name, "#!/bin/sh\nexec '"+found+"' \"$@\"\n")
}

func (d demoDir) stubs(c demo) {
	d.t.Helper()
	for _, name := range []string{"cat", "chmod", "dirname", "mkdir", "rm"} {
		d.tool(name)
	}
	uname := map[string]string{"": "Linux", "linux": "Linux", "darwin": "Darwin", "windows": "MINGW64_NT"}[c.goos]
	if uname == "" {
		d.t.Fatalf("no uname for GOOS %q", c.goos)
	}
	d.write("bin/uname", "#!/bin/sh\necho "+uname+"\n")
	d.write("bin/mktemp", "#!/bin/sh\nmkdir \"$STUB_DIR/tmp\" && echo \"$STUB_DIR/tmp\"\n")
	d.write("given/plumb", plumbStub)
	if slices.Contains(c.tools, "plumb") {
		d.write("bin/plumb", plumbStub)
	}
	d.write("bin/git", "#!/bin/sh\nexit 128\n")
	if slices.Contains(c.tools, "repo") {
		d.write("bin/git", "#!/bin/sh\necho \"$STUB_DIR/repo\"\n")
		d.write("repo/cmd/plumb/main.go", "")
	}
	if slices.Contains(c.tools, "go") {
		d.write("bin/go", `#!/bin/sh
[ "$1 $2 $4" = "build -o ./cmd/plumb" ] && [ -z "$STUB_GO_FAILS" ] || exit 6
cat "$STUB_DIR/given/plumb" > "$3" && chmod +x "$3"
`)
	}
	if c.realPython {
		d.tool("python3")
	} else {
		d.write("bin/python3", "#!/bin/sh\n: > \"$STUB_DIR/drove\"\n[ -d \"$DEMO_WS\" ] || exit 99\nexit "+strconv.Itoa(c.driverExit)+"\n")
	}
}

func (d demoDir) environ(c demo) []string {
	env := []string{
		"PATH=" + d.path("bin"),
		"HOME=" + d.path("home"),
		"STUB_DIR=" + d.dir,
		"STUB_SHOW=" + cmp.Or(c.showSays, noProfile),
		"STUB_DAEMONS=" + cmp.Or(c.daemonSays, noDaemon),
		"STUB_SERVE=" + c.serve,
	}
	if !c.noBin {
		env = append(env, "PLUMB_BIN="+d.path("given/plumb"))
	}
	if c.noInstall {
		env = append(env, "STUB_NO_INSTALL=1")
	}
	if c.goFails {
		env = append(env, "STUB_GO_FAILS=1")
	}
	if c.env == nil {
		return append(env, "PLUMB_SEPARATE_ENV=vm")
	}
	for k, v := range c.env {
		env = append(env, k+"="+v)
	}
	return env
}

func runDemo(t *testing.T, script string, c demo) demoResult {
	t.Helper()
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("bash not found on PATH")
	}
	// A space, because a checkout's path may hold one and TMPDIR can be in it.
	d := demoDir{t, filepath.Join(t.TempDir(), "a demo")}
	d.copyDemo(script)
	d.stubs(c)
	d.write("markers/.keep", "")
	for _, marker := range c.readable {
		d.write("markers/"+filepath.Base(marker), "")
	}
	if c.markers != nil {
		for _, marker := range ContainerMarkers() {
			if err := c.markers(d.marker(marker)); err != nil {
				t.Fatal(err)
			}
		}
	}
	if c.profile {
		d.write("service.toml", "")
	}

	cmd := exec.Command(bash, d.path("demos/"+script)) //nolint:gosec // a copy of a script from this repo
	cmd.Dir, cmd.Env = d.dir, d.environ(c)
	out, err := cmd.CombinedOutput()
	var exit *exec.ExitError
	if err != nil && !errors.As(err, &exit) {
		t.Fatal(err)
	}
	return d.result(cmd.ProcessState.ExitCode(), string(out))
}

func (d demoDir) result(exit int, out string) demoResult {
	exists := func(name string) bool {
		_, err := os.Stat(d.path(name))
		return err == nil
	}
	r := demoResult{exit: exit, out: out, drove: exists("drove"), profile: exists("service.toml")}
	if ran, err := os.ReadFile(d.path("ran")); err == nil {
		r.plumb = strings.TrimPrefix(strings.TrimSpace(string(ran)), d.dir+"/")
	}
	if calls, err := os.ReadFile(d.path("calls")); err == nil {
		r.calls = strings.Split(strings.TrimSpace(string(calls)), "\n")
	}
	for _, name := range []string{"tmp", "demos/__pycache__"} {
		if exists(name) {
			r.leftover = append(r.leftover, name)
		}
	}
	return r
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
			if c.Env == nil {
				t.Fatal("a vector without env would get this test's default")
			}
			// Both scripts source the one guard; that each does so is
			// TestDemos_RefuseOnADeveloperMachine's job.
			r := runDemo(t, demoScripts[0], demo{goos: goos, env: c.Env, readable: c.Readable})
			if c.Expect != nil {
				if r.exit != 0 || !r.drove {
					t.Fatalf("exit %d, driver ran: %t in a separate environment (%s), want 0 and true:\n%s",
						r.exit, r.drove, *c.Expect, r.out)
				}
				return
			}
			if r.exit != 2 || len(r.calls) != 0 {
				t.Fatalf("exit %d after plumb calls %q, want a refusal (2) and none:\n%s", r.exit, r.calls, r.out)
			}
		})
	}
}

// TestDemos_AMarkerMustBeAReadableFile is TestReadableFile for the bash copy.
func TestDemos_AMarkerMustBeAReadableFile(t *testing.T) {
	for name, create := range map[string]func(string) error{
		"directory":  func(p string) error { return os.Mkdir(p, 0o700) },
		"unreadable": func(p string) error { return os.WriteFile(p, nil, 0) },
	} {
		t.Run(name, func(t *testing.T) {
			if name == "unreadable" && os.Geteuid() == 0 {
				t.Skip("root reads any file")
			}
			r := runDemo(t, demoScripts[0], demo{env: map[string]string{}, markers: create})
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
			if r.exit != 2 || len(r.calls) != 0 || r.drove || len(r.leftover) != 0 {
				t.Fatalf("exit %d, plumb calls %q, driver ran: %t, left %q; want exit 2 and nothing else:\n%s",
					r.exit, r.calls, r.drove, r.leftover, r.out)
			}
			if !strings.Contains(r.out, "make docker-cleanroom") {
				t.Errorf("the refusal does not say how to run it instead:\n%s", r.out)
			}
		})
	}
}

func TestDemos_LeaveAPlumbInUseAlone(t *testing.T) {
	for name, tc := range map[string]struct {
		demo demo
		says string
	}{
		"a profile":                     {demo{profile: true}, "a profile is recorded"},
		"a profile that cannot be read": {demo{showSays: "Error: permission denied"}, "permission denied"},
		"a daemon without a profile":    {demo{daemonSays: "OK — 1 plumb daemon (32)"}, "1 plumb daemon (32)"},
		"a process table unread":        {demo{daemonSays: "unknown — cannot tell"}, "cannot tell"},
	} {
		t.Run(name, func(t *testing.T) {
			for _, script := range demoScripts {
				t.Run(script, func(t *testing.T) {
					r := runDemo(t, script, tc.demo)
					if r.exit != 1 || !r.onlyAsked() || r.drove {
						t.Fatalf("exit %d, plumb calls %q, driver ran: %t; want exit 1 and only questions asked:\n%s",
							r.exit, r.calls, r.drove, r.out)
					}
					if r.profile != tc.demo.profile {
						t.Errorf("a profile is there: %t, before: %t", r.profile, tc.demo.profile)
					}
					if len(r.leftover) != 0 {
						t.Errorf("the demo left %q behind", r.leftover)
					}
					if strings.Contains(r.out, "secret") {
						t.Errorf("the refusal prints what the profile holds:\n%s", r.out)
					}
					for _, want := range []string{"already in use", tc.says} {
						if !strings.Contains(r.out, want) {
							t.Errorf("the refusal lacks %q:\n%s", want, r.out)
						}
					}
				})
			}
		})
	}
}

func TestDemos_FindAPlumb(t *testing.T) {
	for name, tc := range map[string]struct {
		demo demo
		exit int
		want string // the plumb that ran
	}{
		"PLUMB_BIN first":         {demo{tools: []string{"plumb", "repo", "go"}}, 0, "given/plumb"},
		"then the repo":           {demo{noBin: true, tools: []string{"plumb", "repo", "go"}}, 0, "tmp/plumb"},
		"then PATH, without go":   {demo{noBin: true, tools: []string{"plumb", "repo"}}, 0, "bin/plumb"},
		"then PATH, outside repo": {demo{noBin: true, tools: []string{"plumb", "go"}}, 0, "bin/plumb"},
		"a failed build stops it": {demo{noBin: true, goFails: true, tools: []string{"plumb", "repo", "go"}}, 6, ""},
		"none":                    {demo{noBin: true}, 1, ""},
	} {
		t.Run(name, func(t *testing.T) {
			r := runDemo(t, demoScripts[0], tc.demo)
			if r.exit != tc.exit || r.plumb != tc.want || len(r.leftover) != 0 {
				t.Fatalf("exit %d, ran %q, left %q; want exit %d, %q and nothing:\n%s",
					r.exit, r.plumb, r.leftover, tc.exit, tc.want, r.out)
			}
		})
	}
}

// TestDemos_RunBehindAWrappedRm: with an rm on the caller's PATH that runs the
// next one there, every demo test that reached an rm failed.
func TestDemos_RunBehindAWrappedRm(t *testing.T) {
	d := demoDir{t, t.TempDir()}
	d.write("rm", `#!/bin/sh
[ -z "$WRAPPED" ] || { echo "rm: the wrappers call each other" >&2; exit 126; }
export WRAPPED=1
PATH=${PATH#"`+d.dir+`:"}
exec rm "$@"
`)
	t.Setenv("PATH", d.dir+":"+os.Getenv("PATH"))
	r := runDemo(t, demoScripts[0], demo{})
	if r.exit != 0 || len(r.leftover) != 0 {
		t.Fatalf("exit %d, left %q; want 0 and nothing:\n%s", r.exit, r.leftover, r.out)
	}
}

func TestDemos_InstallThenCleanUp(t *testing.T) {
	for name, want := range map[string]int{"driver passes": 0, "driver fails": 5} {
		t.Run(name, func(t *testing.T) {
			for _, script := range demoScripts {
				t.Run(script, func(t *testing.T) {
					r := runDemo(t, script, demo{driverExit: want})
					if r.exit != want || !r.drove {
						t.Errorf("exit %d, driver ran: %t; want the driver's own status, %d:\n%s", r.exit, r.drove, want, r.out)
					}
					if !slices.Contains(r.calls, "service install") || r.calls[len(r.calls)-1] != "stop --force" {
						t.Errorf("plumb calls %q: want `service install`, and `stop --force` last", r.calls)
					}
					if r.profile || len(r.leftover) != 0 {
						t.Errorf("the demo left its profile: %t, and %q", r.profile, r.leftover)
					}
				})
			}
		})
	}
}

func TestDemos_AFailedInstallStopsTheDemo(t *testing.T) {
	for _, script := range demoScripts {
		t.Run(script, func(t *testing.T) {
			r := runDemo(t, script, demo{noInstall: true})
			if r.exit != 4 || r.drove || len(r.leftover) != 0 {
				t.Fatalf("exit %d, driver ran: %t, left %q; want the install's own status, 4, and nothing else:\n%s",
					r.exit, r.drove, r.leftover, r.out)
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
					if len(r.leftover) != 0 {
						t.Errorf("the demo left %q behind", r.leftover)
					}
				})
			}
		})
	}
}
