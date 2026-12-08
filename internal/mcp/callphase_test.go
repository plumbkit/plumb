package mcp

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/plumbkit/plumb/internal/callphase"
	"github.com/plumbkit/plumb/internal/toolerror"
)

type phaseTimingTool struct{}

func (phaseTimingTool) Name() string                 { return "phase_timing" }
func (phaseTimingTool) Description() string          { return "times a phase" }
func (phaseTimingTool) InputSchema() json.RawMessage { return json.RawMessage(`{"type":"object"}`) }
func (phaseTimingTool) Execute(ctx context.Context, _ json.RawMessage) (string, error) {
	callphase.From(ctx).Add(callphase.LockWait, 7*time.Millisecond)
	return "ok", nil
}

// Each call gets its own recorder: what the tool times reaches OnAfterTool,
// and a second call starts from nothing.
func TestToolsCall_PhasesReachOnAfterToolPerCall(t *testing.T) {
	s := New(ServerInfo{Name: "test", Version: "0"})
	s.Register(phaseTimingTool{})
	var got []map[string]int64
	s.OnAfterTool = func(ctx context.Context, _ string, _ json.RawMessage, _, _ string, _ time.Duration, _ bool, _ *toolerror.Error) {
		got = append(got, callphase.From(ctx).Millis())
	}
	// The connection's context may itself carry a recorder; every call must
	// still start its own rather than add to one it inherited.
	parent, _ := callphase.With(context.Background())
	for id := 1; id <= 2; id++ {
		resp := s.handleToolsCall(parent, mcpRequest{
			JSONRPC: "2.0", ID: id, Method: "tools/call",
			Params: json.RawMessage(`{"name":"phase_timing","arguments":{}}`),
		})
		if resp.Error != nil {
			t.Fatalf("call %d: %v", id, resp.Error)
		}
	}
	if len(got) != 2 || got[0][callphase.LockWait] != 7 || got[1][callphase.LockWait] != 7 {
		t.Fatalf("phases seen by OnAfterTool = %v, want lock_wait 7 ms in each call, not accumulated", got)
	}
}
