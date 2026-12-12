package tools

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/plumbkit/plumb/internal/session"
	"github.com/plumbkit/plumb/internal/stats"
)

func TestPeerArea_NilStore(t *testing.T) {
	cases := []struct {
		abs  string
		want string
	}{
		{"/ws/internal/tools/x.go", "internal/tools/"},
		{"/ws/main.go", "(root)"},
		{"/other/x.go", ""}, // outside ws
	}
	for _, tc := range cases {
		if got := peerArea(context.Background(), "/ws", tc.abs, nil); got != tc.want {
			t.Errorf("peerArea(%q) = %q, want %q", tc.abs, got, tc.want)
		}
	}
}

func TestFormatPeerDigest(t *testing.T) {
	ws := t.TempDir() // no stats rows for this workspace ⇒ no areas
	now := time.Now()
	peers := []session.Info{
		{ID: "p1", Name: "swift-falcon", ClientName: "claude-code", Folder: ws, LastSeenAt: now.Add(-2 * time.Minute)},
		{ID: "p2", Name: "codex-otter", Folder: ws, LastSeenAt: now.Add(-5 * time.Minute)},
	}
	var st SessionStart
	out := st.formatPeerDigest(ws, peers)
	for _, want := range []string{"## Active peers", "swift-falcon", "[claude-code]", "codex-otter", "observed writes"} {
		if !strings.Contains(out, want) {
			t.Errorf("digest missing %q:\n%s", want, out)
		}
	}
}

// TestPeerAreas_OnlyLandedWrites drives peerAreas through the real stats
// query: the digest presents areas as observed writes (facts), so a refused
// edit and a read-tier git call must contribute nothing — only the area of
// the write that landed may appear.
func TestPeerAreas_OnlyLandedWrites(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	ws := t.TempDir()
	db, err := stats.Open()
	if err != nil {
		t.Fatalf("stats.Open: %v", err)
	}
	defer db.Close()
	now := time.Now()
	calls := []stats.Call{
		{
			SessionID: "p1", Workspace: ws, Tool: "edit_file", CalledAt: now,
			Success: false, InputJSON: `{"file_path":"` + ws + `/refuseddir/a.go"}`,
		},
		{
			SessionID: "p1", Workspace: ws, Tool: "git", CalledAt: now,
			Success: true, InputJSON: `{"subcommand":"status"}`,
		},
		{
			SessionID: "p1", Workspace: ws, Tool: "edit_file", CalledAt: now,
			Success: true, InputJSON: `{"file_path":"` + ws + `/landeddir/b.go"}`,
		},
	}
	for _, c := range calls {
		if err := db.Record(c); err != nil {
			t.Fatalf("Record: %v", err)
		}
	}

	var st SessionStart
	areas, _ := st.peerAreas(ws)
	got := strings.Join(areas["p1"], ", ")
	if strings.Contains(got, "refuseddir") {
		t.Errorf("a refused write contributed an 'observed write' area: %q", got)
	}
	if !strings.Contains(got, "landeddir") {
		t.Errorf("the landed write's area is missing: %q", got)
	}
}

// peerDigestWith is the Active peers digest for a peer that wrote one file under
// each of dirs, the first the newest.
func peerDigestWith(t *testing.T, dirs ...string) string {
	t.Helper()
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	ws := t.TempDir()
	db, err := stats.Open()
	if err != nil {
		t.Fatalf("stats.Open: %v", err)
	}
	defer db.Close()
	now := time.Now()
	for i, d := range dirs {
		if err := db.Record(stats.Call{
			SessionID: "p1", Workspace: ws, Tool: "edit_file", Success: true,
			CalledAt:  now.Add(-time.Duration(i) * time.Second),
			InputJSON: `{"file_path":"` + ws + `/` + d + `/a.go"}`,
		}); err != nil {
			t.Fatalf("Record: %v", err)
		}
	}
	var st SessionStart
	return st.formatPeerDigest(ws, []session.Info{{ID: "p1", Name: "swift-falcon", Folder: ws, LastSeenAt: now}})
}

// A peer's line names at most peerDigestAreas areas, and the rest were dropped
// without a word. They are counted now: each distinct area past the cap once, however
// often it was written, and not at all when the peer wrote exactly the cap's worth.
func TestFormatPeerDigest_CountsTheAreasPastTheCap(t *testing.T) {
	for _, tc := range []struct {
		name   string
		dirs   []string // newest first
		want   string
		noMore bool
	}{
		{name: "one past", dirs: []string{"d1", "d2", "d3", "d4"}, want: "(+1 more)"},
		{name: "a dropped area written often counts once", dirs: []string{"d1", "d2", "d3", "d4", "d4", "d4", "d5"}, want: "(+2 more)"},
		{name: "exactly the cap", dirs: []string{"d1", "d2", "d3"}, noMore: true},
		{name: "under the cap", dirs: []string{"d1"}, noMore: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out := peerDigestWith(t, tc.dirs...)
			if !strings.Contains(out, "d1/") || !strings.Contains(out, "recently touched") {
				t.Fatalf("the peer's areas are not listed, so the notice below proves nothing:\n%s", out)
			}
			if tc.noMore {
				if strings.Contains(out, "more)") {
					t.Errorf("nothing was dropped, so nothing is counted:\n%s", out)
				}
				return
			}
			if !strings.Contains(out, tc.want) {
				t.Errorf("want %q on the peer's line:\n%s", tc.want, out)
			}
			for _, dropped := range []string{"d4/", "d5/"} {
				if strings.Contains(out, dropped) {
					t.Errorf("%s is past the cap and is listed as well as counted:\n%s", dropped, out)
				}
			}
		})
	}
}

// TestWriteSessionPeers_Gating asserts the digest is omitted when the [collab]
// accessor is unset or reports peer_awareness off — the disable-cleanly contract.
func TestWriteSessionPeers_Gating(t *testing.T) {
	ws := t.TempDir()

	t.Run("nil collab accessor", func(t *testing.T) {
		var st SessionStart
		var sb strings.Builder
		st.writeSessionPeers(&sb, ws)
		if sb.Len() != 0 {
			t.Errorf("no collab accessor must write nothing, got %q", sb.String())
		}
	})

	t.Run("peer_awareness off", func(t *testing.T) {
		st := SessionStart{collabFn: func() (bool, int) { return false, 512 }}
		var sb strings.Builder
		st.writeSessionPeers(&sb, ws)
		if sb.Len() != 0 {
			t.Errorf("peer_awareness=false must write nothing, got %q", sb.String())
		}
	})
}
