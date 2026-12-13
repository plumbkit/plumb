package tools_test

import (
	"context"
	"encoding/json"
	"math/rand/v2"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/plumbkit/plumb/internal/cache"
	"github.com/plumbkit/plumb/internal/lsp"
	"github.com/plumbkit/plumb/internal/lsp/adapters/base"
	"github.com/plumbkit/plumb/internal/lsp/adapters/pyright"
	"github.com/plumbkit/plumb/internal/lsp/jsonrpc"
	"github.com/plumbkit/plumb/internal/lsp/protocol"
	"github.com/plumbkit/plumb/internal/tools"
)

// What a language server does with a document it is sent didOpen and didClose for
// differs per server in the two ways the diagnostics cache has to cope with: whether
// the analysis of an open document carries its version, and what the close is
// answered with. The servers below are the ones plumb meets, each scripted behind a
// real adapter, so the announcements the cache relies on come from the adapter as in
// the daemon, and the tests drive the diagnostics and find_references tools at the
// same file at once — the way two agent calls do.

// closeReaction is how a server answers didClose.
type closeReaction int

const (
	closeNothing     closeReaction = iota // sourcekit-lsp: no answer at all
	closeClears                           // pyright, zls: an empty publish
	closeRepublishes                      // gopls: what it found, unversioned
)

type serverModel struct {
	name      string
	versioned bool // the analysis of an open document carries its version
	staged    bool // a versioned empty list comes ahead of the findings (gopls)
	onClose   closeReaction

	// keepsReport is typescript-language-server: it publishes a document's analysis
	// only if it differs from the empty report it last held for the document, and it
	// holds one for a document it has finished analysing after the document was
	// closed. Opened again, such a document is analysed to the same empty report and
	// publishes nothing at all until it is closed. watch is how the adapter gets
	// round that; the zero value is an adapter that does not.
	keepsReport bool
	watch       base.PublishWatch
}

// quickWatch is the adapter's publish watch, as a scripted server's milliseconds
// need it: the production one waits a second.
var quickWatch = base.PublishWatch{After: 150 * time.Millisecond, Max: 2}

var serverModels = []serverModel{
	{name: "gopls", versioned: true, staged: true, onClose: closeRepublishes},
	{name: "pyright", versioned: true, onClose: closeClears},
	{name: "zls", onClose: closeClears},
	{name: "sourcekit-lsp", onClose: closeNothing},
	{name: "typescript-language-server", keepsReport: true, watch: quickWatch},
}

// client is the real adapter for the model's server, over conn.
func (m serverModel) client(conn jsonrpc.Caller) lsp.Client {
	if m.keepsReport {
		return base.NewLazyAdapter(conn, m.name, func(string) string { return "typescript" }, base.WithPublishWatch(m.watch))
	}
	return pyright.New(conn)
}

// scriptedConn is the connection to a scripted server. What the server publishes
// leaves on one goroutine, in order and a few milliseconds after the notification
// that provoked it, as a real server's reader would deliver it.
type scriptedConn struct {
	model    serverModel
	findings map[string][]protocol.Diagnostic // by URI: what the server finds in the document

	mu      sync.Mutex
	handler func(string, json.RawMessage)
	held    map[string][]protocol.Diagnostic // keepsReport: the last report published, per URI
	out     chan func()
	done    chan struct{}
}

const (
	analysisLag = 3 * time.Millisecond // notification to first publish
	stageGap    = 2 * time.Millisecond // a staged server's first publish to its second
)

func newScriptedConn(t *testing.T, model serverModel, findings map[string][]protocol.Diagnostic) *scriptedConn {
	t.Helper()
	c := &scriptedConn{
		model: model, findings: findings, held: map[string][]protocol.Diagnostic{},
		out: make(chan func(), 1024), done: make(chan struct{}),
	}
	go func() {
		defer close(c.done)
		for send := range c.out {
			send()
		}
	}()
	t.Cleanup(func() {
		close(c.out)
		<-c.done
	})
	return c
}

func (c *scriptedConn) SetNotificationHandler(fn func(string, json.RawMessage)) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.handler = fn
}
func (c *scriptedConn) SetRequestHandler(jsonrpc.RequestHandler)     {}
func (c *scriptedConn) Close() error                                 { return nil }
func (c *scriptedConn) Call(context.Context, string, any, any) error { return nil }
func (c *scriptedConn) publishLater(uri string, diags []protocol.Diagnostic, version *int32, after time.Duration) {
	c.later(after, func() (protocol.PublishDiagnosticsParams, bool) {
		return protocol.PublishDiagnosticsParams{URI: uri, Diagnostics: diags, Version: version}, true
	})
}

// later publishes what decide returns once after has passed, in order with all else the
// server says. decide runs then, not when the publish is scheduled, so what it decides
// is a matter of what the server has done in between.
func (c *scriptedConn) later(after time.Duration, decide func() (protocol.PublishDiagnosticsParams, bool)) {
	c.out <- func() {
		time.Sleep(after)
		p, ok := decide()
		if !ok {
			return
		}
		raw, _ := json.Marshal(p)
		c.mu.Lock()
		fn := c.handler
		c.mu.Unlock()
		fn(protocol.MethodPublishDiagnostics, raw)
	}
}

func (c *scriptedConn) Notify(_ context.Context, method string, params any) error {
	switch p := params.(type) {
	case protocol.DidOpenTextDocumentParams:
		c.opened(p.TextDocument.URI, p.TextDocument.Version)
	case protocol.DidCloseTextDocumentParams:
		c.closed(p.TextDocument.URI)
	}
	return nil
}

func (c *scriptedConn) opened(uri string, version int32) {
	if c.model.keepsReport {
		c.analyseKeepingReport(uri)
		return
	}
	var v *int32
	if c.model.versioned {
		v = &version
	}
	found := c.findings[uri]
	if c.model.staged && len(found) > 0 {
		c.publishLater(uri, nil, v, analysisLag) // the syntax pass: nothing yet
		c.publishLater(uri, found, v, stageGap)
		return
	}
	c.publishLater(uri, found, v, analysisLag)
}

// analyseKeepingReport is the analysis of a document by a server that publishes it only
// when it differs from an empty report already held, which it records whether or not
// the document is still open when the analysis lands.
func (c *scriptedConn) analyseKeepingReport(uri string) {
	c.later(analysisLag, func() (protocol.PublishDiagnosticsParams, bool) {
		found := c.findings[uri]
		c.mu.Lock()
		defer c.mu.Unlock()
		if last, ok := c.held[uri]; ok && len(last) == 0 && len(found) == 0 {
			return protocol.PublishDiagnosticsParams{}, false
		}
		c.held[uri] = found
		return protocol.PublishDiagnosticsParams{URI: uri, Diagnostics: found}, true
	})
}

func (c *scriptedConn) closed(uri string) {
	if c.model.keepsReport {
		// Closing a document it holds a report for answers with an empty one and forgets
		// the report; closing one it has not analysed yet says nothing.
		c.mu.Lock()
		_, held := c.held[uri]
		delete(c.held, uri)
		c.mu.Unlock()
		if held {
			c.publishLater(uri, nil, nil, analysisLag)
		}
		return
	}
	switch c.model.onClose {
	case closeClears:
		c.publishLater(uri, nil, nil, analysisLag)
	case closeRepublishes:
		c.publishLater(uri, c.findings[uri], nil, analysisLag)
	case closeNothing:
	}
}

// serverRig is a scripted server behind a real adapter, with both tools over it.
type serverRig struct {
	inv  *cache.Invalidator
	refs *tools.FindReferences
	diag *tools.Diagnostics
}

func newServerRig(t *testing.T, model serverModel, findings map[string][]protocol.Diagnostic, quiet, ambiguity time.Duration) *serverRig {
	t.Helper()
	inv := newTestInvalidator(t).WithSettling(quiet, ambiguity)
	ad := model.client(newScriptedConn(t, model, findings))
	ad.Subscribe(inv.Handle)
	return &serverRig{
		inv:  inv,
		refs: tools.NewFindReferences(ad, nil, time.Minute, 0),
		diag: tools.NewDiagnosticsWithOpener(inv, ad),
	}
}

// opFindReferences and opDiagnostics are the two calls a test mixes. They report a
// diagnostics answer's text and how long it took.
func (r *serverRig) findReferences(path string) {
	raw, _ := json.Marshal(map[string]any{"uri": path, "line": 0, "character": 4})
	_, _ = r.refs.Execute(context.Background(), raw)
}

func (r *serverRig) diagnostics(path string) (string, time.Duration, error) {
	raw, _ := json.Marshal(map[string]any{"uri": path})
	start := time.Now()
	out, err := r.diag.Execute(context.Background(), raw)
	return out, time.Since(start), err
}

// maxAnswerTime is the longest a diagnostics call may take against a scripted server
// whose analysis lands within milliseconds: far under the 10 s it waits for an
// analysis that never comes, which is what the failure it guards against costs.
const maxAnswerTime = 3 * time.Second

// checkAnswer fails t unless out reports the file as the server finds it: with its
// error when it has one, and clean when it has none.
func checkAnswer(t *testing.T, out string, took time.Duration, err error, wantError bool) {
	t.Helper()
	switch {
	case err != nil:
		t.Errorf("diagnostics: %v", err)
	case took > maxAnswerTime:
		t.Errorf("diagnostics took %v, want an answer in milliseconds: %q", took, out)
	case strings.Contains(out, "timed out"):
		t.Errorf("diagnostics timed out waiting for an analysis the server had given: %q", out)
	case wantError && (!strings.Contains(out, "not assignable") || strings.Contains(out, "No issues")):
		t.Errorf("diagnostics = %q, want the file's error: a file with an error in it was read as clean", out)
	case !wantError && (strings.Contains(out, "not assignable") || !strings.Contains(out, "No issues")):
		t.Errorf("diagnostics = %q, want the clean file reported clean", out)
	}
}

// fileKinds are the two files every server is run over.
var fileKinds = []struct {
	name      string
	wantError bool
}{
	{"a file with a type error", true},
	{"a clean file", false},
}

// serverAnswered is a pause long enough for a scripted server to have published all
// it will for a close: the diagnostics call that follows then meets the server's answer
// to the close already in the cache, not on its way.
const serverAnswered = 30 * time.Millisecond

// TestDiagnostics_StraightAfterFindReferences_EveryServer is the sequence an agent
// produces: find_references, then diagnostics, over and over, with nothing between them
// in the odd rounds and a pause for the server's answer to the close in the even ones.
// Whatever the server answers the close with, and however it versions its analyses, the
// file is reported as it is.
func TestDiagnostics_StraightAfterFindReferences_EveryServer(t *testing.T) {
	for _, model := range serverModels {
		for _, kind := range fileKinds {
			t.Run(model.name+"/"+kind.name, func(t *testing.T) {
				path := pythonFile(t, "m.py")
				findings := map[string][]protocol.Diagnostic{}
				if kind.wantError {
					findings[path] = pythonFindings()
				}
				rig := newServerRig(t, model, findings, 100*time.Millisecond, 400*time.Millisecond)

				for round := 1; round <= 8; round++ {
					rig.findReferences(path)
					if round%2 == 0 {
						time.Sleep(serverAnswered)
					}
					out, took, err := rig.diagnostics(path)
					checkAnswer(t, out, took, err, kind.wantError)
				}
			})
		}
	}
}

// TestDiagnostics_ParallelWithFindReferences_EveryServer runs the two tools at the
// same file from several goroutines at once, in an order drawn from a fixed seed, and
// then again straight away. Callers share one open of the document, so a close is
// sent only when the last lets go; the diagnostics calls that outlive another call's
// close must still be answered, promptly and correctly.
func TestDiagnostics_ParallelWithFindReferences_EveryServer(t *testing.T) {
	for _, model := range serverModels {
		for _, kind := range fileKinds {
			t.Run(model.name+"/"+kind.name, func(t *testing.T) {
				path := pythonFile(t, "m.py")
				findings := map[string][]protocol.Diagnostic{}
				if kind.wantError {
					findings[path] = pythonFindings()
				}
				rig := newServerRig(t, model, findings, 100*time.Millisecond, 400*time.Millisecond)
				rng := rand.New(rand.NewPCG(7, uint64(len(model.name))))

				for round := 1; round <= 10; round++ {
					var wg sync.WaitGroup
					for range 4 {
						diagnose := rng.IntN(2) == 0
						wg.Add(1)
						go func() {
							defer wg.Done()
							if !diagnose {
								rig.findReferences(path)
								return
							}
							out, took, err := rig.diagnostics(path)
							checkAnswer(t, out, took, err, kind.wantError)
						}()
					}
					wg.Wait()
				}
			})
		}
	}
}

// typescriptStall is the sequence that leaves typescript-language-server silent about a
// clean file: find_references opens it, reads, and closes it before the server has
// analysed it, the server finishes the analysis of the closed file and holds its empty
// report, and the file opened again for diagnostics is analysed to the same report and
// published for no more. It reports what diagnostics says, within limit.
func typescriptStall(t *testing.T, model serverModel, limit time.Duration) (string, time.Duration) {
	t.Helper()
	path := pythonFile(t, "clean.ts")
	rig := newServerRig(t, model, nil, 100*time.Millisecond, 400*time.Millisecond)
	raw, err := json.Marshal(map[string]any{"uri": path})
	if err != nil {
		t.Fatal(err)
	}

	rig.findReferences(path)
	time.Sleep(serverAnswered)
	ctx, cancel := context.WithTimeout(context.Background(), limit)
	defer cancel()
	start := time.Now()
	out, _ := rig.diag.Execute(ctx, raw)
	return out, time.Since(start)
}

// TestDiagnostics_ATypescriptServerKeepingItsReportIsSilentAboutAReopenedCleanFile is
// the control for the typescript-language-server model: without the adapter's publish
// watch the diagnostics call gets nothing from the server for as long as it waits, and
// must not read that as the file being clean. The tests that follow the model through
// the tools mean something only because it does this.
func TestDiagnostics_ATypescriptServerKeepingItsReportIsSilentAboutAReopenedCleanFile(t *testing.T) {
	out, took := typescriptStall(t, serverModel{name: "typescript-language-server", keepsReport: true}, 2*time.Second)

	if strings.Contains(out, "No issues") {
		t.Fatalf("diagnostics = %q after %v, want no verdict: the server never analysed the reopened file", out, took)
	}
	if took < time.Second {
		t.Fatalf("diagnostics answered in %v with %q, want it to wait for a report the server does not send", took, out)
	}
}

// TestDiagnostics_AReopenedCleanFileATypescriptServerIsSilentAboutIsAnswered is the same
// sequence with the watch: the file is closed and opened again, the server publishes
// for it, and the call says so in about the time the watch and the server's answer take.
func TestDiagnostics_AReopenedCleanFileATypescriptServerIsSilentAboutIsAnswered(t *testing.T) {
	out, took := typescriptStall(t, serverModels[len(serverModels)-1], 10*time.Second)

	if !strings.Contains(out, "No issues") {
		t.Fatalf("diagnostics = %q after %v, want the clean file reported clean", out, took)
	}
	if took > maxAnswerTime {
		t.Fatalf("diagnostics took %v, want it within %v: the watch waits %v", took, maxAnswerTime, quickWatch.After)
	}
}

// publishVersioned puts a publish carrying a document version on inv, as gopls sends
// the analysis of the version it was just opened at.
func publishVersioned(t *testing.T, inv *cache.Invalidator, uri string, diags []protocol.Diagnostic) {
	t.Helper()
	version := int32(1)
	raw, err := json.Marshal(protocol.PublishDiagnosticsParams{URI: uri, Diagnostics: diags, Version: &version})
	if err != nil {
		t.Fatal(err)
	}
	inv.Handle(protocol.MethodPublishDiagnostics, raw)
}

// TestDiagnostics_ATrackedEmptyReportIsNotBelievedUntilTheServerIsQuiet is gopls's
// first publication, seen by a call that finds the file already tracked: the empty
// list of the syntax pass is in the cache and the type errors are a moment away. The
// call must wait for them rather than say "tracked and clean" for a file with an
// error in it.
func TestDiagnostics_ATrackedEmptyReportIsNotBelievedUntilTheServerIsQuiet(t *testing.T) {
	path := pythonFile(t, "m.py")
	inv := newTestInvalidator(t).WithSettling(300*time.Millisecond, time.Second)
	publishVersioned(t, inv, path, nil) // the syntax pass: nothing yet
	go func() {
		time.Sleep(20 * time.Millisecond)
		publishVersioned(t, inv, path, pythonFindings()) // the type errors
	}()

	out := execDiagnostics(t, tools.NewDiagnostics(inv), map[string]any{"uri": path})

	requireReportsError(t, out)
}

// TestDiagnostics_ATrackedEmptyReportThatSettlesIsClean is the other half: the same
// empty report, with nothing behind it, is the clean verdict once the server has been
// quiet, and it is given as a verdict rather than a verification of the file again.
func TestDiagnostics_ATrackedEmptyReportThatSettlesIsClean(t *testing.T) {
	path := pythonFile(t, "clean.py")
	inv := newTestInvalidator(t).WithSettling(30*time.Millisecond, time.Second)
	publishVersioned(t, inv, path, nil)

	out := execDiagnostics(t, tools.NewDiagnostics(inv), map[string]any{"uri": path})

	if !strings.Contains(out, "No issues found — file is tracked and clean.") {
		t.Fatalf("diagnostics = %q, want the tracked clean verdict", out)
	}
}

// TestDiagnostics_ATrackedEmptyReportClosedWhileSettlingIsVerifiedAfresh covers a
// concurrent close landing while the call waits for an empty report to settle: the
// report is gone, so the call opens the file itself and reports what the server
// finds, at once, and does not wait out its settle bound for a publish nobody asked for.
func TestDiagnostics_ATrackedEmptyReportClosedWhileSettlingIsVerifiedAfresh(t *testing.T) {
	path := pythonFile(t, "m.py")
	srv, inv := newCloseEchoServer(t, clearsOnClose, false, path)
	inv.WithSettling(200*time.Millisecond, time.Second)
	publishVersioned(t, inv, path, nil)
	go func() {
		time.Sleep(20 * time.Millisecond)
		inv.DocumentClosed(path) // another call's last close
	}()

	start := time.Now()
	out := execDiagnostics(t, tools.NewDiagnosticsWithOpener(inv, srv), map[string]any{"uri": path})

	requireReportsError(t, out)
	if took := time.Since(start); took > 3*time.Second {
		t.Fatalf("diagnostics took %v: the call waited for a report a close had dropped", took)
	}
}

// TestDiagnostics_ATrackedEmptyReportThatCannotSettleInTimeIsNotClean is a call that
// runs out of time while an empty report is still being held back: the server may
// yet publish the errors, so what the call has is not a clean verdict, and it must not
// say so merely because the file is still tracked.
func TestDiagnostics_ATrackedEmptyReportThatCannotSettleInTimeIsNotClean(t *testing.T) {
	path := pythonFile(t, "m.py")
	srv, inv := newCloseEchoServer(t, clearsOnClose, false, path)
	inv.WithSettling(time.Minute, time.Minute)
	publishVersioned(t, inv, path, nil)
	raw, err := json.Marshal(map[string]any{"uri": path})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()

	out, _ := tools.NewDiagnosticsWithOpener(inv, srv).Execute(ctx, raw)

	if strings.Contains(out, "No issues") {
		t.Fatalf("diagnostics = %q: an empty report the server had not finished with was given as clean", out)
	}
}
