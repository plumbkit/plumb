package tools_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/plumbkit/plumb/internal/lsp/protocol"
	"github.com/plumbkit/plumb/internal/tools"
)

// lifecycleLSP is a fake language server that records, in order, every document
// open, close and reference request find_references makes. It is the oracle for
// what the tool leaves open on the server: a didOpen with no later didClose for
// the same URI is a document the server keeps serving from its in-memory copy.
//
// Concurrency: guarded by mu; the tool under test is single-goroutine per call.
type lifecycleLSP struct {
	mockLSP

	mu          sync.Mutex
	events      []string
	openErr     error // returned by DidOpen
	closeCtxErr error // ctx.Err() the last DidClose saw
}

func (l *lifecycleLSP) record(event string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.events = append(l.events, event)
}

func (l *lifecycleLSP) snapshot() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.events...)
}

func (l *lifecycleLSP) DidOpen(_ context.Context, p protocol.DidOpenTextDocumentParams) error {
	l.record("didOpen " + p.TextDocument.URI)
	return l.openErr
}

func (l *lifecycleLSP) DidClose(ctx context.Context, p protocol.DidCloseTextDocumentParams) error {
	l.record("didClose " + p.TextDocument.URI)
	l.mu.Lock()
	l.closeCtxErr = ctx.Err()
	l.mu.Unlock()
	return nil
}

func (l *lifecycleLSP) References(ctx context.Context, p protocol.ReferenceParams) ([]protocol.Location, error) {
	l.record("references " + p.TextDocument.URI)
	return l.mockLSP.References(ctx, p)
}

// goFileOnDisk writes a Go source file and returns its path and file:// URI. The
// tool only opens a document it can read, so the lifecycle tests need a real file
// where the other find_references tests get by with a made-up URI.
func goFileOnDisk(t *testing.T, name string) (path, uri string) {
	t.Helper()
	path = filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, []byte("package p\n\nfunc Target() int { return 0 }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return path, protocol.FileURI(path)
}

func runFindReferences(t *testing.T, client *lifecycleLSP, timeout time.Duration, args map[string]any) error {
	t.Helper()
	raw, err := json.Marshal(args)
	if err != nil {
		t.Fatal(err)
	}
	_, err = tools.NewFindReferences(client, nil, time.Minute, timeout).Execute(context.Background(), raw)
	return err
}

// TestFindReferences_ClosesTheDocumentItOpened pins the lifetime of the document
// find_references opens: it is closed again after the request, on every path out,
// and only when this call opened it. A document left open is served from the
// server's overlay, so a later write to the file on disk goes unseen.
func TestFindReferences_ClosesTheDocumentItOpened(t *testing.T) {
	_, uri := goFileOnDisk(t, "target.go")
	located := []protocol.Location{{URI: uri, Range: protocol.Range{Start: protocol.Position{Line: 2, Character: 5}}}}
	byPosition := map[string]any{"uri": uri, "line": 2, "character": 5}
	byName := map[string]any{"uri": uri, "symbol_name": "Target"}

	for _, tc := range []struct {
		name   string
		client *lifecycleLSP
		args   map[string]any
		want   []string
	}{
		{
			name:   "by position",
			client: &lifecycleLSP{mockLSP: mockLSP{locations: located}},
			args:   byPosition,
			want:   []string{"didOpen " + uri, "references " + uri, "didClose " + uri},
		},
		{
			name:   "by symbol name",
			client: &lifecycleLSP{mockLSP: mockLSP{locations: located, docSymbols: symbolWithKeywordRange("Target")}},
			args:   byName,
			want:   []string{"didOpen " + uri, "references " + uri, "didClose " + uri},
		},
		{
			// Several symbols share the name: one open for the whole call, not one per match.
			name: "by symbol name with several matches",
			client: &lifecycleLSP{mockLSP: mockLSP{
				locations:  located,
				docSymbols: append(symbolWithKeywordRange("Target"), symbolWithKeywordRange("Target")...),
			}},
			args: byName,
			want: []string{"didOpen " + uri, "references " + uri, "references " + uri, "didClose " + uri},
		},
		{
			name:   "the request fails",
			client: &lifecycleLSP{mockLSP: mockLSP{err: errors.New("server gone")}},
			args:   byPosition,
			want:   []string{"didOpen " + uri, "references " + uri, "didClose " + uri},
		},
		{
			// Nothing was opened, so there is nothing to close — a close would name a
			// document some other flow may hold open.
			name:   "the didOpen is refused",
			client: &lifecycleLSP{mockLSP: mockLSP{locations: located}, openErr: errors.New("transport closed")},
			args:   byPosition,
			want:   []string{"didOpen " + uri, "references " + uri},
		},
		{
			name:   "no symbol of that name",
			client: &lifecycleLSP{mockLSP: mockLSP{docSymbols: symbolWithKeywordRange("Other")}},
			args:   byName,
			want:   nil,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_ = runFindReferences(t, tc.client, 0, tc.args) // the answer is not under test; the wire is
			if got := tc.client.snapshot(); !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("wire events = %q, want %q", got, tc.want)
			}
		})
	}
}

// eventObserver reports the document events find_references announces into the
// same log as the wire events, so the test can pin their order against them.
type eventObserver struct{ client *lifecycleLSP }

func (o eventObserver) DocumentOpened(uri string) { o.client.record("observer opened " + uri) }
func (o eventObserver) DocumentClosed(uri string) { o.client.record("observer closed " + uri) }

// TestFindReferences_AnnouncesEachOpenAndCloseBeforeSendingIt pins the order the
// diagnostics cache depends on. A server can answer a didClose before the tool's
// next line runs, and the cache has to know the close is coming to tell that
// answer from an analysis — so the observer hears of each open and close first,
// and of a document that was never opened, not at all.
func TestFindReferences_AnnouncesEachOpenAndCloseBeforeSendingIt(t *testing.T) {
	_, uri := goFileOnDisk(t, "target.go")
	missing := protocol.FileURI(filepath.Join(t.TempDir(), "absent.go"))
	byPosition := func(u string) map[string]any { return map[string]any{"uri": u, "line": 2, "character": 5} }

	for _, tc := range []struct {
		name   string
		client *lifecycleLSP
		args   map[string]any
		want   []string
	}{
		{
			name:   "opened and closed",
			client: &lifecycleLSP{},
			args:   byPosition(uri),
			want: []string{
				"observer opened " + uri, "didOpen " + uri, "references " + uri,
				"observer closed " + uri, "didClose " + uri,
			},
		},
		{
			// The didOpen failed, but a transport finishes a write its caller gave up on,
			// so the open may have reached the server. The adapter then closes it itself
			// (the fake here is not one, so no didClose shows), and the cache is told
			// that close is coming so the server's answer to it is not an analysis. The
			// tool sends none of its own: it holds nothing.
			name:   "the didOpen is refused",
			client: &lifecycleLSP{openErr: errors.New("transport closed")},
			args:   byPosition(uri),
			want:   []string{"observer opened " + uri, "didOpen " + uri, "observer closed " + uri, "references " + uri},
		},
		{
			name:   "the file cannot be read",
			client: &lifecycleLSP{},
			args:   byPosition(missing),
			want:   []string{"references " + missing},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw, err := json.Marshal(tc.args)
			if err != nil {
				t.Fatal(err)
			}
			tool := tools.NewFindReferences(tc.client, nil, time.Minute, 0).WithDocumentObserver(eventObserver{tc.client})
			_, _ = tool.Execute(context.Background(), raw) // the answer is not under test; the order is
			if got := tc.client.snapshot(); !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("events = %q, want %q", got, tc.want)
			}
		})
	}
}

// TestFindReferences_DoesNotCloseAFileItCouldNotOpen proves the close is scoped to
// what this call opened: a document that is not on disk is never opened, so no
// didClose goes out for a URI this call has no claim on.
func TestFindReferences_DoesNotCloseAFileItCouldNotOpen(t *testing.T) {
	client := &lifecycleLSP{}
	missing := protocol.FileURI(filepath.Join(t.TempDir(), "absent.go"))
	_ = runFindReferences(t, client, 0, map[string]any{"uri": missing, "line": 0, "character": 0})
	if got := client.snapshot(); !reflect.DeepEqual(got, []string{"references " + missing}) {
		t.Fatalf("wire events = %q, want the references request alone: nothing was opened, so nothing may be closed", got)
	}
}

// TestFindReferences_ClosesAfterTheCallsDeadline covers the call that times out:
// find_references derives a deadline for its requests, and a close sent on that
// context would fail exactly when the request has just run out of time, leaving
// the document open. The close must go out on a context the deadline cannot cancel.
func TestFindReferences_ClosesAfterTheCallsDeadline(t *testing.T) {
	_, uri := goFileOnDisk(t, "target.go")
	client := &lifecycleLSP{mockLSP: mockLSP{block: true}} // References waits for the deadline

	err := runFindReferences(t, client, 20*time.Millisecond, map[string]any{"uri": uri, "line": 2, "character": 5})
	if err == nil {
		t.Fatal("find_references against a server that never answers = nil error, want the timeout")
	}
	want := []string{"didOpen " + uri, "references " + uri, "didClose " + uri}
	if got := client.snapshot(); !reflect.DeepEqual(got, want) {
		t.Fatalf("wire events = %q, want %q", got, want)
	}
	if client.closeCtxErr != nil {
		t.Fatalf("didClose was sent on a context already %v; it must outlive the call's deadline", client.closeCtxErr)
	}
}
