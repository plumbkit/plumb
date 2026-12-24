package cli

import (
	"testing"

	"github.com/spf13/cobra"

	"github.com/plumbkit/plumb/internal/termout"
)

// The lifecycle-hook verbs are the same failure in a different costume: a hook
// runs unattended, its stdout goes to the client. For Codex that stdout IS a
// JSON document (a banner ahead of it fails the parse); for Claude Code's
// SessionStart, plain stdout is injected into the agent's context, where an
// ASCII banner is noise the model has to read past. Both must stay silent.
func TestSuppressLogo_HookRunVerbs(t *testing.T) {
	for _, cmd := range []*cobra.Command{hooksRunClaudeCmd, hooksRunCodexCmd, hooksRunQwenCmd} {
		if !termout.SuppressLogo(cmd) {
			t.Errorf("`plumb hooks %s` prints the banner — it reaches the client's stdout", cmd.Use)
		}
	}
}
