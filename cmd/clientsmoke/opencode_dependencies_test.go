//go:build clients_conformance

package clientsmoke

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
)

// OpenCode installs @opencode-ai/plugin into every config directory in the
// background, whether or not a plugin is configured and even with --pure. The
// install runs npm's Arborist inside the OpenCode process, on its event loop:
// it takes a whole core and OpenCode handles nothing else, a model reply and an
// MCP result included, for 78 to 108 s when measured in a container. On CI
// runners activity stopped about six seconds after start. A scenario that
// finished first passed; one that did not sat at whichever step it had reached
// until the client timeout. Seen with OpenCode 1.19.0.
//
// OpenCode skips the install when node_modules exists and package-lock.json
// already names the package, so the scenario starts from that state. Its npm
// registry is a loopback server that only records what it is asked for: if a
// later OpenCode changes the rule, the test says so instead of hanging again.

const openCodePluginPackage = "@opencode-ai/plugin"

// npmRegistryGuard is an npm registry that has no packages and remembers every
// request. It is safe for concurrent use.
type npmRegistryGuard struct {
	mu       sync.Mutex
	requests []string
}

func (g *npmRegistryGuard) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	g.mu.Lock()
	g.requests = append(g.requests, r.Method+" "+r.URL.Path)
	g.mu.Unlock()
	http.NotFound(w, r)
}

func (g *npmRegistryGuard) seen() []string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return slices.Clone(g.requests)
}

// satisfyOpenCodeDependencies makes OpenCode's background dependency install a
// no-op under tmpHome and returns the registry that would see it otherwise. It
// needs the config directory `plumb setup opencode` creates.
func satisfyOpenCodeDependencies(t *testing.T, tmpHome string) *npmRegistryGuard {
	t.Helper()
	guard := &npmRegistryGuard{}
	server := httptest.NewServer(guard)
	t.Cleanup(server.Close)

	configDir := filepath.Join(tmpHome, ".config", "opencode")
	if err := os.Mkdir(filepath.Join(configDir, "node_modules"), 0o700); err != nil {
		t.Fatal("create OpenCode node_modules:", err)
	}
	lock := `{"lockfileVersion":3,"packages":{"":{"dependencies":{"` + openCodePluginPackage + `":"*"}}}}` + "\n"
	for path, content := range map[string]string{
		filepath.Join(configDir, "package-lock.json"): lock,
		filepath.Join(tmpHome, ".npmrc"):              "registry=" + server.URL + "/\n",
	} {
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal("write OpenCode dependency state:", err)
		}
	}
	return guard
}

// lastBytes returns the end of b, at most limit bytes of it. A client that
// stopped making progress shows where at the end of its log, not at the start.
func lastBytes(b []byte, limit int) string {
	if len(b) <= limit {
		return string(b)
	}
	return "(truncated)…\n" + string(b[len(b)-limit:])
}
