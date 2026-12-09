package tools

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/plumbkit/plumb/internal/stats"
	"github.com/plumbkit/plumb/internal/toolerror"
)

func TestToolFeedback(t *testing.T) {
	tool := NewToolFeedback()
	run := func(args string) (string, error) {
		return tool.Execute(context.Background(), json.RawMessage(args))
	}
	out, err := run(`{"tool":"context_for_task","missing":"the callers of Ledger.Record"}`)
	if err != nil || !strings.Contains(out, "Noted for context_for_task") || !strings.Contains(out, "plumb stats --context") {
		t.Fatalf("a valid note: %q, %v", out, err)
	}
	for _, c := range []struct{ name, args, want string }{
		{"no tool", `{"missing":"x"}`, "tool is required"},
		{"blank tool", `{"tool":"  ","note":"x"}`, "tool is required"},
		{"nothing said", `{"tool":"git"}`, "say what was missing"},
		{"too long", `{"tool":"git","note":"` + strings.Repeat("a", toolFeedbackHardMaxBytes+1) + `"}`, "note is 1001 bytes"},
		{"not json", `{`, "invalid arguments"},
	} {
		_, err := run(c.args)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err = %v, want it to mention %q", c.name, err, c.want)
			continue
		}
		if toolerror.KindOf(err) != toolerror.KindInvalidArguments {
			t.Errorf("%s: kind = %q, want invalid arguments", c.name, toolerror.KindOf(err))
		}
	}
}

// A note just past the 500-byte guide is kept, with a nudge, instead of being
// refused: a hard 500 cost 6 of 48 recorded notes a second call, each 524-593
// bytes. One within the guide gets no nudge: the control half.
func TestToolFeedback_OverTheGuideIsKeptWithANudge(t *testing.T) {
	tool := NewToolFeedback()
	long := `{"tool":"git","missing":"` + strings.Repeat("a", toolFeedbackMaxBytes+30) + `"}`
	out, err := tool.Execute(context.Background(), json.RawMessage(long))
	if err != nil || !strings.Contains(out, "Noted for git") || !strings.Contains(out, "missing ran past the 500-byte guide") {
		t.Errorf("a 530-byte note: %q, %v", out, err)
	}
	short := `{"tool":"git","missing":"` + strings.Repeat("a", toolFeedbackMaxBytes) + `"}`
	out, err = tool.Execute(context.Background(), json.RawMessage(short))
	if err != nil || strings.Contains(out, "guide") {
		t.Errorf("a 500-byte note: %q, %v", out, err)
	}
	two := `{"tool":"git","missing":"` + strings.Repeat("a", 501) + `","note":"` + strings.Repeat("b", 501) + `"}`
	if out, err = tool.Execute(context.Background(), json.RawMessage(two)); err != nil || !strings.Contains(out, "missing and note ran past") {
		t.Errorf("two long fields: %q, %v", out, err)
	}
}

// The hard limits, at their edges: a text field of exactly 1,000 bytes is
// kept and one of 1,001 refused; the tool name keeps its own 500-byte bound.
func TestToolFeedback_HardLimits(t *testing.T) {
	tool := NewToolFeedback()
	for _, tc := range []struct {
		name, args string
		refused    bool
	}{
		{"1,000-byte note kept", `{"tool":"git","note":"` + strings.Repeat("a", toolFeedbackHardMaxBytes) + `"}`, false},
		{"1,001-byte note refused", `{"tool":"git","note":"` + strings.Repeat("a", toolFeedbackHardMaxBytes+1) + `"}`, true},
		{"500-byte tool kept", `{"tool":"` + strings.Repeat("t", toolFeedbackMaxBytes) + `","note":"x"}`, false},
		{"501-byte tool refused", `{"tool":"` + strings.Repeat("t", toolFeedbackMaxBytes+1) + `","note":"x"}`, true},
		{"1,000-byte missing kept", `{"tool":"git","missing":"` + strings.Repeat("m", toolFeedbackHardMaxBytes) + `"}`, false},
		{"1,001-byte missing refused", `{"tool":"git","missing":"` + strings.Repeat("m", toolFeedbackHardMaxBytes+1) + `"}`, true},
		{"1,000-byte noise kept", `{"tool":"git","noise":"` + strings.Repeat("n", toolFeedbackHardMaxBytes) + `"}`, false},
		{"1,001-byte noise refused", `{"tool":"git","noise":"` + strings.Repeat("n", toolFeedbackHardMaxBytes+1) + `"}`, true},
	} {
		_, err := tool.Execute(context.Background(), json.RawMessage(tc.args))
		if refused := err != nil; refused != tc.refused {
			t.Errorf("%s: refused = %v (%v), want %v", tc.name, refused, err, tc.refused)
		}
	}
}

// The pack's pointer to tool_feedback takes only room nothing else wanted: it is
// there when the pack has room, and a tight pack never loses a line to it.
func TestContextForTask_FeedbackLineOnlyInSpareRoom(t *testing.T) {
	s := newShop(t)
	roomy, err := s.run(t, map[string]any{"symbols": []string{"cart/cart.go#Cart.Total"}, "max_bytes": 32000})
	if err != nil || !strings.Contains(roomy, contextFeedbackLine) {
		t.Fatalf("a roomy pack lacks the feedback line (%v):\n%s", err, roomy)
	}
	for mb := contextMinMaxBytes; mb <= 6000; mb += 97 {
		pack := s.collect(t, map[string]any{"symbols": []string{"cart/cart.go#Cart.Total"}, "max_bytes": mb})
		without := packLines(pack.lines(), pack.budget()).Text
		res := renderContext(pack)
		with := res.Text
		if res.Omitted && strings.Contains(with, contextFeedbackLine) {
			t.Fatalf("max_bytes %d: a pack that lost lines also carries the feedback line:\n%s", mb, with)
		}
		if !strings.HasPrefix(with, without) {
			t.Fatalf("max_bytes %d: the feedback line changed the pack itself:\n--- without\n%s\n--- with\n%s", mb, without, with)
		}
		if len(with) > pack.budget() {
			t.Fatalf("max_bytes %d: %d bytes, over the %d-byte pack budget", mb, len(with), pack.budget())
		}
	}
}

// The context report (internal/stats) treats a call to a tool whose dry_run
// defaults to true as a preview unless it said otherwise. Its list must match the
// schemas, and the recent-writes feed's list, or a new tool drifts silently.
func TestPreviewByDefaultMatchesTheSchemas(t *testing.T) {
	for _, tl := range append(leanToolSet(), nonLeanToolSet()...) {
		var schema struct {
			Properties map[string]struct {
				Default any `json:"default"`
			} `json:"properties"`
		}
		if err := json.Unmarshal(tl.InputSchema(), &schema); err != nil {
			t.Fatalf("%s: %v", tl.Name(), err)
		}
		want := schema.Properties["dry_run"].Default == true
		if got := stats.PreviewByDefault(tl.Name()); got != want {
			t.Errorf("%s: stats.PreviewByDefault = %v, but its schema's dry_run default says %v", tl.Name(), got, want)
		}
		if got := dryRunDefaultTools[tl.Name()]; got != want {
			t.Errorf("%s: dryRunDefaultTools = %v, but its schema's dry_run default says %v", tl.Name(), got, want)
		}
	}
}
