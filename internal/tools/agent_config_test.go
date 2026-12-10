package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/plumbkit/plumb/internal/toolerror"
)

func agentExec(t *testing.T, tool *AgentConfig, args string) (string, error) {
	t.Helper()
	return tool.Execute(context.Background(), json.RawMessage(args))
}

func describeDeps(enabled bool) AgentConfigDeps {
	return AgentConfigDeps{
		Enabled:  func() bool { return enabled },
		Describe: func() []AgentConfigField { return []AgentConfigField{{Key: "log_level", Type: "enum"}} },
		Apply:    func(context.Context, map[string]any) (string, error) { return "applied", nil },
	}
}

func TestAgentConfig_DescribeAlwaysWorks(t *testing.T) {
	tool := NewAgentConfig(describeDeps(false))
	out, err := agentExec(t, tool, `{"op":"describe"}`)
	if err != nil {
		t.Fatalf("describe: %v", err)
	}
	if !strings.Contains(out, "disabled") || !strings.Contains(out, "log_level") {
		t.Errorf("describe output: %s", out)
	}
}

// op defaults to the read-only describe, so a bare call looks around instead of
// failing on a missing verb (PLAN-580). An unknown op is still refused.
func TestAgentConfig_OpDefaultsToDescribe(t *testing.T) {
	tool := NewAgentConfig(describeDeps(true))
	bare, err := agentExec(t, tool, `{}`)
	if err != nil {
		t.Fatalf("bare call: %v", err)
	}
	want, _ := agentExec(t, tool, `{"op":"describe"}`)
	if bare != want {
		t.Errorf("bare call answered differently from op=describe:\n%s\nvs\n%s", bare, want)
	}
	if _, err := agentExec(t, tool, `{"op":"show"}`); err == nil {
		t.Error("an unknown op was accepted")
	}
	// A call that carries a write without op must fail, never answer with the
	// describe text as though the write succeeded.
	for _, raw := range []string{`{"set":{"log_level":"warn"}}`, `{"scope":"project"}`} {
		_, err := agentExec(t, tool, raw)
		if err == nil {
			t.Errorf("%s without op succeeded", raw)
			continue
		}
		if k := toolerror.KindOf(err); k != toolerror.KindInvalidArguments {
			t.Errorf("%s without op: kind %q, want invalid_arguments", raw, k)
		}
	}
}

// ioFailure overrides editLogicErr's own invalid_arguments class: a read that
// failed is not the caller's argument.
func TestIOFailure_OverridesTheEditClass(t *testing.T) {
	err := ioFailure(&editLogicErr{errors.New("transaction_apply: op[0]: read: input/output error")})
	if k := toolerror.KindOf(err); k != toolerror.KindInternal {
		t.Errorf("kind %q, want internal", k)
	}
	if ioFailure(nil) != nil {
		t.Error("ioFailure(nil) is not nil")
	}
}

func TestToolFeedback_DescriptionStatesTheFieldLimit(t *testing.T) {
	d := NewToolFeedback().Description()
	if !strings.Contains(d, fmt.Sprintf("about %d bytes", toolFeedbackMaxBytes)) || !strings.Contains(d, fmt.Sprintf("over %d is refused", toolFeedbackHardMaxBytes)) {
		t.Errorf("description does not state the %d-byte guide and the %d-byte limit: %s", toolFeedbackMaxBytes, toolFeedbackHardMaxBytes, d)
	}
}

func TestAgentConfig_SetRefusedWhenDisabled(t *testing.T) {
	tool := NewAgentConfig(describeDeps(false))
	if _, err := agentExec(t, tool, `{"op":"set","set":{"log_level":"warn"}}`); err == nil {
		t.Error("set must be refused when the enable knob is off")
	}
}

func TestAgentConfig_SetAppliesWhenEnabled(t *testing.T) {
	tool := NewAgentConfig(describeDeps(true))
	out, err := agentExec(t, tool, `{"op":"set","set":{"log_level":"warn"}}`)
	if err != nil || out != "applied" {
		t.Errorf("set: out=%q err=%v", out, err)
	}
}

func TestAgentConfig_GlobalScopeRefused(t *testing.T) {
	tool := NewAgentConfig(describeDeps(true))
	if _, err := agentExec(t, tool, `{"op":"set","set":{"log_level":"warn"},"scope":"global"}`); err == nil {
		t.Error("global scope must be refused in v1")
	}
}

// TestAgentConfig_SelfEscalationRejectedByApply proves the tool has no path to
// widen the allowlist: a deny-listed key reaches Apply (the daemon's
// AgentApplyBatch), which refuses it. The tool itself never decides writability.
func TestAgentConfig_SelfEscalationRejectedByApply(t *testing.T) {
	deps := describeDeps(true)
	deps.Apply = func(_ context.Context, pairs map[string]any) (string, error) {
		for k := range pairs {
			if k == "edits.strict" || k == "agent_config_writes" {
				return "", fmt.Errorf("%q is not an agent-writable key", k)
			}
		}
		return "applied", nil
	}
	tool := NewAgentConfig(deps)
	for _, attack := range []string{
		`{"op":"set","set":{"edits.strict":false}}`,
		`{"op":"set","set":{"agent_config_writes":true}}`,
	} {
		if _, err := agentExec(t, tool, attack); err == nil {
			t.Errorf("self-escalation must fail: %s", attack)
		}
	}
}
