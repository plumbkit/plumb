package clientsetup

import (
	"os"
	"testing"

	"github.com/plumbkit/plumb/internal/testkit"
)

// The tests run without the plumb binary around them: a development version, this
// test binary as plumb's path, and no service or hooks to touch. The user's own
// data directory is out of their reach.
func TestMain(m *testing.M) {
	host = Host{
		Version:              func() string { return "dev" },
		Binary:               os.Executable,
		RecordServiceProfile: func() error { return nil },
		RemoveHooks:          func(string) []string { return nil },
	}
	os.Exit(testkit.RunIsolated(m))
}

// pinVersion sets the running version for a marker-comparison test.
func pinVersion(t *testing.T, v string) {
	t.Helper()
	old := host.Version
	host.Version = func() string { return v }
	t.Cleanup(func() { host.Version = old })
}
