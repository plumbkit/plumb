package base_test

import (
	"context"
	"errors"
	"testing"

	"github.com/plumbkit/plumb/internal/lsp/adapters/base"
	"github.com/plumbkit/plumb/internal/lsp/jsonrpc"
	"github.com/plumbkit/plumb/internal/lsp/protocol"
)

// The transport writes a message its caller has given up on, so half a touch would leave
// the document open.
func TestTouch_SendsNothingOnceTheTimeIsUp(t *testing.T) {
	mock := jsonrpc.NewMockCaller()
	a := base.New(mock, "fake")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	done, err := base.Touch(ctx, a, []protocol.TextDocumentItem{{URI: "file:///a.go"}}, func() { t.Error("announced") })
	if done || !errors.Is(err, context.Canceled) {
		t.Errorf("Touch = %v, %v; want it refused with the context's error", done, err)
	}
	if calls := mock.Calls(); len(calls) != 0 {
		t.Errorf("sent %d messages, want none", len(calls))
	}
}
