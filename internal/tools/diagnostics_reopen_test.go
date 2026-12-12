package tools_test

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/plumbkit/plumb/internal/cache"
	"github.com/plumbkit/plumb/internal/lsp/protocol"
	"github.com/plumbkit/plumb/internal/tools"
)

// A diagnostics call straight after find_references on the same file reopens a
// document whose close the server has not answered yet. The close's answer (an
// empty publish, for a server that analyses open documents only) and the reopened
// document's analysis then arrive together, in either order, and only one of them
// is an analysis. None of these tests waits for the server between the two calls.

// reopenOrders are the two orders the pair can arrive in, as the delays [analysis,
// answer] after the notifications that provoke them: a few milliseconds apart, so the
// order is the test's and not the scheduler's.
func reopenOrders() map[string][2]time.Duration {
	return map[string][2]time.Duration{
		"the close's answer first": {40 * time.Millisecond, 5 * time.Millisecond},
		"the analysis first":       {5 * time.Millisecond, 40 * time.Millisecond},
	}
}

var errTransportClosed = errors.New("transport closed")

func TestDiagnostics_StraightAfterFindReferences_ServerThatVersionsItsAnalyses(t *testing.T) {
	for name, after := range reopenOrders() {
		t.Run(name, func(t *testing.T) {
			uri := pythonFile(t, "m.py")
			srv, inv := newCloseEchoServer(t, clearsOnClose, false, uri)
			srv.versioned, srv.analysisAfter, srv.answerAfter = true, after[0], after[1]
			t.Cleanup(srv.pending.Wait)

			refs := tools.NewFindReferences(srv, nil, time.Minute, 0).WithDocumentObserver(inv)
			raw, _ := json.Marshal(map[string]any{"uri": uri, "line": 0, "character": 4})
			if _, err := refs.Execute(context.Background(), raw); err != nil {
				t.Fatalf("find_references: %v", err)
			}

			// No wait: the close's answer is still on its way.
			out := execDiagnostics(t, tools.NewDiagnosticsWithOpener(inv, srv), map[string]any{"uri": uri})
			requireReportsError(t, out)
		})
	}
}

func TestDiagnostics_StraightAfterFindReferences_ACleanFileIsBelievedClean(t *testing.T) {
	// The other side of the same rule: a server that versions its analyses publishes
	// an empty one for a clean file, and the version is all that says it is not the
	// answer to the close. Swallowing it would leave the call waiting out its timeout.
	for name, after := range reopenOrders() {
		t.Run(name, func(t *testing.T) {
			uri := pythonFile(t, "clean.py")
			srv, inv := newCloseEchoServer(t, clearsOnClose, false) // no findings
			srv.versioned, srv.analysisAfter, srv.answerAfter = true, after[0], after[1]
			t.Cleanup(srv.pending.Wait)

			refs := tools.NewFindReferences(srv, nil, time.Minute, 0).WithDocumentObserver(inv)
			raw, _ := json.Marshal(map[string]any{"uri": uri, "line": 0, "character": 4})
			if _, err := refs.Execute(context.Background(), raw); err != nil {
				t.Fatalf("find_references: %v", err)
			}

			start := time.Now()
			out := execDiagnostics(t, tools.NewDiagnosticsWithOpener(inv, srv), map[string]any{"uri": uri})
			if !strings.Contains(out, "No issues") {
				t.Fatalf("diagnostics = %q, want the clean file reported clean", out)
			}
			if took := time.Since(start); took > 5*time.Second {
				t.Fatalf("diagnostics took %v: the clean analysis was taken for the close's answer", took)
			}
		})
	}
}

func TestDiagnostics_StraightAfterFindReferences_ServerThatClearsOnCloseWithoutVersions(t *testing.T) {
	// zls and typescript-language-server publish no versions and answer a close at
	// once. Whichever order the answer and the analysis arrive in, the file's error
	// is what the call reports.
	for name, after := range reopenOrders() {
		t.Run(name, func(t *testing.T) {
			uri := pythonFile(t, "m.py")
			srv, inv := newCloseEchoServer(t, clearsOnClose, false, uri)
			srv.analysisAfter, srv.answerAfter = after[0], after[1]
			t.Cleanup(srv.pending.Wait)

			refs := tools.NewFindReferences(srv, nil, time.Minute, 0).WithDocumentObserver(inv)
			raw, _ := json.Marshal(map[string]any{"uri": uri, "line": 0, "character": 4})
			if _, err := refs.Execute(context.Background(), raw); err != nil {
				t.Fatalf("find_references: %v", err)
			}

			requireReportsError(t, execDiagnostics(t, tools.NewDiagnosticsWithOpener(inv, srv), map[string]any{"uri": uri}))
		})
	}
}

// TestDiagnostics_ClearOnClose_DoesNotWaitForTheServer is the existing clear-on-close
// regression with the server's answer still in flight when the next call starts,
// which is how two tool calls in a row meet it: the tests above it wait for the
// answer to land first.
func TestDiagnostics_ClearOnClose_DoesNotWaitForTheServer(t *testing.T) {
	uri := pythonFile(t, "m.py")
	srv, inv := newCloseEchoServer(t, clearsOnClose, true, uri)
	t.Cleanup(srv.pending.Wait)

	requireReportsError(t, execDiagnostics(t, tools.NewDiagnosticsWithOpener(inv, srv), map[string]any{"uri": uri}))
	requireReportsError(t, execDiagnostics(t, tools.NewDiagnosticsWithOpener(inv, srv), map[string]any{"uri": uri}))
}

// TestDiagnostics_Batch_ReportsATrackedFileFromTheSnapshotItStartedWith is the race
// inside a batch. A tracked file is answered from the cache, and the read used to
// happen at the end of the batch, after the slow verification of its sibling: a
// concurrent call closing the tracked file in that time emptied its snapshot, and a
// server that clears closed documents made it read as clean.
func TestDiagnostics_Batch_ReportsATrackedFileFromTheSnapshotItStartedWith(t *testing.T) {
	tracked, untracked := pythonFile(t, "a.py"), pythonFile(t, "b.py")
	srv, inv := newCloseEchoServer(t, clearsOnClose, false, tracked, untracked)
	srv.publish(tracked, pythonFindings(), nil) // the server has already analysed it
	srv.onOpen = func(uri string) {
		if uri == untracked {
			inv.DocumentClosed(tracked) // another call's find_references ends, mid-batch
		}
	}

	out := execDiagnostics(t, tools.NewDiagnosticsWithOpener(inv, srv), map[string]any{"uris": []string{tracked, untracked}})

	if got := strings.Count(out, "not assignable"); got != 2 {
		t.Fatalf("batch = %q, want both files' errors (%d found): the tracked file was read after "+
			"a concurrent close had emptied its snapshot", out, got)
	}
}

// eventLog records, in order, what the diagnostics tool does to a document, on the
// cache's side (the announcements) and the wire's.
type eventLog struct {
	mu     sync.Mutex
	events []string
}

func (l *eventLog) add(e string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.events = append(l.events, e)
}

func (l *eventLog) snapshot() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.events...)
}

// announcingSource is the diagnostics cache with each announcement logged.
type announcingSource struct {
	*cache.Invalidator
	log *eventLog
}

func (s announcingSource) DocumentOpened(uri string) {
	s.log.add("observer opened")
	s.Invalidator.DocumentOpened(uri)
}

func (s announcingSource) DocumentClosed(uri string) {
	s.log.add("observer closed")
	s.Invalidator.DocumentClosed(uri)
}

// loggedServer is a server that analyses a document when it is opened, logging the
// notifications it receives.
type loggedServer struct {
	inv     *cache.Invalidator
	log     *eventLog
	openErr error
}

func (s *loggedServer) DidOpen(_ context.Context, p protocol.DidOpenTextDocumentParams) error {
	s.log.add("didOpen")
	if s.openErr != nil {
		return s.openErr
	}
	raw, _ := json.Marshal(protocol.PublishDiagnosticsParams{URI: p.TextDocument.URI})
	s.inv.Handle(protocol.MethodPublishDiagnostics, raw)
	return nil
}

func (s *loggedServer) DidClose(context.Context, protocol.DidCloseTextDocumentParams) error {
	s.log.add("didClose")
	return nil
}

// TestDiagnostics_AnnouncesEachOpenAndCloseBeforeSendingIt pins, for the diagnostics
// tool's own open-and-wait, the order the cache depends on (the same one
// find_references keeps): it hears of each open and close before the server does.
func TestDiagnostics_AnnouncesEachOpenAndCloseBeforeSendingIt(t *testing.T) {
	for _, tc := range []struct {
		name    string
		openErr error
		want    []string
	}{
		{"opened and closed", nil, []string{"observer opened", "didOpen", "observer closed", "didClose"}},
		// The refused open may still have reached the server, which the adapter closes
		// again; the cache is told so the server's answer to that is not an analysis.
		{"the didOpen is refused", errTransportClosed, []string{"observer opened", "didOpen", "observer closed"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			uri := pythonFile(t, "m.py")
			log := &eventLog{}
			inv := newTestInvalidator(t)
			srv := &loggedServer{inv: inv, log: log, openErr: tc.openErr}

			raw, _ := json.Marshal(map[string]any{"uri": uri})
			_, _ = tools.NewDiagnosticsWithOpener(announcingSource{inv, log}, srv).Execute(context.Background(), raw)

			if got := log.snapshot(); !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("events = %q, want %q", got, tc.want)
			}
		})
	}
}

// emptiedBeforeTheRead is the diagnostics cache as a concurrent close leaves it: the
// call has just found the file tracked when another call's close lands, so the read
// that follows finds the snapshot gone. Reading it as "tracked and clean" is the
// false clean this guards against; the read must be checked against the file still
// being tracked.
type emptiedBeforeTheRead struct{ *cache.Invalidator }

func (s emptiedBeforeTheRead) Diagnostics(uri string) []protocol.Diagnostic {
	s.DocumentClosed(uri)
	return s.Invalidator.Diagnostics(uri)
}

func TestDiagnostics_ASnapshotEmptiedByAConcurrentCloseIsNotAnAnswer(t *testing.T) {
	uri := pythonFile(t, "m.py")
	srv, inv := newCloseEchoServer(t, clearsOnClose, false, uri)
	srv.publish(uri, pythonFindings(), nil) // tracked, with its error

	out := execDiagnostics(t, tools.NewDiagnosticsWithOpener(emptiedBeforeTheRead{inv}, srv), map[string]any{"uri": uri})

	requireReportsError(t, out)
}
