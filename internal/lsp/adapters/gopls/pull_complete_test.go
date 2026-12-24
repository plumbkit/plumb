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
	"sync/atomic"
	"testing"
	"time"

	"github.com/plumbkit/plumb/internal/lsp"
	"github.com/plumbkit/plumb/internal/lsp/jsonrpc"
	"github.com/plumbkit/plumb/internal/lsp/protocol"
	"github.com/plumbkit/plumb/internal/paths"
)

func TestDiagnostic_ReportsAreComplete(t *testing.T) {
	ad, h := newWatchedAdapter(t)
	_, uri := goFile(t, "a.go", "package a\n")
	h.HandleOK(protocol.MethodDiagnostic, protocol.DocumentDiagnosticReport{
		RelatedDocuments: map[string]protocol.DocumentDiagnosticReport{"file:///b.go": {Kind: protocol.DiagnosticReportFull}},
	})
	rep, err := ad.Diagnostic(context.Background(), protocol.DocumentDiagnosticParams{TextDocument: protocol.TextDocumentIdentifier{URI: uri}})
	if err != nil {
		t.Fatal(err)
	}
	if !rep.Complete || !rep.RelatedDocuments["file:///b.go"].Complete {
		t.Errorf("report = %+v, want it and its related report marked complete", rep)
	}
}

// gopls has no package for a file its build constraints exclude, and refuses the
// pull. That is about the file, not the connection, so the caller must be able to
// tell it from a pull that failed.
func TestDiagnostic_AFileWithNoPackageIsNotAFailedPull(t *testing.T) {
	ad, h := newWatchedAdapter(t)
	_, uri := goFile(t, "a.go", "package a\n")
	events := recordEvents(ad)
	h.HandleErr(protocol.MethodDiagnostic, errors.New("no package metadata for file "+uri))
	if err := pull(t, ad, uri); !errors.Is(err, lsp.ErrNoPullAnswer) {
		t.Errorf("err = %v, want lsp.ErrNoPullAnswer", err)
	}
	// gopls can still publish an empty list for it, which is no verdict.
	got := events()
	if len(got) == 0 || got[len(got)-1] != protocol.MethodPlumbDocumentClosed+" "+uri {
		t.Errorf("events = %v, want the file's next empty publish disowned", got)
	}
	h.HandleErr(protocol.MethodDiagnostic, errors.New("connection reset"))
	if err := pull(t, ad, uri); err == nil || errors.Is(err, lsp.ErrNoPullAnswer) {
		t.Errorf("err = %v, want a plain failure", err)
	}
	if again := events(); len(again) != len(got) {
		t.Errorf("events = %v; a failed pull says nothing about the file", again)
	}
}

// The cache keeps a complete report until the next file change, so the adapter must
// announce each one it sends.
func TestDidChangeWatchedFiles_IsAnnounced(t *testing.T) {
	ad, h := newWatchedAdapter(t)
	_, uri := goFile(t, "a.go", "package a\n")
	announced := 0
	ad.Subscribe(func(method string, params json.RawMessage) {
		if method != protocol.MethodPlumbFilesChanged {
			return
		}
		var p protocol.FilesChangedParams
		if err := json.Unmarshal(params, &p); err != nil || len(p.URIs) != 1 || p.URIs[0] != uri {
			t.Errorf("params = %s, want the changed file", params)
		}
		announced++
		if n := len(methods(h.MockCaller)); n != announced {
			t.Errorf("announced change %d after %d were sent", announced, n)
		}
	})
	if err := ad.DidChangeWatchedFiles(context.Background(), watchedChange(uri)); err != nil {
		t.Fatal(err)
	}
	if announced != 1 {
		t.Fatalf("announced %d times, want 1", announced)
	}
	// The transport finishes a write its caller gave up on, so this one counts too.
	ended, cancel := context.WithCancel(context.Background())
	cancel()
	if err := ad.DidChangeWatchedFiles(ended, watchedChange(uri)); err == nil || announced != 2 {
		t.Errorf("err = %v, announced = %d; want the cancelled one announced", err, announced)
	}
	h.failNotify[mDWF] = errors.New("closed")
	if err := ad.DidChangeWatchedFiles(context.Background(), watchedChange(uri)); err == nil || announced != 2 {
		t.Errorf("err = %v, announced = %d; a change that was not sent must not be announced", err, announced)
	}
}

// recordEvents returns what ad has announced so far, as "method uri".
func recordEvents(ad interface {
	Subscribe(h func(string, json.RawMessage)) func()
},
) func() []string {
	var mu sync.Mutex
	var got []string
	ad.Subscribe(func(method string, params json.RawMessage) {
		var p protocol.DocumentEventParams
		_ = json.Unmarshal(params, &p)
		mu.Lock()
		defer mu.Unlock()
		got = append(got, method+" "+p.URI)
	})
	return func() []string {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(got)
	}
}

// What gopls publishes for a file the flush has opened and closed is its verdict on it.
// Announced as a close, the first empty publish after it would not be believed. It is
// announced once gopls has answered the barrier, because a publish received earlier can
// be about the files as they were, and before the didClose, because the publish that
// brings on can be the only one there is.
func TestDiagnostic_TheFlushIsAnnouncedAsATouch(t *testing.T) {
	for name, tc := range map[string]struct {
		barrier error
		want    int
	}{
		"answered": {&jsonrpc.MethodNotFoundError{Method: protocol.MethodPlumbBarrier}, 1},
		"failed":   {errors.New("connection reset"), 0},
	} {
		t.Run(name, func(t *testing.T) {
			ad, h := newWatchedAdapter(t)
			_, uri := goFile(t, "a.go", "package a\n")
			if err := ad.DidChangeWatchedFiles(context.Background(), watchedChange(uri)); err != nil {
				t.Fatal(err)
			}
			h.HandleErr(mBarrier, tc.barrier)
			ad.Subscribe(func(method string, _ json.RawMessage) {
				if method == protocol.MethodPlumbDocumentTouched {
					assertMethods(t, h.MockCaller, mDWF, mOpen, mBarrier)
				}
			})
			events := recordEvents(ad)
			if err := pull(t, ad, uri); err != nil {
				t.Fatal(err)
			}
			got := events()
			if len(got) != tc.want || (tc.want == 1 && got[0] != protocol.MethodPlumbDocumentTouched+" "+uri) {
				t.Errorf("events = %v, want %d touch and nothing else", got, tc.want)
			}
			// Not known to be handled, so the next pull must see to it again.
			if err := pull(t, ad, uri); err != nil {
				t.Fatal(err)
			}
			opens := 0
			for _, m := range methods(h.MockCaller) {
				if m == mOpen {
					opens++
				}
			}
			if opens != 2-tc.want {
				t.Errorf("flushed %d times, want %d", opens, 2-tc.want)
			}
		})
	}
}

// A document some caller holds open is refreshed from disk and stays open: gopls would
// answer the pull from the text it was first opened with.
func TestDiagnostic_AnOpenDocumentIsRefreshed(t *testing.T) {
	ad, h := newWatchedAdapter(t)
	path, uri := goFile(t, "a.go", "package a\n")
	ctx := context.Background()
	if err := ad.DidOpen(ctx, protocol.DidOpenTextDocumentParams{TextDocument: protocol.TextDocumentItem{URI: uri, LanguageID: "go", Text: "package a\n"}}); err != nil {
		t.Fatal(err)
	}
	const written = "package a\n\nvar X = 1\n"
	if err := os.WriteFile(path, []byte(written), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := ad.DidChangeWatchedFiles(ctx, watchedChange(uri)); err != nil {
		t.Fatal(err)
	}
	if err := pull(t, ad, uri); err != nil {
		t.Fatal(err)
	}
	assertMethods(t, h.MockCaller, mOpen, mDWF, mClose, mBarrier, mOpen, mPull)
	var reopened protocol.DidOpenTextDocumentParams
	if err := json.Unmarshal(h.Calls()[4].Params, &reopened); err != nil || reopened.TextDocument.Text != written {
		t.Errorf("err = %v, reopened with %q, want what is on disk", err, reopened.TextDocument.Text)
	}
	// Still the caller's: its close is what closes it.
	if err := ad.DidClose(ctx, protocol.DidCloseTextDocumentParams{TextDocument: protocol.TextDocumentIdentifier{URI: uri}}); err != nil {
		t.Fatal(err)
	}
	assertMethods(t, h.MockCaller, mOpen, mDWF, mClose, mBarrier, mOpen, mPull, mClose)
}

// It is refreshed by the pull of another file too: that file may depend on it, and gopls
// has read neither from disk. So is one opened with a text the file no longer has.
func TestDiagnostic_AnOpenDocumentIsRefreshedByAnyPull(t *testing.T) {
	ad, h := newWatchedAdapter(t)
	_, held := goFile(t, "held.go", "package a\n\nvar X = 1\n")
	_, other := goFile(t, "b.go", "package b\n")
	_, third := goFile(t, "c.go", "package c\n")
	ctx := context.Background()
	if err := ad.DidChangeWatchedFiles(ctx, watchedChange(held)); err != nil {
		t.Fatal(err)
	}
	for _, uri := range []string{held, other, third} {
		if err := pull(t, ad, uri); err != nil {
			t.Fatal(err)
		}
	}
	// Read before the change, opened after it was flushed.
	if err := ad.DidOpen(ctx, protocol.DidOpenTextDocumentParams{TextDocument: protocol.TextDocumentItem{URI: held, LanguageID: "go", Text: "package a\n"}}); err != nil {
		t.Fatal(err)
	}
	sent := len(h.Calls())
	if err := pull(t, ad, other); err != nil {
		t.Fatal(err)
	}
	if err := pull(t, ad, held); err != nil {
		t.Fatal(err)
	}
	if err := pull(t, ad, third); err != nil {
		t.Fatal(err)
	}
	// In the first flush the held document and the one pulled, in either order. The third
	// was checked while the old text was open, so it is looked at again.
	got := methods(h.MockCaller)[sent:]
	first := slices.Sorted(slices.Values(got[:min(5, len(got))]))
	if !slices.Equal(first, slices.Sorted(slices.Values([]string{mClose, mOpen, mBarrier, mOpen, mClose}))) ||
		!slices.Equal(got[min(5, len(got)):], []string{mPull, mPull, mOpen, mBarrier, mClose, mPull}) {
		t.Fatalf("wire methods = %v, want the held document reopened once, before the pull", got)
	}
	reopened := slices.ContainsFunc(h.Calls()[sent:], func(c jsonrpc.RecordedCall) bool {
		var p protocol.DidOpenTextDocumentParams
		return c.Method == mOpen && json.Unmarshal(c.Params, &p) == nil &&
			p.TextDocument.URI == held && strings.Contains(p.TextDocument.Text, "var X")
	})
	if !reopened {
		t.Error("the held document was not reopened with what is on disk")
	}
	// Once closed it is gopls's to read from disk again.
	if err := ad.DidClose(ctx, protocol.DidCloseTextDocumentParams{TextDocument: protocol.TextDocumentIdentifier{URI: held}}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(paths.URIToPath(held), []byte("package a\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	sent = len(h.Calls())
	if err := pull(t, ad, other); err != nil {
		t.Fatal(err)
	}
	if got := methods(h.MockCaller)[sent:]; !slices.Equal(got, []string{mPull}) {
		t.Errorf("wire methods = %v, want nothing done for the closed document", got)
	}
}

// A flush counts though the pull's time ends while it is under way: both halves went out
// and gopls has answered between them.
func TestDiagnostic_AFlushTheContextEndsInCounts(t *testing.T) {
	ad, h := newWatchedAdapter(t)
	_, uri := goFile(t, "a.go", "package a\n")
	ctx, cancel := context.WithCancel(context.Background())
	ad.Subscribe(func(method string, _ json.RawMessage) {
		if method == protocol.MethodPlumbDocumentTouched {
			cancel()
		}
	})
	_ = pullCtx(ctx, t, ad, uri)
	sent := len(h.Calls())
	if err := pull(t, ad, uri); err != nil {
		t.Fatal(err)
	}
	if got := methods(h.MockCaller)[sent:]; !slices.Equal(got, []string{mPull}) {
		t.Errorf("wire methods = %v, want no second flush", got)
	}
}

// A change is counted and announced in one step. A touch announced between the two would
// say it covers all but one change to subscribers who have not heard of that one.
func TestDiagnostic_NoTouchIsAnnouncedInsideAChange(t *testing.T) {
	ad, _ := newWatchedAdapter(t)
	_, uri := goFile(t, "a.go", "package a\n")
	var inside atomic.Bool
	pulled := make(chan error, 1)
	ad.Subscribe(func(method string, _ json.RawMessage) {
		switch method {
		case protocol.MethodPlumbFilesChanged:
			inside.Store(true)
			go func() { pulled <- pull(t, ad, uri) }()
			time.Sleep(50 * time.Millisecond)
			inside.Store(false)
		case protocol.MethodPlumbDocumentTouched:
			if inside.Load() {
				t.Error("touch announced before the change was")
			}
		}
	})
	if err := ad.DidChangeWatchedFiles(context.Background(), watchedChange(uri)); err != nil {
		t.Fatal(err)
	}
	if err := <-pulled; err != nil {
		t.Fatal(err)
	}
}

// A pull that waits for another's flush stops when its own time is up.
func TestDiagnostic_WaitingForAFlushEndsWithThePull(t *testing.T) {
	ad, h := newWatchedAdapter(t)
	_, uri := goFile(t, "a.go", "package a\n")
	if err := ad.DidChangeWatchedFiles(context.Background(), watchedChange(uri)); err != nil {
		t.Fatal(err)
	}
	inFlush, release := make(chan struct{}), make(chan struct{})
	h.after = func(method string) {
		if method == mOpen {
			close(inFlush)
			<-release
		}
	}
	first := make(chan error, 1)
	go func() { first <- pull(t, ad, uri) }()
	<-inFlush
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	second := make(chan struct{})
	go func() { defer close(second); _ = pullCtx(ctx, t, ad, uri) }()
	select {
	case <-second:
	case <-time.After(5 * time.Second):
		t.Error("the second pull waited past its deadline")
	}
	close(release)
	if err := <-first; err != nil {
		t.Error(err)
	}
}

// The touch says how many of the announced changes were sent too late for it to cover.
func TestDiagnostic_ATouchNamesTheChangesItDoesNotCover(t *testing.T) {
	ad, h := newWatchedAdapter(t)
	_, uri := goFile(t, "a.go", "package a\n")
	ctx := context.Background()
	if err := ad.DidChangeWatchedFiles(ctx, watchedChange(uri)); err != nil {
		t.Fatal(err)
	}
	h.after = func(method string) {
		if method == mOpen {
			if err := ad.DidChangeWatchedFiles(ctx, watchedChange(uri)); err != nil {
				t.Error(err)
			}
		}
	}
	var touches []uint32
	ad.Subscribe(func(method string, params json.RawMessage) {
		var p protocol.DocumentTouchedParams
		if method == protocol.MethodPlumbDocumentTouched && json.Unmarshal(params, &p) == nil {
			touches = append(touches, p.NotTakenIn)
		}
	})
	if err := pull(t, ad, uri); err != nil {
		t.Fatal(err)
	}
	h.after = nil
	if err := pull(t, ad, uri); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(touches, []uint32{1, 0}) {
		t.Errorf("touches leave out %v changes, want [1 0]", touches)
	}
}

// gopls answers a pull from the package without its tests, so it calls a helper only
// they use unused.
func TestDiagnostic_UnusedIsNotReportedWhereTestsMayUseIt(t *testing.T) {
	unused := protocol.Diagnostic{Source: "unusedfunc", Message: `function "helper" is unused`}
	other := protocol.Diagnostic{Source: "printf", Message: "wrong verb"}
	for _, withTest := range []bool{false, true} {
		ad, h := newWatchedAdapter(t)
		path, uri := goFile(t, "a.go", "package a\n")
		if withTest {
			if err := os.WriteFile(filepath.Join(filepath.Dir(path), "b_test.go"), []byte("package a\n"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		h.HandleOK(mPull, protocol.DocumentDiagnosticReport{Kind: protocol.DiagnosticReportFull, Items: []protocol.Diagnostic{unused, other}})
		rep, err := ad.Diagnostic(context.Background(), protocol.DocumentDiagnosticParams{TextDocument: protocol.TextDocumentIdentifier{URI: uri}})
		if err != nil {
			t.Fatal(err)
		}
		want := 2
		if withTest {
			want = 1
		}
		if len(rep.Items) != want || rep.Items[len(rep.Items)-1].Source != "printf" {
			t.Errorf("tests in the directory = %v: items = %v, want %d", withTest, rep.Items, want)
		}
	}
}
