package tools_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"sync"
	"testing"

	"github.com/plumbkit/plumb/internal/lsp/protocol"
	"github.com/plumbkit/plumb/internal/tools"
)

// closeObservingOpener is a modeOpener that records the didClose it receives and
// whether the context it arrived on had already been cancelled.
//
// Concurrency: guarded by closeMu.
type closeObservingOpener struct {
	*modeOpener

	closeMu     sync.Mutex
	closed      []string
	closeCtxErr error
}

func (o *closeObservingOpener) DidClose(ctx context.Context, p protocol.DidCloseTextDocumentParams) error {
	o.closeMu.Lock()
	defer o.closeMu.Unlock()
	o.closed = append(o.closed, p.TextDocument.URI)
	o.closeCtxErr = ctx.Err()
	return nil
}

// TestDiagnostics_PushOpenAndWait_ClosesEvenWhenTheCallIsCancelled pins the
// push-mode open-and-wait as symmetric on the path that used to break it: the
// document it opened is closed again even though the call's context was cancelled
// while it waited for the server's diagnostics. A didClose sent on that context is
// refused, which leaves the document open — and an open document is served from
// the server's in-memory copy, so the next write to the file goes unseen.
func TestDiagnostics_PushOpenAndWait_ClosesEvenWhenTheCallIsCancelled(t *testing.T) {
	path := filepath.Join(t.TempDir(), "untracked.go")
	if err := os.WriteFile(path, []byte("package p\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	uri := protocol.FileURI(path)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	opener := &closeObservingOpener{modeOpener: &modeOpener{defaultMode: "push"}}
	opener.onDidOpen = func(protocol.DidOpenTextDocumentParams) { cancel() } // the caller gives up mid-wait

	tool := tools.NewDiagnosticsWithOpener(newTestInvalidator(t), opener)
	raw, err := json.Marshal(map[string]any{"uri": uri})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tool.Execute(ctx, raw); err != nil {
		t.Fatalf("diagnostics: %v", err)
	}

	opener.closeMu.Lock()
	defer opener.closeMu.Unlock()
	if want := []string{uri}; !reflect.DeepEqual(opener.closed, want) {
		t.Fatalf("didClose URIs = %q, want %q: the document the wait opened must be closed", opener.closed, want)
	}
	if opener.closeCtxErr != nil {
		t.Fatalf("didClose was sent on a context already %v; a cancelled call must still close what it opened", opener.closeCtxErr)
	}
}
