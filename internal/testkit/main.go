package testkit

import (
	"fmt"
	"os"
	"testing"
)

// RunIsolated runs a package's tests with the data directory moved to a temporary
// one, and returns the exit code. A package whose tests reach the session
// registry or the trust store, directly or through the code under test, calls it
// from TestMain; without this, a test that does not set its own
// XDG_DATA_HOME would take the user's real .sessions.lock and read or write the
// real session files, contending with the live daemon (#551). session.Dir ends a
// test binary that still resolves to the live registry, so a package that
// forgets this fails loudly rather than stalling.
//
// It sets XDG_DATA_HOME rather than a dedicated registry override because a test
// that sets its own XDG_DATA_HOME must keep the private registry that gives it:
// the registry is where fixed session names, and the random draws that avoid
// them, are made unique, so one directory shared by every test lets a session
// another test left live hold a name this one asks for.
func RunIsolated(m *testing.M) int {
	dir, err := os.MkdirTemp("", "plumb-data-")
	if err != nil {
		fmt.Fprintln(os.Stderr, "TestMain: creating the data dir:", err)
		return 1
	}
	defer os.RemoveAll(dir) //nolint:errcheck // best-effort cleanup of a temp dir after the run
	if err := os.Setenv("XDG_DATA_HOME", dir); err != nil {
		fmt.Fprintln(os.Stderr, "TestMain: setting XDG_DATA_HOME:", err)
		return 1
	}
	return m.Run()
}
