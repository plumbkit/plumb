package tools

import (
	"strings"
	"testing"
)

// TestTopologyNoIndexMessage_NamesEveryCause: the message is the only thing an
// agent sees when no index is available for its root, and the accessor cannot
// say which cause applies — so all three must be named. Asserting one would send
// an agent after a cause that is not the problem: at the on-demand cap it would
// be told to set `enabled = true` for a project whose topology is already on.
func TestTopologyNoIndexMessage_NamesEveryCause(t *testing.T) {
	msg := topologyNoIndexMessage()
	for _, want := range []string{"enabled = false", "limit of open indexes", "could not be opened"} {
		if !strings.Contains(msg, want) {
			t.Errorf("the message does not name %q:\n%s", want, msg)
		}
	}
}
