package cli

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/plumbkit/plumb/internal/toolerror"
	"github.com/plumbkit/plumb/internal/tools"
)

// TestAnonymousRepinRefusalsNameNoProject: a re-pin the daemon refuses to a call
// with no identity on a shared connection does not name the root the connection
// is pinned to, nor its provenance (which can name the root before it), in the
// message or the details. Each refusal
// path is checked with its control: the same refusal before the connection is
// shared names the root, as it always has.
func TestAnonymousRepinRefusalsNameNoProject(t *testing.T) {
	r := gitRoots(t, 3)
	ws, other, earlier := r[0], r[1], r[2]
	for name, setup := range map[string]func(s *connSession){
		// A2: a pin a conversation chose; refused forced or not.
		"chosen pin": func(s *connSession) { pinConnAs(t, s, "conv-a", ws) },
		// #182: an anonymously chosen explicit pin is sticky. It was forced
		// over an earlier one, so its provenance names that root too.
		"sticky pin": func(s *connSession) {
			if _, err := s.repinWorkspace(context.Background(), earlier, "", false, false); err != nil {
				t.Fatalf("anonymous pin: %v", err)
			}
			if _, err := s.repinWorkspace(context.Background(), ws, "", true, false); err != nil {
				t.Fatalf("anonymous forced pin: %v", err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			s := newUnpersistedConn(t)
			setup(s)
			_, err := s.repinWorkspace(context.Background(), other, "", false, false)
			if err == nil || !strings.Contains(err.Error(), ws) {
				t.Fatalf("control: before sharing the refusal names the pinned root %q: %v", ws, err)
			}
			s.recordLogicalAgentCall("conv-x")
			s.recordLogicalAgentCall("conv-y")
			_, err = s.repinWorkspace(context.Background(), other, "", false, false)
			if err == nil {
				t.Fatal("an anonymous re-pin on a shared connection was not refused")
			}
			raw, _ := json.Marshal(err.Error())
			for _, root := range []string{ws, earlier} {
				if strings.Contains(err.Error(), root) || strings.Contains(string(raw), root) {
					t.Errorf("the refusal names %q, a root of the connection's, to an unidentified caller: %v", root, err)
				}
			}
			if te, ok := toolerror.Classify(err); ok && strings.Contains(te.Details["pinned"], ws) {
				t.Errorf("the refusal's details name the pinned root: %v", te.Details)
			}
		})
	}
}

// TestAnonymousSessionStartRefusedOnASharedConnection drives session_start as it
// is registered: on a shared connection a call with no identity is refused, and
// the packet names nothing of the project. Control: an identified caller is
// oriented on its own.
func TestAnonymousSessionStartRefusedOnASharedConnection(t *testing.T) {
	r := gitRoots(t, 1)
	s := newUnpersistedConn(t)
	pinConnAs(t, s, "conv-a", r[0])
	s.recordLogicalAgentCall("conv-b")
	tool := tools.NewSessionStart(s.workspaceFor, nil, nil, nil, func() string { return "" }, nil).
		WithRepin(s.repinWorkspace).
		WithUnpinned(s.sessionStartUnpinnedErr)
	out, err := tool.Execute(context.Background(), json.RawMessage(`{}`))
	if err == nil || strings.Contains(out+err.Error(), r[0]) {
		t.Errorf("anonymous session_start on a shared connection: out=%q err=%v, want a refusal naming nothing of %q", out, err, r[0])
	}
	out, err = tool.Execute(ctxOf("conv-a"), json.RawMessage(`{}`))
	if err != nil || !strings.Contains(out, r[0]) {
		t.Errorf("control: conv-a is not oriented on its project: out=%q err=%v", out, err)
	}
}
