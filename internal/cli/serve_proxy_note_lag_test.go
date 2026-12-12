package cli

import (
	"strings"
	"testing"
)

// TestReconnectNoteText_VersionLag pins what the note tells the user about a serve
// proxy that does not match its daemon, by how far apart they are.
//
// The note used to call every mismatch "harmless". It is not across a minor
// release: a running `plumb serve` keeps the binary it started with, so a proxy
// 0.30.1 under a 0.40.0 daemon lacks the proxy-side routing and identity pieces the
// daemon's fixes depend on, and the 0.40.0 release notes require every client to
// restart. The user has to be told to restart THIS client, which no daemon restart
// does. "Harmless" stays for a difference inside one release line, where nothing a
// client relies on moves.
func TestReconnectNoteText_VersionLag(t *testing.T) {
	t.Parallel()

	const (
		upgrade  = "restart this client to finish the upgrade"
		harmless = "harmless"
	)
	cases := []struct {
		name          string
		daemon, proxy string
		want          []string
		absent        []string
	}{
		{
			name:   "a proxy a minor release behind must restart",
			daemon: "0.40.0", proxy: "0.30.1",
			want:   []string{"daemon now 0.40.0", "this serve proxy is still 0.30.1", upgrade, "`plumb serve`"},
			absent: []string{harmless},
		},
		{
			name:   "a proxy a major release behind must restart",
			daemon: "1.0.0", proxy: "0.40.0",
			want:   []string{upgrade},
			absent: []string{harmless},
		},
		{
			name:   "a v prefix on the daemon alone does not hide the gap",
			daemon: "v0.40.0", proxy: "0.30.1",
			want:   []string{upgrade},
			absent: []string{harmless},
		},
		{
			name:   "a patch-level difference is harmless",
			daemon: "0.40.1", proxy: "0.40.0",
			want:   []string{harmless, "when convenient"},
			absent: []string{upgrade, "plumb restart"},
		},
		{
			name:   "a build on the same release line is harmless",
			daemon: "0.40.0", proxy: "v0.40.1-0.20261212081854-2a722e8df788+dirty",
			want:   []string{harmless},
			absent: []string{upgrade},
		},
		{
			// The reverse is a different problem with a different remedy: restarting
			// the client does nothing for a daemon that is the old side.
			name:   "a proxy ahead of its daemon is told to restart the daemon",
			daemon: "0.30.1", proxy: "0.40.0",
			want:   []string{"`plumb restart`"},
			absent: []string{harmless, upgrade},
		},
		{
			// Neither side can claim harmless about a version it cannot read.
			name:   "an unreadable proxy version is not called harmless",
			daemon: "0.40.0", proxy: "dev",
			want:   []string{"could not be compared", "restart this client"},
			absent: []string{harmless, "finish the upgrade"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := reconnectNoteText(tc.daemon, tc.proxy, true, reconnectOutcome{})
			for _, w := range tc.want {
				if !strings.Contains(got, w) {
					t.Errorf("note lacks %q:\n%s", w, got)
				}
			}
			for _, a := range tc.absent {
				if strings.Contains(got, a) {
					t.Errorf("note must not contain %q:\n%s", a, got)
				}
			}
		})
	}
}
