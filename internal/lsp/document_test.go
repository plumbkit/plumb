package lsp_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/plumbkit/plumb/internal/lsp"
	"github.com/plumbkit/plumb/internal/lsp/protocol"
)

// recordingCloser is a DocumentCloser that keeps what it was sent.
type recordingCloser struct {
	uri         string
	ctxErr      error
	hasDeadline bool
	deadline    time.Time
	err         error
}

func (r *recordingCloser) DidClose(ctx context.Context, p protocol.DidCloseTextDocumentParams) error {
	r.uri = p.TextDocument.URI
	r.ctxErr = ctx.Err()
	r.deadline, r.hasDeadline = ctx.Deadline()
	return r.err
}

func TestCloseDocument_SendsTheDidCloseForTheURI(t *testing.T) {
	c := &recordingCloser{}
	if err := lsp.CloseDocument(context.Background(), c, "file:///p/a.go"); err != nil {
		t.Fatalf("CloseDocument = %v, want nil", err)
	}
	if c.uri != "file:///p/a.go" {
		t.Fatalf("didClose URI = %q, want file:///p/a.go", c.uri)
	}
}

func TestCloseDocument_OutlivesTheCallersCancellation(t *testing.T) {
	// The close is needed most when the caller's deadline has just passed.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	c := &recordingCloser{}

	_ = lsp.CloseDocument(ctx, c, "file:///p/a.go")

	if c.ctxErr != nil {
		t.Fatalf("didClose was sent on a context already %v, want one the caller's cancellation cannot reach", c.ctxErr)
	}
}

func TestCloseDocument_IsBoundedByCloseTimeout(t *testing.T) {
	c := &recordingCloser{}
	before := time.Now()

	_ = lsp.CloseDocument(context.Background(), c, "file:///p/a.go")

	if !c.hasDeadline {
		t.Fatal("didClose context has no deadline, want one at CloseTimeout")
	}
	if got := c.deadline.Sub(before); got <= 0 || got > lsp.CloseTimeout+time.Second {
		t.Fatalf("didClose deadline is %v ahead, want about %v", got, lsp.CloseTimeout)
	}
}

func TestCloseDocument_ReturnsTheTransportsError(t *testing.T) {
	want := errors.New("transport closed")
	c := &recordingCloser{err: want}

	if err := lsp.CloseDocument(context.Background(), c, "file:///p/a.go"); !errors.Is(err, want) {
		t.Fatalf("CloseDocument = %v, want %v", err, want)
	}
}
