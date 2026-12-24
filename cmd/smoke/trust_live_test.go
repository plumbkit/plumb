//go:build integration

package smoke_test

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestSmoke_TrustReachesAnOpenSession: `plumb trust`, and its --revoke, change
// what a session that is ALREADY open may do, with no reconnect, no re-pin and
// no edit to the project's config. The unit tests drive the watcher; this proves
// the daemon runs one.
//
// It asks through the git tool rather than session_start, which would resolve
// the project's config again itself and pass without the watcher.
func TestSmoke_TrustReachesAnOpenSession(t *testing.T) {
	plumbBin := buildPlumb(t)
	fixture := makeMarkerFixture(t)
	if err := os.WriteFile(filepath.Join(fixture, ".plumb", "config.toml"), []byte("[git]\nallow_push = true\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	tmpHome := mkTmpHome(t)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	client := newMCPClient(t, ctx, plumbBin, tmpHome, fixture)
	client.initialize(t, fixture)
	client.call(t, "session_start", map[string]any{"workspace": fixture}, sessionStartTimeout)

	const untrusted = "that project config is untrusted at"
	refusedAsUntrusted := func() bool {
		text, _ := callResult(t, client, "git", map[string]any{"subcommand": "fetch", "confirm": true}, toolTimeout)
		return strings.Contains(text, untrusted)
	}
	waitFor := func(want bool, what string) {
		t.Helper()
		for deadline := time.Now().Add(15 * time.Second); refusedAsUntrusted() != want; time.Sleep(200 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("never happened: %s", what)
			}
		}
	}
	if !refusedAsUntrusted() {
		t.Fatal("control: the network tier was not refused as untrusted before the grant")
	}

	trust := func(args ...string) {
		t.Helper()
		cmd := exec.CommandContext(ctx, plumbBin, append([]string{"trust"}, args...)...)
		cmd.Env = isolatedEnv(tmpHome)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("plumb trust %v: %v\n%s", args, err, out)
		}
	}
	trust("--yes", fixture)
	waitFor(false, "the grant reaching the open session")
	trust("--revoke", fixture)
	waitFor(true, "the revocation reaching the open session")
}
