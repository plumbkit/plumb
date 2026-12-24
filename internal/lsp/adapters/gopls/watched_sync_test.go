package gopls_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/plumbkit/plumb/internal/lsp/adapters/gopls"
	"github.com/plumbkit/plumb/internal/lsp/jsonrpc"
	"github.com/plumbkit/plumb/internal/lsp/protocol"
)

// hookCaller wraps the recording mock the way the real connection behaves where
// it matters here: a notification sent on a cancelled context reaches the server all
// the same, though its sender is told of the cancellation. It can also fail chosen notifications and run a hook after one has been recorded.
type hookCaller struct {
	*jsonrpc.MockCaller
	failNotify map[string]error
	before     func(method string)
	after      func(method string)
}

func (h *hookCaller) Notify(ctx context.Context, method string, params any) error {
	if err := h.failNotify[method]; err != nil {
		return err
	}
	if h.before != nil {
		h.before(method)
	}
	err := h.MockCaller.Notify(ctx, method, params)
	if h.after != nil {
		h.after(method)
	}
	if err == nil {
		err = ctx.Err()
	}
	return err
}

// newWatchedAdapter returns an adapter over a fake gopls that answers every
// textDocument/diagnostic with an empty full report.
func newWatchedAdapter(t *testing.T) (*gopls.Adapter, *hookCaller) {
	t.Helper()
	mock := jsonrpc.NewMockCaller()
	mock.HandleOK(protocol.MethodDiagnostic, protocol.DocumentDiagnosticReport{Kind: protocol.DiagnosticReportFull})
	mock.HandleErr(protocol.MethodPlumbBarrier, &jsonrpc.MethodNotFoundError{Method: protocol.MethodPlumbBarrier})
	h := &hookCaller{MockCaller: mock, failNotify: map[string]error{}}
	return gopls.New(h), h
}

// goFile writes a Go source file and returns its path and URI.
func goFile(t *testing.T, name, src string) (path, uri string) {
	t.Helper()
	path = filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	return path, protocol.FileURI(path)
}

func watchedChange(uri string) protocol.DidChangeWatchedFilesParams {
	return protocol.DidChangeWatchedFilesParams{
		Changes: []protocol.FileEvent{{URI: uri, Type: protocol.FileChanged}},
	}
}

func pull(t *testing.T, ad *gopls.Adapter, uri string) error {
	t.Helper()
	return pullCtx(context.Background(), t, ad, uri)
}

func pullCtx(ctx context.Context, t *testing.T, ad *gopls.Adapter, uri string) error {
	t.Helper()
	_, err := ad.Diagnostic(ctx, protocol.DocumentDiagnosticParams{
		TextDocument: protocol.TextDocumentIdentifier{URI: uri},
	})
	return err
}

// methods lists the recorded wire methods in order, ignoring the initialisation
// traffic a test did not send.
func methods(mock *jsonrpc.MockCaller) []string {
	calls := mock.Calls()
	out := make([]string, 0, len(calls))
	for _, c := range calls {
		out = append(out, c.Method)
	}
	return out
}

func assertMethods(t *testing.T, mock *jsonrpc.MockCaller, want ...string) {
	t.Helper()
	got := methods(mock)
	if len(got) != len(want) {
		t.Fatalf("wire methods = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("wire methods = %v, want %v", got, want)
		}
	}
}

const (
	mDWF   = protocol.MethodDidChangeWatchedFiles
	mOpen  = protocol.MethodDidOpen
	mClose = protocol.MethodDidClose
	mPull  = protocol.MethodDiagnostic

	mBarrier = protocol.MethodPlumbBarrier
)

// gopls says nothing more about a document whose findings stay the same, so it is made to
// look at each one that is pulled: once before its first pull, and once after any change,
// that of another file included. Between those a pull is the only message.
func TestDiagnostic_EachDocumentIsLookedAtOncePerChange(t *testing.T) {
	ad, h := newWatchedAdapter(t)
	_, a := goFile(t, "a.go", "package a\n")
	_, b := goFile(t, "b.go", "package b\n")
	pulls := func(uris ...string) {
		t.Helper()
		for _, uri := range uris {
			if err := pull(t, ad, uri); err != nil {
				t.Fatalf("pull: %v", err)
			}
		}
	}
	flushed := []string{mOpen, mBarrier, mClose, mPull}
	pulls(a, a, b, b)
	want := slices.Concat(flushed, []string{mPull}, flushed, []string{mPull})
	assertMethods(t, h.MockCaller, want...)

	if err := ad.DidChangeWatchedFiles(context.Background(), watchedChange(b)); err != nil {
		t.Fatal(err)
	}
	pulls(a, b, a, b)
	want = slices.Concat(want, []string{mDWF}, flushed, flushed, []string{mPull, mPull})
	assertMethods(t, h.MockCaller, want...)
}

// gopls v0.25 applies didChangeWatchedFiles from a debounce timer, so a pull
// straight after one reads the snapshot without the write. An editor operation
// drains that queue first: the pull must be preceded by a didOpen of the file's
// current content and a didClose, in that order.
func TestDiagnostic_FlushesOutstandingChangesBeforePull(t *testing.T) {
	ad, h := newWatchedAdapter(t)
	const src = "package a\n\nfunc F() int { return 1 }\n"
	_, uri := goFile(t, "a.go", src)

	if err := ad.DidChangeWatchedFiles(context.Background(), watchedChange(uri)); err != nil {
		t.Fatalf("DidChangeWatchedFiles: %v", err)
	}
	if err := pull(t, ad, uri); err != nil {
		t.Fatalf("pull: %v", err)
	}
	assertMethods(t, h.MockCaller, mDWF, mOpen, mBarrier, mClose, mPull)

	calls := h.Calls()
	var open protocol.DidOpenTextDocumentParams
	if err := json.Unmarshal(calls[1].Params, &open); err != nil {
		t.Fatal(err)
	}
	if open.TextDocument.URI != uri || open.TextDocument.Text != src || open.TextDocument.LanguageID != "go" {
		t.Errorf("didOpen = %+v, want the file's uri, current content and languageId go", open.TextDocument)
	}
	if open.TextDocument.Version != 0 {
		t.Errorf("didOpen version = %d, want that of a file on disk: gopls keeps its findings by version", open.TextDocument.Version)
	}
	var closed protocol.DidCloseTextDocumentParams
	if err := json.Unmarshal(calls[3].Params, &closed); err != nil {
		t.Fatal(err)
	}
	if closed.TextDocument.URI != uri {
		t.Errorf("didClose uri = %q, want %q", closed.TextDocument.URI, uri)
	}
}

// One flush covers every notification sent before it; a later notification
// needs its own.
func TestDiagnostic_FlushesOncePerBatch(t *testing.T) {
	ad, h := newWatchedAdapter(t)
	_, uri := goFile(t, "a.go", "package a\n")
	ctx := context.Background()

	for range 3 { // a burst of writes
		if err := ad.DidChangeWatchedFiles(ctx, watchedChange(uri)); err != nil {
			t.Fatal(err)
		}
	}
	for range 2 {
		if err := pull(t, ad, uri); err != nil {
			t.Fatal(err)
		}
	}
	assertMethods(t, h.MockCaller, mDWF, mDWF, mDWF, mOpen, mBarrier, mClose, mPull, mPull)

	if err := ad.DidChangeWatchedFiles(ctx, watchedChange(uri)); err != nil {
		t.Fatal(err)
	}
	if err := pull(t, ad, uri); err != nil {
		t.Fatal(err)
	}
	assertMethods(t, h.MockCaller, mDWF, mDWF, mDWF, mOpen, mBarrier, mClose, mPull, mPull, mDWF, mOpen, mBarrier, mClose, mPull)
}

// A notification that never reached gopls leaves nothing for it to apply, so a
// failed send must not cost the next pull a flush.
func TestDiagnostic_FailedNotificationIsNotOutstanding(t *testing.T) {
	ad, h := newWatchedAdapter(t)
	_, uri := goFile(t, "a.go", "package a\n")
	if err := pull(t, ad, uri); err != nil {
		t.Fatal(err)
	}
	h.failNotify[mDWF] = errors.New("pipe closed")

	if err := ad.DidChangeWatchedFiles(context.Background(), watchedChange(uri)); err == nil {
		t.Fatal("expected the failed notification to surface")
	}
	if err := pull(t, ad, uri); err != nil {
		t.Fatalf("pull: %v", err)
	}
	assertMethods(t, h.MockCaller, mOpen, mBarrier, mClose, mPull, mPull)
}

// An empty change list is not a notification and must not be recorded as one.
func TestDiagnostic_EmptyNotificationIsNotOutstanding(t *testing.T) {
	ad, h := newWatchedAdapter(t)
	_, uri := goFile(t, "a.go", "package a\n")
	if err := pull(t, ad, uri); err != nil {
		t.Fatal(err)
	}

	if err := ad.DidChangeWatchedFiles(context.Background(), protocol.DidChangeWatchedFilesParams{}); err != nil {
		t.Fatal(err)
	}
	if err := pull(t, ad, uri); err != nil {
		t.Fatal(err)
	}
	assertMethods(t, h.MockCaller, mOpen, mBarrier, mClose, mPull, mPull)
}

// A permanent "no package metadata" refusal (a file the build excludes) is passed
// straight back after one pull: no retry, no waiting. The flush it needed still
// happened once, and does not repeat on the next pull.
func TestDiagnostic_PermanentRefusalIsNotRetried(t *testing.T) {
	ad, h := newWatchedAdapter(t)
	_, uri := goFile(t, "x_windows.go", "package a\n")
	refusal := errors.New("no package metadata for file " + uri)
	h.HandleErr(mPull, refusal)
	ctx := context.Background()

	if err := ad.DidChangeWatchedFiles(ctx, watchedChange(uri)); err != nil {
		t.Fatal(err)
	}
	started := time.Now()
	err := pull(t, ad, uri)
	if err == nil || !strings.Contains(err.Error(), "no package metadata for file") {
		t.Fatalf("pull error = %v, want the refusal", err)
	}
	if elapsed := time.Since(started); elapsed > time.Second {
		t.Errorf("a permanent refusal took %v; the pull must not wait", elapsed)
	}
	assertMethods(t, h.MockCaller, mDWF, mOpen, mBarrier, mClose, mPull)

	if err := pull(t, ad, uri); err == nil {
		t.Fatal("second pull: expected the refusal again")
	}
	assertMethods(t, h.MockCaller, mDWF, mOpen, mBarrier, mClose, mPull, mPull)
}

// A file that cannot be read cannot be opened. The pull still goes out, as it
// would have before, and the notification stays outstanding so the next pull
// (of a file that can be read) flushes it.
func TestDiagnostic_UnreadableFileSkipsFlushAndKeepsItOutstanding(t *testing.T) {
	ad, h := newWatchedAdapter(t)
	dir := t.TempDir()
	missing := protocol.FileURI(filepath.Join(dir, "gone.go"))
	_, present := goFile(t, "here.go", "package a\n")
	ctx := context.Background()

	if err := ad.DidChangeWatchedFiles(ctx, watchedChange(missing)); err != nil {
		t.Fatal(err)
	}
	if err := pull(t, ad, missing); err != nil {
		t.Fatal(err)
	}
	assertMethods(t, h.MockCaller, mDWF, mPull)

	if err := pull(t, ad, present); err != nil {
		t.Fatal(err)
	}
	assertMethods(t, h.MockCaller, mDWF, mPull, mOpen, mBarrier, mClose, mPull)
}

// gopls pulls Go files only, and a didOpen needs a language ID: a non-Go URI is
// pulled as before and does not consume the outstanding notification.
func TestDiagnostic_NonGoFileSkipsFlush(t *testing.T) {
	ad, h := newWatchedAdapter(t)
	_, mod := goFile(t, "go.mod", "module m\n")
	_, src := goFile(t, "a.go", "package a\n")
	ctx := context.Background()

	if err := ad.DidChangeWatchedFiles(ctx, watchedChange(mod)); err != nil {
		t.Fatal(err)
	}
	if err := pull(t, ad, mod); err != nil {
		t.Fatal(err)
	}
	assertMethods(t, h.MockCaller, mDWF, mPull)

	if err := pull(t, ad, src); err != nil {
		t.Fatal(err)
	}
	assertMethods(t, h.MockCaller, mDWF, mPull, mOpen, mBarrier, mClose, mPull)
}

// A failed didOpen leaves the pull to go out unflushed and the notification
// outstanding, so the next pull tries the flush again. The refused open is closed
// again: the transport finishes a write its caller gave up on, so the open may
// have reached gopls, and nothing else would close it.
func TestDiagnostic_FailedOpenKeepsNotificationOutstanding(t *testing.T) {
	ad, h := newWatchedAdapter(t)
	_, uri := goFile(t, "a.go", "package a\n")
	ctx := context.Background()

	if err := ad.DidChangeWatchedFiles(ctx, watchedChange(uri)); err != nil {
		t.Fatal(err)
	}
	h.failNotify[mOpen] = errors.New("pipe closed")
	if err := pull(t, ad, uri); err != nil {
		t.Fatalf("pull must still be attempted: %v", err)
	}
	assertMethods(t, h.MockCaller, mDWF, mClose, mPull)

	delete(h.failNotify, mOpen)
	if err := pull(t, ad, uri); err != nil {
		t.Fatal(err)
	}
	assertMethods(t, h.MockCaller, mDWF, mClose, mPull, mOpen, mBarrier, mClose, mPull)
}

// The didClose is what stops an open document shadowing the next on-disk write,
// so it must go out even when the pull's own deadline has passed by then. Here the
// caller's context is cancelled the moment the didOpen lands.
func TestDiagnostic_DocumentIsClosedEvenIfPullContextEnds(t *testing.T) {
	ad, h := newWatchedAdapter(t)
	_, uri := goFile(t, "a.go", "package a\n")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	if err := ad.DidChangeWatchedFiles(ctx, watchedChange(uri)); err != nil {
		t.Fatal(err)
	}
	h.after = func(method string) {
		if method == mOpen {
			cancel()
		}
	}
	_ = pullCtx(ctx, t, ad, uri) // the pull itself may be refused on the dead context

	var closes int
	for _, m := range methods(h.MockCaller) {
		if m == mClose {
			closes++
		}
	}
	if closes != 1 {
		t.Fatalf("wire methods = %v, want exactly one didClose", methods(h.MockCaller))
	}
}

// A notification that lands while a flush is in flight is covered by neither the
// didOpen already written nor a stale "settled" mark: the next pull flushes it.
func TestDiagnostic_NotificationDuringFlushStaysOutstanding(t *testing.T) {
	ad, h := newWatchedAdapter(t)
	_, uri := goFile(t, "a.go", "package a\n")
	ctx := context.Background()

	if err := ad.DidChangeWatchedFiles(ctx, watchedChange(uri)); err != nil {
		t.Fatal(err)
	}
	var once sync.Once
	h.after = func(method string) {
		if method == mOpen {
			once.Do(func() {
				// Sent after the didOpen: gopls has not applied this one.
				if err := ad.DidChangeWatchedFiles(ctx, watchedChange(uri)); err != nil {
					t.Error(err)
				}
			})
		}
	}
	if err := pull(t, ad, uri); err != nil {
		t.Fatal(err)
	}
	if err := pull(t, ad, uri); err != nil {
		t.Fatal(err)
	}
	assertMethods(t, h.MockCaller, mDWF, mOpen, mDWF, mBarrier, mClose, mPull, mOpen, mBarrier, mClose, mPull)
}

// A pull that arrives while another pull's flush is still in flight (here, while
// just before its didClose is sent) waits for that flush to finish and then goes out
// without a flush of its own. It must never reach gopls between the didOpen and
// the didClose: gopls would answer it from the open overlay, the stale-answer
// path the flush exists to close. The old ordering marked the batch settled
// before the didClose, so such a pull saw nothing outstanding and overtook it.
func TestDiagnostic_PullDuringAFlushWaitsForItsClose(t *testing.T) {
	ad, h := newWatchedAdapter(t)
	_, uri := goFile(t, "a.go", "package a\n")
	ctx := context.Background()

	if err := ad.DidChangeWatchedFiles(ctx, watchedChange(uri)); err != nil {
		t.Fatal(err)
	}
	second := make(chan error, 1)
	var once sync.Once
	h.before = func(method string) {
		if method != mClose {
			return
		}
		once.Do(func() {
			go func() { second <- pull(t, ad, uri) }()
			// Give the second pull every chance to overtake before the didClose.
			time.Sleep(50 * time.Millisecond)
		})
	}
	if err := pull(t, ad, uri); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-second:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the pull that arrived during the flush never finished")
	}
	assertMethods(t, h.MockCaller, mDWF, mOpen, mBarrier, mClose, mPull, mPull)
}

// Pulls that arrive together after one write share a single flush, and every one
// of them goes out after it.
func TestDiagnostic_ConcurrentPullsShareOneFlush(t *testing.T) {
	ad, h := newWatchedAdapter(t)
	_, uri := goFile(t, "a.go", "package a\n")
	ctx := context.Background()

	if err := ad.DidChangeWatchedFiles(ctx, watchedChange(uri)); err != nil {
		t.Fatal(err)
	}
	const pulls = 8
	var wg sync.WaitGroup
	for range pulls {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := pull(t, ad, uri); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()

	got := methods(h.MockCaller)
	var opens, closes, pullsSeen int
	closed := false
	for _, m := range got[1:] {
		switch m {
		case mOpen:
			opens++
		case mClose:
			closes++
			closed = true
		case mPull:
			pullsSeen++
			if !closed {
				t.Fatalf("a pull went out before the flush finished: %v", got)
			}
		}
	}
	if opens != 1 || closes != 1 || pullsSeen != pulls {
		t.Fatalf("wire methods = %v, want one didOpen/didClose and %d pulls", got, pulls)
	}
}
