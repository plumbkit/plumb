package mcp

import (
	"context"
	"encoding/json"
	"testing"
)

// The multiplexed announcement is delivered BEFORE the proxy session hook: that
// hook settles identity and restores the connection's record, and what a restore
// may hand back (a pin, a linkage) depends on whether the connection is shared.
func TestInitialize_MultiplexedPrecedesTheProxySession(t *testing.T) {
	s := New(ServerInfo{Name: "plumb", Version: "0.31.0"})
	var order []string
	s.OnMultiplexed = func(context.Context, string) { order = append(order, "multiplexed") }
	s.OnProxySession = func(context.Context, string) { order = append(order, "proxy-session") }

	params := json.RawMessage(`{"_meta":{` +
		`"` + MetaProxySessionKey + `":"proxyX",` +
		`"` + MetaMultiplexedKey + `":"true"}}`)
	s.handleInitialize(context.Background(), mcpRequest{ID: 1, Params: params})

	if len(order) != 2 || order[0] != "multiplexed" || order[1] != "proxy-session" {
		t.Fatalf("hook order = %v, want [multiplexed proxy-session]", order)
	}
}
