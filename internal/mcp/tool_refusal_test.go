package mcp_test

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/plumbkit/plumb/internal/mcp"
	"github.com/plumbkit/plumb/internal/toolerror"
)

// TestToolRefusalHook proves the OnToolRefusal seam refuses a call before the
// tool runs and delivers the refusal as an isError result, and that a call
// declaring a logical-agent identity reaches the hook with that ID (so a
// multiplexed connection can attribute and thus NOT refuse it).
func TestToolRefusalHook(t *testing.T) {
	s := newServer()
	s.OnToolRefusal = func(_ context.Context, name, logicalAgent string) error {
		if name == "echo" && logicalAgent == "" {
			return errors.New("refused: anonymous echo on a shared connection")
		}
		return nil
	}

	// No identity: refused, and the tool must not have run.
	resps := serveOn(t, s, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"echo","arguments":{"text":"hi"}}}`)
	result := resps[0]["result"].(map[string]any)
	if result["isError"] != true {
		t.Fatalf("anonymous call must be refused with isError=true, got %v", result["isError"])
	}
	content := result["content"].([]any)
	text := content[0].(map[string]any)["text"].(string)
	if !strings.Contains(text, "refused: anonymous echo") {
		t.Fatalf("refusal message missing, got %q", text)
	}

	// With a per-call logical-agent identity: attributed, so the hook lets it run.
	resps = serveOn(t, s, `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"echo","arguments":{"text":"hi"},"_meta":{"`+mcp.MetaLogicalAgentKey+`":"agent-1"}}}`)
	result = resps[0]["result"].(map[string]any)
	if result["isError"] == true {
		t.Fatalf("attributed call must not be refused, got %v", result["content"])
	}
	content = result["content"].([]any)
	text = content[0].(map[string]any)["text"].(string)
	if text != "hi" {
		t.Fatalf("attributed echo must return its text, got %q", text)
	}
}

// The gate sees a call only after OnBeforeTool, and its refusal is an ordinary failure:
// the tool does not run and OnAfterTool records it.
func TestToolGate_RunsAfterOnBeforeTool(t *testing.T) {
	s := newServer()
	var order []string
	refuse := true
	s.OnBeforeTool = func(context.Context, string, json.RawMessage, string) { order = append(order, "before") }
	s.OnToolGate = func(_ context.Context, name string) error {
		order = append(order, "gate "+name)
		if refuse {
			return errors.New("not now")
		}
		return nil
	}
	s.OnAfterTool = func(_ context.Context, _ string, _ json.RawMessage, _, errMsg string, _ time.Duration, _ bool, _ *toolerror.Error) {
		order = append(order, "after "+errMsg)
	}
	call := func() (string, bool) {
		resps := serveOn(t, s, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"echo","arguments":{"text":"hi"}}}`)
		result := resps[0]["result"].(map[string]any)
		text := result["content"].([]any)[0].(map[string]any)["text"].(string)
		return text, result["isError"] == true
	}
	if text, failed := call(); !failed || !strings.Contains(text, "not now") {
		t.Errorf("want the gate's refusal, got %q", text)
	}
	if want := []string{"before", "gate echo", "after not now"}; !slices.Equal(order, want) {
		t.Errorf("order = %q, want %q", order, want)
	}
	refuse = false
	if text, failed := call(); failed || text != "hi" {
		t.Errorf("control: an open gate lets the tool run, got %q", text)
	}
}
