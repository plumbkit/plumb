package cli

// serve_multiplexed.go — `plumb serve --multiplexed` / PLUMB_MULTIPLEXED: force
// the shared-connection rules on for this serve's connections.
//
// The daemon recognises a client that runs several conversations over one serve
// by its client name (Claude desktop's "local-agent-mode-" prefix). A client it
// does not recognise, a renamed one included, gets the one-conversation rules:
// a /clear marker hands the connection over, an unstamped session_start takes its
// linkage, and a pin nobody chose is adopted. The flag tells the daemon the
// client multiplexes whatever it is called (connSession.multiplexesConversations).

import (
	"encoding/json"
	"strings"

	"github.com/plumbkit/plumb/internal/mcp"
)

// serveMultiplexed resolves the setting: the flag, or PLUMB_MULTIPLEXED set to a
// true value (1, true, yes, on; case-insensitive).
func serveMultiplexed(flag bool, getenv func(string) string) bool {
	if flag {
		return true
	}
	switch strings.ToLower(strings.TrimSpace(getenv("PLUMB_MULTIPLEXED"))) {
	case "1", "true", "yes", "on":
		return true
	}
	return false
}

// withMultiplexed adds _meta[mcp.MetaMultiplexedKey] = "true" to the initialize
// _meta when on; off leaves the meta unchanged, so a default serve's frame is
// byte-identical to before.
func withMultiplexed(meta map[string]json.RawMessage, on bool) map[string]json.RawMessage {
	if !on {
		return meta
	}
	if meta == nil {
		meta = map[string]json.RawMessage{}
	}
	meta[mcp.MetaMultiplexedKey] = json.RawMessage(`"true"`)
	return meta
}
