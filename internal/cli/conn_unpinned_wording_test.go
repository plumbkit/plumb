package cli

// conn_unpinned_wording_test.go — the refusal an agent gets for working on no
// workspace says why in terms true of its client. On a one-conversation client
// a hookless session_start({workspace}) followed by session_start({session_id})
// leaves the second call's agent unpinned; telling it that another conversation
// shares the serve is false there and sends it looking for a peer.

import (
	"strings"
	"testing"
)

const multiplexedWording = "Another conversation shares this plumb serve"

func hooklessStartThenDeclare(t *testing.T, c *identityConn, ws string) string {
	t.Helper()
	if out, isErr := c.call("", "session_start", map[string]any{"workspace": ws}); isErr {
		t.Fatalf("setup: hookless session_start({workspace}): %.200s", out)
	}
	out, isErr := c.call("", "session_start", map[string]any{"session_id": "conv-a"})
	if !isErr {
		t.Fatalf("setup: session_start({session_id}) with no workspace was not refused: %.200s", out)
	}
	return out
}

func TestUnpinnedRefusalOnAOneConversationClientNamesTheRemedy(t *testing.T) {
	w := newIdentityWorld(t)
	c := w.conn("")
	c.s.onClientInfo("claude-code", "2.1.0")
	out := hooklessStartThenDeclare(t, c, identityRepo(t))
	if strings.Contains(out, multiplexedWording) {
		t.Errorf("a one-conversation client was told another conversation shares its serve: %.400s", out)
	}
	for _, want := range []string{"carried no session_id", "repeat that session_start with the workspace", `"conv-a"`} {
		if !strings.Contains(out, want) {
			t.Errorf("the refusal does not name the remedy (missing %q): %.400s", want, out)
		}
	}
}

// Control: on a multiplexing client the same sequence keeps its wording, which
// is true there.
func TestUnpinnedRefusalOnAMultiplexingClientKeepsItsWording(t *testing.T) {
	w := newIdentityWorld(t)
	c := desktopIdentityConn(w)
	out := hooklessStartThenDeclare(t, c, identityRepo(t))
	if !strings.Contains(out, multiplexedWording) {
		t.Errorf("a multiplexing client lost the shared-serve wording: %.400s", out)
	}
}
