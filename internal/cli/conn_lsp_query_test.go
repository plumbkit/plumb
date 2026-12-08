package cli

import (
	"testing"

	"github.com/plumbkit/plumb/internal/tools"
)

// lsp_query must route to the very tools registerAllTools registered under
// their own names — the same objects, with the same per-connection wiring — not
// to parallel instances that could drift from them (PLAN-582). Probed on the
// real registration, as TestToolWiringParity does.
func TestLSPQueryRoutesToTheRegisteredInstances(t *testing.T) {
	s, srv := buildTestConnSession(t)
	registered, ok := srv.Lookup("lsp_query")
	if !ok {
		t.Fatal("lsp_query is not registered")
	}
	q, ok := registered.(*tools.LSPQuery)
	if !ok {
		t.Fatalf("lsp_query is a %T, want *tools.LSPQuery", registered)
	}
	for op, name := range map[string]string{
		"definition": "get_definition",
		"hover":      "explain_symbol",
		"calls":      "call_hierarchy",
		"types":      "type_hierarchy",
	} {
		want, ok := srv.Lookup(name)
		if !ok {
			t.Fatalf("%s is not registered", name)
		}
		got := q.Target(op)
		if got == nil || got != tools.LSPQueryTarget(want) {
			t.Errorf("op %q routes to %v, want the registered %s instance", op, got, name)
		}
	}
	// Listed under the default profile, unlike the four it routes to.
	if !s.toolVisible("lsp_query") {
		t.Error("lsp_query is not listed under the session's resolved profile")
	}
	if s.toolVisible("get_definition") {
		t.Error("get_definition is listed, but PLAN-581 hides it by default")
	}
}
