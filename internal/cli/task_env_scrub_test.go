package cli

import (
	"slices"
	"testing"

	"github.com/plumbkit/plumb/internal/account"
	"github.com/plumbkit/plumb/internal/tools"
)

// The variables a task child must not inherit are named here by the launcher's
// own constants, so renaming one cannot silently drop it from the scrub list
// (PLAN-604).
func TestDaemonInternalEnvNamesTheLauncherVariables(t *testing.T) {
	for _, name := range []string{authorityLockFDEnv, daemonLockFDEnv, legacyLocksEnv, account.AuthorityEnvVar} {
		if !slices.Contains(tools.DaemonInternalEnv, name) {
			t.Errorf("tools.DaemonInternalEnv lacks %s, which the daemon's launcher sets", name)
		}
	}
}
