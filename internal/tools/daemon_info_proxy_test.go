package tools

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

// daemon_info_proxy_test.go covers the row that exists because this tool
// confidently answered a different question than the one being asked.
//
// "Which version am I running?" has two answers. `plumb restart` replaces the
// daemon; each session's `plumb serve` proxy keeps the binary it launched with
// until its client restarts. So a proxy-side change can be merged, released,
// installed and live in the daemon while the session asking is still executing
// the old code — and daemon_info reported only the daemon's version, which is
// the one that is NOT in question when someone is checking a proxy-side fix.

func TestProxyVersionRow(t *testing.T) {
	const revA = "71e086a6c4f1aa00bb11cc22dd33ee44ff556677"
	const revB = "c625a9920000aa00bb11cc22dd33ee44ff556677"
	cases := []struct {
		name          string
		proxy, daemon string
		daemonRev     string
		daemonDirty   bool
		dirtyUnknown  bool     // the daemon's build could not tell whether its tree was modified
		want          []string // substrings that must all be present
		absent        []string
	}{
		{
			name:   "unknown when nobody declared one",
			proxy:  "",
			daemon: "0.19.3",
			want:   []string{"unknown"},
			// It must not read as agreement. "" is "nobody said", and saying
			// nothing is exactly how the wrong belief formed in the first place.
			absent: []string{"matches"},
		},
		{
			name:   "same version without revisions is a match on version only",
			proxy:  "0.19.3",
			daemon: "0.19.3",
			want:   []string{"0.19.3", "same version", "build unverified"},
			absent: []string{"DIFFERS"},
		},
		{
			// The load-bearing case. Reporting the numbers is not enough — the
			// reader's next move is to restart the daemon, which will not change
			// it. The row has to say that.
			name:   "mismatch names the action that actually fixes it",
			proxy:  "0.19.2",
			daemon: "0.19.3",
			want:   []string{"0.19.2", "DIFFERS", "plumb serve", "daemon restart does not"},
			absent: []string{"matches", "same version"},
		},
		{
			// A proxy a minor release behind is not the same problem as a patch behind:
			// an older serve lacks the proxy-side routing and identity the daemon's
			// fixes depend on, and the release notes require every client to restart.
			name:   "a proxy a minor release behind is told to restart its client",
			proxy:  "0.30.1",
			daemon: "0.40.0",
			want:   []string{"0.30.1", "DIFFERS", "restart this client to finish the upgrade", "daemon restart does not"},
			absent: []string{"harmless", "matches"},
		},
		{
			name:      "the same holds when the revisions are compared",
			proxy:     "0.30.1+c625a9920000",
			daemon:    "0.40.0",
			daemonRev: revA,
			want:      []string{"DIFFERS", "c625a9920000", "restart this client to finish the upgrade"},
		},
		{
			name:   "a patch-level lag names the proxy restart but is not escalated",
			proxy:  "0.40.0",
			daemon: "0.40.1",
			want:   []string{"DIFFERS", "daemon restart does not"},
			absent: []string{"finish the upgrade"},
		},
		{
			// Restarting the client does nothing for a daemon that is the old side.
			name:   "a proxy ahead of its daemon is not told to restart its client",
			proxy:  "0.40.0",
			daemon: "0.30.1",
			want:   []string{"DIFFERS"},
			absent: []string{"finish the upgrade"},
		},
		{
			// False positive: a build on the release tag stamps a v.
			name:   "a v prefix on one side alone is not a difference",
			proxy:  "v0.30.1",
			daemon: "0.30.1",
			want:   []string{"same version"},
			absent: []string{"DIFFERS"},
		},
		{
			// False negative: two off-tag builds share "0.30.1".
			name:      "same version, different revisions DIFFERS and names both",
			proxy:     "0.30.1+c625a9920000",
			daemon:    "0.30.1",
			daemonRev: revA,
			want:      []string{"DIFFERS", "c625a9920000", "71e086a6c4f1", "daemon restart does not"},
			absent:    []string{"matches"},
		},
		{
			name:      "same revision matches the build, whatever the v",
			proxy:     "v0.30.1+71e086a6c4f1",
			daemon:    "0.30.1",
			daemonRev: revA,
			want:      []string{"built from 71e086a6c4f1", "matches this daemon's build"},
			absent:    []string{"DIFFERS"},
		},
		{
			name:      "same revision from a modified proxy tree is not a clean match",
			proxy:     "0.30.1+71e086a6c4f1.dirty",
			daemon:    "0.30.1",
			daemonRev: revA,
			want:      []string{"same commit", "modified tree"},
			absent:    []string{"DIFFERS", "matches this daemon's build", ".dirty"},
		},
		{
			name:        "same revision from a modified daemon tree is not a clean match",
			proxy:       "0.30.1+71e086a6c4f1",
			daemon:      "0.30.1",
			daemonRev:   revA,
			daemonDirty: true,
			want:        []string{"same commit", "modified tree"},
			absent:      []string{"matches this daemon's build"},
		},
		{
			name:      "an unstamped daemon falls back to the version",
			proxy:     "0.30.1+71e086a6c4f1",
			daemon:    "0.30.2",
			daemonRev: "",
			want:      []string{"DIFFERS"},
		},
		{
			name:      "a proxy revision prefix of the daemon's still differs on other commits",
			proxy:     "0.30.1+" + revB[:12],
			daemon:    "0.30.1",
			daemonRev: revA,
			want:      []string{"DIFFERS"},
		},
		// Review of #764: the rest are the parsing and comparison edge cases.
		{
			name:      "a daemon revision shorter than the proxy's still matches",
			proxy:     "0.30.1+71e086a6c4f1",
			daemon:    "0.30.1",
			daemonRev: revA[:7],
			want:      []string{"matches this daemon's build"},
			absent:    []string{"DIFFERS"},
		},
		{
			name:      "an upper-case daemon revision is the same revision",
			proxy:     "0.30.1+71e086a6c4f1",
			daemon:    "0.30.1",
			daemonRev: strings.ToUpper(revA),
			want:      []string{"matches this daemon's build"},
		},
		{
			name:      "upper-case hex is the same revision",
			proxy:     "0.30.1+71E086A6C4F1",
			daemon:    "0.30.1",
			daemonRev: revA,
			want:      []string{"matches this daemon's build"},
		},
		{
			// An unstamped Go build's pseudo-version carries its own +dirty.
			name:      "the revision is the metadata after the last +",
			proxy:     "v0.30.2-0.20261209-71e086a6c4f1+dirty+71e086a6c4f1.dirty",
			daemon:    "0.30.1",
			daemonRev: revA,
			want:      []string{"built from 71e086a6c4f1", "same commit"},
			absent:    []string{"DIFFERS", "dirty+"},
		},
		{
			name:   "metadata that is not a revision is not compared as one",
			proxy:  "0.30.1+dirty",
			daemon: "v0.30.1",
			want:   []string{"same version", "build unverified"},
			absent: []string{"DIFFERS"},
		},
		{
			name:      "a proxy that could not tell its tree's state is not a clean match",
			proxy:     "0.30.1+71e086a6c4f1.dirty-unknown",
			daemon:    "0.30.1",
			daemonRev: revA,
			want:      []string{"same commit", "unknown"},
			absent:    []string{"matches this daemon's build"},
		},
		{
			name:         "a daemon that could not tell its tree's state is not a clean match",
			proxy:        "0.30.1+71e086a6c4f1",
			daemon:       "0.30.1",
			daemonRev:    revA,
			dirtyUnknown: true,
			want:         []string{"same commit", "unknown"},
			absent:       []string{"matches this daemon's build"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			daemon := sourceRevision{revision: tc.daemonRev, dirty: tc.daemonDirty, dirtyKnown: !tc.dirtyUnknown}
			got := proxyVersionRow(tc.proxy, tc.daemon, daemon)
			for _, want := range tc.want {
				if !strings.Contains(got, want) {
					t.Errorf("row %q missing %q", got, want)
				}
			}
			for _, absent := range tc.absent {
				if strings.Contains(got, absent) {
					t.Errorf("row %q must not contain %q", got, absent)
				}
			}
		})
	}
}

// TestDaemonInfo_ReportsProxyVersion drives Execute, because the row being
// correct is worth nothing if it never reaches the output the agent reads.
func TestDaemonInfo_ReportsProxyVersion(t *testing.T) {
	newTool := func(proxy string) *daemonInfo {
		tool := NewDaemonInfo("sess-1", "swift-falcon", "0.19.3", time.Now())
		if proxy != "" {
			tool = tool.WithProxyVersion(func() string { return proxy })
		}
		return tool
	}

	// Wired and mismatched: the case the tool exists for.
	out, err := newTool("0.19.2").Execute(context.Background(), json.RawMessage(`{}`))
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if !strings.Contains(out, "proxy version:") {
		t.Fatalf("no proxy row in output:\n%s", out)
	}
	if !strings.Contains(out, "DIFFERS") || !strings.Contains(out, "plumb serve") {
		t.Errorf("a mismatched proxy must say so and name the remedy:\n%s", out)
	}
	// Both numbers must be present and distinguishable — reporting one of them
	// is the bug.
	if !strings.Contains(out, "daemon version: 0.19.3") || !strings.Contains(out, "0.19.2") {
		t.Errorf("both versions must appear:\n%s", out)
	}

	// NOT wired: no accessor at all, which is a direct client or an older proxy.
	// The row must still appear and must say unknown rather than vanish — a
	// missing row reads as "no such question".
	unwired, err := newTool("").Execute(context.Background(), json.RawMessage(`{}`))
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if !strings.Contains(unwired, "proxy version:") || !strings.Contains(unwired, "unknown") {
		t.Errorf("an unwired proxy version must still render an unknown row:\n%s", unwired)
	}
}

// TestDaemonInfo_ComparesProxyRevisionAgainstItsOwn drives Execute with both
// revisions stamped: the row must use the daemon's own source revision, not
// only the version string both builds share.
func TestDaemonInfo_ComparesProxyRevisionAgainstItsOwn(t *testing.T) {
	const rev = "71e086a6c4f1aa00bb11cc22dd33ee44ff556677"
	run := func(proxy string, dirty ...bool) string {
		t.Helper()
		isDirty, known := false, true
		if len(dirty) == 2 {
			isDirty, known = dirty[0], dirty[1]
		}
		out, err := NewDaemonInfo("sess-1", "swift-falcon", "0.30.1", time.Now()).
			WithSourceRevision(rev, isDirty, known).
			WithProxyVersion(func() string { return proxy }).
			Execute(context.Background(), json.RawMessage(`{}`))
		if err != nil {
			t.Fatalf("Execute: %v", err)
		}
		return out
	}
	if out := run("0.30.1+c625a9920000"); !strings.Contains(out, "DIFFERS") {
		t.Errorf("an older proxy build with the same version must read as differing:\n%s", out)
	}
	if out := run("v0.30.1+71e086a6c4f1"); !strings.Contains(out, "matches this daemon's build") {
		t.Errorf("the same build must read as matching:\n%s", out)
	}
	// The daemon's own tree state reaches the row through Execute (review of
	// #764: dropping it at the call site went unnoticed).
	if out := run("0.30.1+71e086a6c4f1", true, true); !strings.Contains(out, "modified tree") {
		t.Errorf("a daemon built from a modified tree must not read as a clean match:\n%s", out)
	}
	if out := run("0.30.1+71e086a6c4f1", false, false); !strings.Contains(out, "is unknown") {
		t.Errorf("a daemon whose tree state is unknown must not read as a clean match:\n%s", out)
	}
}
