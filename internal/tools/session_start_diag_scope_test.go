package tools

// session_start_diag_scope_test.go — session_start's diagnostics count, its
// error flag and its "Active diagnostics" section answer from the CALLING
// agent's project, not the connection's attach-time primary.

import (
	"strings"
	"testing"

	"github.com/plumbkit/plumb/internal/lsp/protocol"
)

func TestSessionStartDiagnosticsAreTheCallersProject(t *testing.T) {
	src := stubCtxDiag{
		conn: map[string][]protocol.Diagnostic{"file:///a/secret.go": {
			{Severity: protocol.SevError, Message: "conn-project-error-1"},
			{Severity: protocol.SevError, Message: "conn-project-error-2"},
		}},
		agent: map[string][]protocol.Diagnostic{"file:///b/own.go": {
			{Severity: protocol.SevWarning, Message: "caller-project-warning"},
		}},
	}
	ss := NewSessionStart(nil, src, nil, nil, nil, nil)
	c := ss.forCall(callerCtx("b"))
	c.bindCaller(callerCtx("b"))

	if n := c.diagnosticsCount(); n != 1 {
		t.Errorf("the brief counts %d diagnostics, want the caller's project's 1", n)
	}
	if c.hasActiveDiagnosticErrors() {
		t.Error("the caller's project has no errors, but the connection's project's errors were reported")
	}
	var sb strings.Builder
	c.writeSessionDiagnostics(&sb)
	if out := sb.String(); strings.Contains(out, "conn-project-error") || strings.Contains(out, "secret.go") {
		t.Errorf("another project's diagnostics were listed to the caller:\n%s", out)
	} else if !strings.Contains(out, "caller-project-warning") {
		t.Errorf("the caller's own diagnostics are missing:\n%s", out)
	}
}

// A source with no per-call aggregate (a single-project *cache.Invalidator) is
// read as before.
func TestSessionStartDiagnosticsWithoutARoutingSourceAreUnchanged(t *testing.T) {
	src := plainDiag{all: map[string][]protocol.Diagnostic{"file:///a/x.go": {{Severity: protocol.SevError, Message: "e"}}}}
	ss := NewSessionStart(nil, src, nil, nil, nil, nil)
	c := ss.forCall(callerCtx("a"))
	c.bindCaller(callerCtx("a"))
	if c.diagnosticsCount() != 1 || !c.hasActiveDiagnosticErrors() {
		t.Error("a plain source's diagnostics were lost")
	}
}

type plainDiag struct {
	all map[string][]protocol.Diagnostic
}

func (p plainDiag) Diagnostics(string) []protocol.Diagnostic         { return nil }
func (p plainDiag) AllDiagnostics() map[string][]protocol.Diagnostic { return p.all }
func (p plainDiag) Tracked(string) bool                              { return false }
