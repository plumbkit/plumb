package tools_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/plumbkit/plumb/internal/cache"
	"github.com/plumbkit/plumb/internal/lsp/protocol"
	"github.com/plumbkit/plumb/internal/tools"
)

// closeBehaviour is what a fake server does with the publishDiagnostics channel
// when a document is closed under it.
type closeBehaviour int

const (
	// clearsOnClose is pyright's default: it analyses open documents only, so
	// closing one is answered with an empty publish.
	clearsOnClose closeBehaviour = iota
	// republishesOnClose is gopls: it analyses closed files too, so a close is
	// answered with the same findings.
	republishesOnClose
)

// closeEchoServer is a fake language server that publishes a document's
// findings when it is opened and answers its close according to behaviour. The
// answer can go out before DidClose returns (inline) or after it (async), which
// is the order a real server's reader goroutine produces: the diagnostics tool
// reads the cache right after its close, so both orders must come out the same.
//
// It embeds mockLSP for the requests find_references makes.
//
// Concurrency: guarded by mu; async publishes are tracked by pending.
type closeEchoServer struct {
	mockLSP

	inv       *cache.Invalidator
	findings  map[string][]protocol.Diagnostic // by URI: what the server says of the open document
	behaviour closeBehaviour
	async     bool

	// versioned makes the analysis of an open document carry its version, as pyright's
	// does, while the answer to a close never does.
	versioned bool
	// analysisAfter and answerAfter, when set, put the open's analysis and the close's
	// answer on the wire that long after the notification (answerAfter taking the place
	// of async), so a test can order the two against each other.
	analysisAfter, answerAfter time.Duration

	// onOpen, when set, runs as each didOpen arrives: another call acting on the
	// server while this one is in the middle of its open.
	onOpen func(uri string)

	mu      sync.Mutex
	opens   int
	pending sync.WaitGroup
}

func (s *closeEchoServer) publish(uri string, diags []protocol.Diagnostic, version *int32) {
	raw, _ := json.Marshal(protocol.PublishDiagnosticsParams{URI: uri, Diagnostics: diags, Version: version})
	s.inv.Handle(protocol.MethodPublishDiagnostics, raw)
}

// send puts a publish on the wire: at once, or after a delay, from the goroutine a
// real server's reader would run on.
func (s *closeEchoServer) send(uri string, diags []protocol.Diagnostic, version *int32, after time.Duration) {
	if after == 0 {
		s.publish(uri, diags, version)
		return
	}
	s.pending.Add(1)
	go func() {
		defer s.pending.Done()
		time.Sleep(after)
		s.publish(uri, diags, version)
	}()
}

// DidOpen and DidClose announce each notification to the cache before acting on it,
// as base.Adapter does for every didOpen and didClose it sends.
func (s *closeEchoServer) DidOpen(_ context.Context, p protocol.DidOpenTextDocumentParams) error {
	s.mu.Lock()
	s.opens++
	s.mu.Unlock()
	s.inv.DocumentOpened(p.TextDocument.URI)
	if s.onOpen != nil {
		s.onOpen(p.TextDocument.URI)
	}
	var version *int32
	if s.versioned {
		v := p.TextDocument.Version
		version = &v
	}
	s.send(p.TextDocument.URI, s.findings[p.TextDocument.URI], version, s.analysisAfter)
	return nil
}

func (s *closeEchoServer) DidClose(_ context.Context, p protocol.DidCloseTextDocumentParams) error {
	uri := p.TextDocument.URI
	s.inv.DocumentClosed(uri)
	var answer []protocol.Diagnostic
	if s.behaviour == republishesOnClose {
		answer = s.findings[uri]
	}
	after := s.answerAfter
	if after == 0 && s.async {
		after = 5 * time.Millisecond
	}
	s.send(uri, answer, nil, after)
	return nil
}

func (s *closeEchoServer) openCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.opens
}

const pythonError = "Type \"Literal['oops']\" is not assignable to return type \"int\""

// pythonFile writes a Python file with an error in it and returns its URI. The
// content is irrelevant to the fake server, which reports what it is scripted to.
func pythonFile(t *testing.T, name string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, []byte("def f() -> int:\n    return \"oops\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return protocol.FileURI(path)
}

func pythonFindings() []protocol.Diagnostic {
	return []protocol.Diagnostic{{
		Range:    protocol.Range{Start: protocol.Position{Line: 1, Character: 11}},
		Severity: protocol.SevError,
		Message:  pythonError,
	}}
}

func newCloseEchoServer(t *testing.T, behaviour closeBehaviour, async bool, uris ...string) (*closeEchoServer, *cache.Invalidator) {
	t.Helper()
	inv := newTestInvalidator(t)
	srv := &closeEchoServer{inv: inv, findings: map[string][]protocol.Diagnostic{}, behaviour: behaviour, async: async}
	for _, uri := range uris {
		srv.findings[uri] = pythonFindings()
	}
	return srv, inv
}

func echoOrders() map[string]bool {
	return map[string]bool{"answered inline": false, "answered after the close returns": true}
}

// diagnosticsFor runs the diagnostics tool over uris once the server's answer to
// any earlier close has landed, as a later tool call would find it.
func diagnosticsFor(t *testing.T, srv *closeEchoServer, inv *cache.Invalidator, uris ...string) string {
	t.Helper()
	srv.pending.Wait()
	args := map[string]any{"uri": uris[0]}
	if len(uris) > 1 {
		args = map[string]any{"uris": uris}
	}
	return execDiagnostics(t, tools.NewDiagnosticsWithOpener(inv, srv), args)
}

func requireReportsError(t *testing.T, out string) {
	t.Helper()
	if !strings.Contains(out, "not assignable") || strings.Contains(out, "No issues") {
		t.Fatalf("diagnostics = %q, want the file's error: a server that clears a document on close "+
			"must not leave the file looking analysed and clean", out)
	}
}

// TestDiagnostics_AfterFindReferences_ServerThatClearsOnClose is the regression
// for the false clean: find_references opens and closes the document, the server
// answers the close with an empty publish, and the next diagnostics call used to
// read that as "tracked and clean" for a file with an error in it.
func TestDiagnostics_AfterFindReferences_ServerThatClearsOnClose(t *testing.T) {
	for name, async := range echoOrders() {
		t.Run(name, func(t *testing.T) {
			uri := pythonFile(t, "m.py")
			srv, inv := newCloseEchoServer(t, clearsOnClose, async, uri)

			refs := tools.NewFindReferences(srv, nil, time.Minute, 0)
			raw, _ := json.Marshal(map[string]any{"uri": uri, "line": 0, "character": 4})
			if _, err := refs.Execute(context.Background(), raw); err != nil {
				t.Fatalf("find_references: %v", err)
			}

			requireReportsError(t, diagnosticsFor(t, srv, inv, uri))
		})
	}
}

// TestDiagnostics_OpenAndWait_ServerThatClearsOnClose covers the other flow that
// opens and closes a document: the diagnostics tool's own verification. The call
// that verifies must report what it found, and so must the one after it.
func TestDiagnostics_OpenAndWait_ServerThatClearsOnClose(t *testing.T) {
	for name, async := range echoOrders() {
		t.Run(name, func(t *testing.T) {
			uri := pythonFile(t, "m.py")
			srv, inv := newCloseEchoServer(t, clearsOnClose, async, uri)

			requireReportsError(t, diagnosticsFor(t, srv, inv, uri)) // verifies, then closes
			requireReportsError(t, diagnosticsFor(t, srv, inv, uri)) // used to read the close's clearing
		})
	}
}

// TestDiagnostics_Batch_OpenAndWait_ServerThatClearsOnClose is the batch form: a
// file the batch verifies is reported from what the verification found, not from a
// cache the close has just emptied.
func TestDiagnostics_Batch_OpenAndWait_ServerThatClearsOnClose(t *testing.T) {
	for name, async := range echoOrders() {
		t.Run(name, func(t *testing.T) {
			a, b := pythonFile(t, "a.py"), pythonFile(t, "b.py")
			srv, inv := newCloseEchoServer(t, clearsOnClose, async, a, b)

			out := diagnosticsFor(t, srv, inv, a, b)
			if strings.Count(out, "not assignable") != 2 {
				t.Fatalf("diagnostics over two files = %q, want both errors", out)
			}
			// And again: nothing the batch verified may have been left looking clean.
			out = diagnosticsFor(t, srv, inv, a, b)
			if strings.Count(out, "not assignable") != 2 {
				t.Fatalf("second diagnostics over two files = %q, want both errors", out)
			}
		})
	}
}

// TestDiagnostics_ServerThatRepublishesOnClose_KeepsItsAnswer pins what the fix
// leaves alone: gopls answers a close with the document's real findings, which
// are recorded as before, so a file with errors is served from the cache and
// verified once.
func TestDiagnostics_ServerThatRepublishesOnClose_KeepsItsAnswer(t *testing.T) {
	for name, async := range echoOrders() {
		t.Run(name, func(t *testing.T) {
			uri := pythonFile(t, "m.py")
			srv, inv := newCloseEchoServer(t, republishesOnClose, async, uri)

			requireReportsError(t, diagnosticsFor(t, srv, inv, uri))
			requireReportsError(t, diagnosticsFor(t, srv, inv, uri))
			if got := srv.openCount(); got != 1 {
				t.Fatalf("document opened %d times over two calls, want 1: the republished findings are "+
					"a real answer and the second call is served from the cache", got)
			}
		})
	}
}

// TestDiagnostics_ServerThatRepublishesNothingOnClose_IsVerifiedAgain is the
// other side of the same rule: an empty publish straight after a close is not a
// verdict even from a server whose files really are clean, so the next call
// verifies again — it costs one open and never a false answer.
func TestDiagnostics_ServerThatRepublishesNothingOnClose_IsVerifiedAgain(t *testing.T) {
	uri := pythonFile(t, "clean.py")
	srv, inv := newCloseEchoServer(t, republishesOnClose, false) // no findings: the file is clean

	first := diagnosticsFor(t, srv, inv, uri)
	second := diagnosticsFor(t, srv, inv, uri)

	if strings.Contains(first, "not assignable") || strings.Contains(second, "not assignable") {
		t.Fatalf("a clean file was reported with an error: %q / %q", first, second)
	}
	if got := srv.openCount(); got != 2 {
		t.Fatalf("document opened %d times over two calls, want 2: the empty publish that answered the "+
			"close is not evidence the file is clean", got)
	}
}
