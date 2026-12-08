package cli

import (
	"github.com/plumbkit/plumb/internal/mcp"
	"github.com/plumbkit/plumb/internal/tools"
)

// lspQueryTarget returns the tool registered under name, for lsp_query to route
// to, or nil when none is — which lsp_query reports per call rather than
// failing registration. Looking the instance up, instead of constructing a
// second one, keeps a routed call on exactly the wiring a call by name gets.
func lspQueryTarget(srv *mcp.Server, name string) tools.LSPQueryTarget {
	t, ok := srv.Lookup(name)
	if !ok || t == nil {
		return nil
	}
	return t
}
