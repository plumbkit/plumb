package tools

import (
	"context"
	"testing"

	"github.com/plumbkit/plumb/internal/lsp/protocol"
)

// A tool with no client and no per-file lookup has nothing to ask, so it must
// make no claim rather than dereference a nil client. This is the one corner the
// Execute-level tests cannot reach, because Execute needs a client before it ever
// gets as far as classifying the answer.
func TestCallHierarchySupport_NothingToAskMakesNoClaim(t *testing.T) {
	var tool CallHierarchy
	if got := tool.support(context.Background(), "file:///w/main.go", nil); got.support != callHierarchyUnknown {
		t.Errorf("no client and no lookup: support = %v, want unknown", got.support)
	}

	// The control, in the other direction: the same tool with a lookup wired
	// answers from it even with no client, so the guard above is what made the
	// first case quiet and not a blanket "unknown".
	declares := &protocol.ServerCapabilities{CallHierarchyProvider: &protocol.BoolOrOptions{Enabled: true}}
	tool.WithCapabilities(func(context.Context, string) *protocol.ServerCapabilities { return declares })
	if got := tool.support(context.Background(), "file:///w/main.go", nil); got.support != callHierarchyDeclared {
		t.Errorf("lookup wired: support = %v, want declared", got.support)
	}
}
