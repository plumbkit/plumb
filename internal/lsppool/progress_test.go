package lsppool

import (
	"context"
	"encoding/json"
	"io"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/plumbkit/plumb/internal/cache"
	"github.com/plumbkit/plumb/internal/config"
	"github.com/plumbkit/plumb/internal/lsp/jsonrpc"
	"github.com/plumbkit/plumb/internal/lsp/lsptest"
	"github.com/plumbkit/plumb/internal/lsp/protocol"
	"github.com/plumbkit/plumb/internal/testkit"
)

// progressNote is a $/progress notification for a string token.
func progressNote(token, value string) protocol.ProgressParams {
	return protocol.ProgressParams{Token: json.RawMessage(`"` + token + `"`), Value: json.RawMessage(value)}
}

// startThroughOnStart runs the pool's real OnStart hook for e against an
// in-process fake language server and returns the server's end of the connection
// and the initialize params it received. This is the seam the progress tracker is
// wired at, so the tests below drive it rather than the tracker alone.
func startThroughOnStart(t *testing.T, pool *Pool, e *Entry) (server *jsonrpc.Conn, initParams <-chan json.RawMessage) {
	t.Helper()
	toServerR, toServerW := io.Pipe()
	toClientR, toClientW := io.Pipe()
	t.Cleanup(func() {
		_ = toServerW.Close()
		_ = toClientW.Close()
	})
	server = jsonrpc.NewConn(toServerR, toClientW)
	got := make(chan json.RawMessage, 1)
	server.SetRequestHandler(func(_ context.Context, method string, params json.RawMessage) (any, error) {
		if method == protocol.MethodInitialize {
			got <- params
			return map[string]any{"capabilities": map[string]any{}}, nil
		}
		return nil, nil
	})
	client := jsonrpc.NewConn(toClientR, toServerW)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := pool.poolOnStart(e, protocol.FileURI(e.root), config.LSPConfig{})(ctx, client); err != nil {
		t.Fatalf("OnStart: %v", err)
	}
	return server, got
}

func startingEntry(pool *Pool, root string) *Entry {
	e := &Entry{root: root, language: "go", Client: &clientProxy{}, Diagnostics: cache.NewInvalidator(cache.New(time.Minute, 100)), state: poolStarting}
	pool.entries[poolKey{root, "go"}] = e
	return e
}

// The whole path a work-done progress report takes in the daemon, against a fake
// server that behaves as rust-analyzer does: the handshake it receives advertises
// window.workDoneProgress, its window/workDoneProgress/create is answered, and the
// $/progress notifications that follow reach the entry's tracker, so progressFor
// (what the call_hierarchy banner asks) names the work until its end.
func TestPool_OnStartTracksTheServersWorkDoneProgress(t *testing.T) {
	pool := newTestPool()
	const root = "/tmp/plumb-progress-onstart"
	e := startingEntry(pool, root)
	server, initParams := startThroughOnStart(t, pool, e)

	var handshake struct {
		Capabilities struct {
			Window struct {
				WorkDoneProgress bool `json:"workDoneProgress"`
			} `json:"window"`
		} `json:"capabilities"`
	}
	if err := json.Unmarshal(<-initParams, &handshake); err != nil {
		t.Fatal(err)
	}
	if !handshake.Capabilities.Window.WorkDoneProgress {
		t.Fatal("the daemon's handshake does not advertise window.workDoneProgress, so rust-analyzer reports no progress")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := server.Call(ctx, protocol.MethodWorkDoneProgressCreate, map[string]string{"token": "ra/Indexing"}, nil); err != nil {
		t.Fatalf("the daemon did not answer the server's window/workDoneProgress/create: %v", err)
	}
	if got := pool.progressFor(root, "go"); got != nil {
		t.Fatalf("progress before any begin = %q, want none: a create announces a token, it is not work", got)
	}

	if err := server.Notify(ctx, protocol.MethodProgress, progressNote("ra/Indexing", `{"kind":"begin","title":"Indexing"}`)); err != nil {
		t.Fatal(err)
	}
	testkit.Eventually(t, 5*time.Second, "the begin never reached the entry's tracker", func() bool {
		return slices.Equal(pool.progressFor(root, "go"), []string{"Indexing"})
	})

	if err := server.Notify(ctx, protocol.MethodProgress, progressNote("ra/Indexing", `{"kind":"end"}`)); err != nil {
		t.Fatal(err)
	}
	testkit.Eventually(t, 5*time.Second, "the end never cleared the entry's tracker", func() bool {
		return pool.progressFor(root, "go") == nil
	})
}

// A woken or restarted server is a new process: what the old one began and never
// ended must not read as work in progress for the rest of the daemon's life.
func TestPool_OnStartForgetsTheReplacedServersProgress(t *testing.T) {
	pool := newTestPool()
	const root = "/tmp/plumb-progress-restart"
	e := startingEntry(pool, root)
	first, _ := startThroughOnStart(t, pool, e)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := first.Notify(ctx, protocol.MethodProgress, progressNote("old", `{"kind":"begin","title":"Indexing"}`)); err != nil {
		t.Fatal(err)
	}
	testkit.Eventually(t, 5*time.Second, "the first server's begin never arrived", func() bool {
		return pool.progressFor(root, "go") != nil
	})

	startThroughOnStart(t, pool, e) // the wake: a fresh connection to a fresh process
	if got := pool.progressFor(root, "go"); got != nil {
		t.Errorf("progress after the server was replaced = %q, want none: the old process will never end it", got)
	}
}

func TestPool_ProgressFor(t *testing.T) {
	pool := newTestPool()
	if got := pool.progressFor("/nope", "go"); got != nil {
		t.Errorf("progressFor an absent entry = %q, want none", got)
	}
	e := &Entry{root: "/x", language: "go", Client: &clientProxy{}}
	pool.entries[poolKey{"/x", "go"}] = e
	if got := pool.progressFor("/x", "go"); got != nil {
		t.Errorf("progressFor an entry that reported nothing = %q, want none", got)
	}
	e.progress.Handle(protocol.MethodProgress, progressRaw(t, "a", `{"kind":"begin","title":"Roots Scanned"}`))
	if got := pool.progressFor("/x", "go"); !slices.Equal(got, []string{"Roots Scanned"}) {
		t.Errorf("progressFor = %q, want [Roots Scanned]", got)
	}
	if got := pool.progressFor("/x", "rust"); got != nil {
		t.Errorf("progressFor another language of the same root = %q, want none", got)
	}
}

// progressRaw is progressNote as the raw params a notification handler receives.
func progressRaw(t *testing.T, token, value string) json.RawMessage {
	t.Helper()
	raw, err := json.Marshal(progressNote(token, value))
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// CheckInFlight is resolution-only too, and must answer for the server serving the
// file rather than for a neighbour's check.
func TestRoutingProxy_CheckInFlightAnswersForTheServerThatServesTheFile(t *testing.T) {
	rootA, rootB := setupTwoProjects(t)
	pool := newTestPool()
	installEntry(pool, rootA, &lsptest.Client{ID: "A"})
	installEntry(pool, rootB, &lsptest.Client{ID: "B"})
	pool.entries[poolKey{rootA, "go"}].progress.Handle(protocol.MethodProgress,
		progressRaw(t, "rust-analyzer/flycheck/0", `{"kind":"begin","title":"cargo check"}`))

	rp := NewRoutingProxy(pool)
	rp.SetPrimary(rootA, "go", pool.entries[poolKey{rootA, "go"}].Client)

	if !rp.CheckInFlight("") {
		t.Error("CheckInFlight(\"\") = false, want the primary's check")
	}
	if !rp.CheckInFlight("file://" + filepath.Join(rootA, "main.go")) {
		t.Error("CheckInFlight(a file in A) = false, want A's check")
	}
	if rp.CheckInFlight("file://" + filepath.Join(rootB, "main.go")) {
		t.Error("CheckInFlight(a file in B) = true: B is running no check, and A's is not B's")
	}

	pool.entries[poolKey{rootB, "go"}].progress.Handle(protocol.MethodProgress,
		progressRaw(t, "rust-analyzer/flycheck/0", `{"kind":"begin","title":"cargo check"}`))
	if !rp.CheckInFlight("file://" + filepath.Join(rootB, "main.go")) {
		t.Error("CheckInFlight(a file in B) = false after B began its own check")
	}
	pool.entries[poolKey{rootB, "go"}].progress.Handle(protocol.MethodProgress,
		progressRaw(t, "rust-analyzer/flycheck/0", `{"kind":"end"}`))
	if rp.CheckInFlight("file://" + filepath.Join(rootB, "main.go")) {
		t.Error("CheckInFlight(a file in B) = true after B's check ended")
	}
}

// WorkProgress is resolution-only, like WarmupStatus: it answers for the server
// that would serve the file (or the primary for ""), and never for a neighbour.
func TestRoutingProxy_WorkProgressAnswersForTheServerThatServesTheFile(t *testing.T) {
	rootA, rootB := setupTwoProjects(t)
	pool := newTestPool()
	installEntry(pool, rootA, &lsptest.Client{ID: "A"})
	installEntry(pool, rootB, &lsptest.Client{ID: "B"})
	pool.entries[poolKey{rootA, "go"}].progress.Handle(protocol.MethodProgress,
		progressRaw(t, "a", `{"kind":"begin","title":"Indexing"}`))

	rp := NewRoutingProxy(pool)
	rp.SetPrimary(rootA, "go", pool.entries[poolKey{rootA, "go"}].Client)

	if got := rp.WorkProgress(""); !slices.Equal(got, []string{"Indexing"}) {
		t.Errorf("WorkProgress(\"\") = %q, want the primary's [Indexing]", got)
	}
	if got := rp.WorkProgress("file://" + filepath.Join(rootA, "main.go")); !slices.Equal(got, []string{"Indexing"}) {
		t.Errorf("WorkProgress(a file in A) = %q, want [Indexing]", got)
	}
	if got := rp.WorkProgress("file://" + filepath.Join(rootB, "main.go")); got != nil {
		t.Errorf("WorkProgress(a file in B) = %q, want none: B's server reported nothing, and A's work is not B's", got)
	}
}
