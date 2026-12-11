package cli

import (
	"strings"
	"testing"

	"github.com/plumbkit/plumb/internal/mcp"
)

func TestServeMultiplexedResolvesFlagAndEnv(t *testing.T) {
	env := func(v string) func(string) string {
		return func(k string) string {
			if k == "PLUMB_MULTIPLEXED" {
				return v
			}
			return ""
		}
	}
	for _, tc := range []struct {
		flag bool
		env  string
		want bool
	}{
		{false, "", false},
		{true, "", true},
		{false, "1", true},
		{false, " TRUE ", true},
		{false, "yes", true},
		{false, "on", true},
		{false, "0", false},
		{false, "false", false},
		{false, "nope", false},
	} {
		if got := serveMultiplexed(tc.flag, env(tc.env)); got != tc.want {
			t.Errorf("serveMultiplexed(flag=%v, env=%q) = %v, want %v", tc.flag, tc.env, got, tc.want)
		}
	}
}

// TestServeMultiplexedRidesTheInitializeFrame: on, the key is folded into the
// initialize _meta; off, the frame is byte-identical, so a default serve sends
// nothing new.
func TestServeMultiplexedRidesTheInitializeFrame(t *testing.T) {
	frame := []byte(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`)
	if got := injectInitMeta(frame, withMultiplexed(nil, false)); string(got) != string(frame) {
		t.Errorf("off: frame changed to %s", got)
	}
	got := string(injectInitMeta(frame, withMultiplexed(nil, true)))
	if !strings.Contains(got, `"`+mcp.MetaMultiplexedKey+`":"true"`) {
		t.Errorf("on: the key is not in the frame: %s", got)
	}
}

// TestForcedMultiplexingAppliesTheDesktopRules: a client the daemon does not
// recognise gets the one-conversation rules, until its serve forces the
// shared-connection rules on. Then a /clear marker hands nothing over and an
// unstamped session_start does not take the linkage, exactly as on Claude
// desktop. A value other than "true" forces nothing.
func TestForcedMultiplexingAppliesTheDesktopRules(t *testing.T) {
	for _, tc := range []struct {
		hint  string
		wantM bool
	}{{"", false}, {"yes", false}, {"true", true}} {
		w := newIdentityWorld(t).withState()
		c := w.conn("proxy-renamed")
		c.s.onClientInfo("renamed-desktop", "2.0.0")
		if tc.hint != "" {
			c.s.onMultiplexedHint(tc.hint)
		}
		if got := c.s.multiplexesConversations(); got != tc.wantM {
			t.Fatalf("hint %q: multiplexesConversations = %v, want %v", tc.hint, got, tc.wantM)
		}
		if c.s.clientStripsUndeclaredArgs() {
			t.Fatal("the override must not change what tools/list declares")
		}
		wsA, wsB := identityRepo(t), identityRepo(t)
		seedSecret(t, wsA, "ALPHA")
		c.start("conv-a", wsA, "conv-a", map[string]any{"scope": "connection"})
		// Under the desktop rules every stamped agent has a shard of its own from
		// its first call, the one whose pin the connection's is included.
		if own := c.s.shardFor(ctxOf("conv-a")) != nil; own != tc.wantM {
			t.Errorf("hint %q: conv-a, alone on the pin it chose, has a shard of its own = %v", tc.hint, own)
		}
		w.registry.clears.mark("conv-b2")
		out, _ := c.call("conv-b2", "read_file", map[string]any{"file_path": "secret.txt"})
		if leaked := strings.Contains(out, "ALPHA"); leaked == tc.wantM {
			t.Errorf("hint %q: conv-b2 begun by /clear read conv-a's project = %v", tc.hint, leaked)
		}
		if tc.wantM {
			c.call("", "session_start", map[string]any{"session_id": "conv-x", "workspace": wsB})
			if got := c.s.externalID(); got != "conv-a" {
				t.Errorf("hint %q: an unstamped session_start took the linkage: %q", tc.hint, got)
			}
		}
	}
}
