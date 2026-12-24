package cli

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/plumbkit/plumb/internal/config"
	"github.com/plumbkit/plumb/internal/lsp/protocol"
	"github.com/plumbkit/plumb/internal/lsppool"
	"github.com/plumbkit/plumb/internal/testkit"
	"github.com/plumbkit/plumb/internal/tools"
	"github.com/plumbkit/plumb/internal/xcodebsp"
)

// TestConnSession_CloseReturnsBorrowedLeases: ending a connection returns the
// leases its routing proxy borrowed, so the pool may reap the routed server.
func TestConnSession_CloseReturnsBorrowedLeases(t *testing.T) {
	pool, _ := sleepingPool(t)
	store, ss := newOriginStore(t)
	s := newConnSession(context.Background(), pool, nil, store, nil, ss, newSharedBudgets())
	root := testkit.MarkedRoot(t, "go.mod")
	ctx, cancel := context.WithCancel(context.Background())
	cancel() // the server never answers: start it, do not wait for it
	_, _ = s.sessionProxy.Definition(ctx, protocol.DefinitionParams{
		TextDocument: protocol.TextDocumentIdentifier{URI: protocol.FileURI(filepath.Join(root, "main.go"))},
	})
	if got := leasesOn(pool, root, "go"); got != 1 {
		t.Fatalf("leases = %d after a routed call, want 1", got)
	}
	s.close()
	if got := leasesOn(pool, root, "go"); got != 0 {
		t.Fatalf("leases = %d after the connection closed, want 0", got)
	}
}

func TestParseActiveLSP_AcceptsBothReplies(t *testing.T) {
	v1 := "go\t/r\tactive\t42\t1024\t5\tdiag=pull"
	v2 := v1 + "\t2\t1\t0"
	for _, line := range []string{v1, v2} {
		if got := parseActiveLSP(line); len(got) != 1 || !strings.Contains(got[0].detail, "/r") {
			t.Errorf("parseActiveLSP(%q) = %+v", line, got)
		}
	}
}

func TestDaemonInfo_ShowsThePoolRow(t *testing.T) {
	out, err := tools.NewDaemonInfo("s", "n", "v", time.Now()).WithLSPPool(func() string { return "3 active" }).
		Execute(context.Background(), nil)
	if err != nil || !strings.Contains(out, "lsp pool:       3 active") {
		t.Fatalf("daemon_info = %q, %v", out, err)
	}
}

// TestDaemonInfo_RegisteredToolShowsThePoolRow goes through registerAllTools,
// where the pool row is wired.
func TestDaemonInfo_RegisteredToolShowsThePoolRow(t *testing.T) {
	_, srv := buildTestConnSession(t)
	tool, ok := srv.Lookup("daemon_info")
	if !ok {
		t.Fatal("daemon_info is not registered")
	}
	out, err := tool.Execute(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "lsp pool:") {
		t.Fatalf("the registered daemon_info has no pool row:\n%s", out)
	}
}

// TestInvalidatePoolLanguages_ReconfiguresTheProject: a project-config reload
// restarts that root's servers whose effective config it changed.
func TestInvalidatePoolLanguages_ReconfiguresTheProject(t *testing.T) {
	p, _ := sleepingPool(t)
	root := testkit.MarkedRoot(t, "go.mod")
	acquireSleeping(t, p, root)
	testkit.WriteProjectConfig(t, root, "[lsp.go]\ndiagnostics = \"pull\"\n")
	s := &connSession{pool: p}
	s.invalidatePoolLanguages(root)
	waitServerConfig(t, p, root, func(c config.LSPConfig) bool { return c.Diagnostics == "pull" })
}

// TestRenderLSPStatus_ReadsBothReplies: the table shows the lease and cap columns
// of a current daemon, and still renders the shorter rows of an older one.
func TestRenderLSPStatus_ReadsBothReplies(t *testing.T) {
	const v1 = "java\t/a\tactive\t42\t1024\t5\tdiag=pull"
	if out := renderLSPStatus(v1 + "\t2\t1\t1\t-1"); !strings.Contains(out, "REFS") || !strings.Contains(out, "yes") {
		t.Fatalf("rendered table lacks the new columns:\n%s", out)
	}
	if old := renderLSPStatus(v1); !strings.Contains(old, "/a") {
		t.Fatalf("a seven-field line from an older daemon is no longer rendered:\n%s", old)
	}
}

// recordingXcodeRunner answers the two commands that set up a build server.
type recordingXcodeRunner struct {
	root  string
	mu    sync.Mutex
	calls [][]string
}

func (r *recordingXcodeRunner) Run(_ context.Context, _ string, argv []string, _ time.Duration) (xcodebsp.ExecResult, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls = append(r.calls, slices.Clone(argv))
	switch argv[0] {
	case "xcodebuild":
		return xcodebsp.ExecResult{Stdout: `{"project":{"schemes":["App"]}}`}, nil
	case "xcode-build-server":
		body := `{"name":"xcode build server","argv":["xcode-build-server"],"languages":["swift"]}`
		return xcodebsp.ExecResult{}, os.WriteFile(filepath.Join(r.root, "buildServer.json"), []byte(body), 0o644)
	}
	return xcodebsp.ExecResult{}, nil
}

func (r *recordingXcodeRunner) snapshot() [][]string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.calls)
}

func waitXcodeState(t *testing.T, pool *lsppool.Pool, root string, want xcodebsp.State) {
	t.Helper()
	testkit.Eventually(t, 3*time.Second, "Xcode state never became "+string(want), func() bool {
		return pool.XcodeStatus(root).State == want
	})
}

func TestConnXcodeConfigAppliesOnNextSession(t *testing.T) {
	root := t.TempDir()
	testkit.Mkdir(t, filepath.Join(root, "App.xcodeproj"))
	runner := &recordingXcodeRunner{root: root}
	pool := lsppool.NewFake(lsppool.FakeOptions{XcodeRunner: runner})

	current := &connSession{pool: pool}
	current.startXcodeForWorkspace(root, config.XcodeConfig{}, true)
	waitXcodeState(t, pool, root, xcodebsp.StateDisabled)
	current.startXcodeForWorkspace(root, config.XcodeConfig{
		AutoBuildServer: true, Timeout: config.Duration{Duration: time.Second},
	}, true)
	time.Sleep(20 * time.Millisecond)
	if got := pool.XcodeStatus(root).State; got != xcodebsp.StateDisabled {
		t.Fatalf("hot reload changed Xcode state to %q; setting is next-session", got)
	}
	if calls := runner.snapshot(); len(calls) != 0 {
		t.Fatalf("hot reload executed Xcode commands: %#v", calls)
	}

	next := &connSession{pool: pool}
	next.startXcodeForWorkspace(root, config.XcodeConfig{
		AutoBuildServer: true, Timeout: config.Duration{Duration: time.Second},
	}, true)
	waitXcodeState(t, pool, root, xcodebsp.StateWarming)
	if calls := runner.snapshot(); len(calls) != 2 {
		t.Fatalf("next session runner calls = %#v, want list + config", calls)
	}
}
