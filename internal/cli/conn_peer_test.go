package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/plumbkit/plumb/internal/config"
	"github.com/plumbkit/plumb/internal/session"
	"github.com/plumbkit/plumb/internal/stats"
)

// TestApplyProjectConfig_SnapshotsCollab asserts the [collab] block is captured
// into the session view by applyProjectConfig, so collabConfig() (read on the hot
// peer-hint path) returns the project-resolved value with no per-call disk read.
func TestApplyProjectConfig_SnapshotsCollab(t *testing.T) {
	ws := t.TempDir()
	plumbDir := filepath.Join(ws, ".plumb")
	if err := os.MkdirAll(plumbDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(plumbDir, "config.toml"),
		[]byte("[collab]\npeer_awareness = false\nhint_budget_bytes = 64\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	store := config.NewStore(config.Defaults()) // global: peer_awareness on, budget 512
	s := &connSession{store: store}
	s.mutate(func(v *sessionView) { v.acquiredRoot = ws })

	s.applyProjectConfig(ws)

	cc := s.collabConfig()
	if cc.PeerAwareness {
		t.Error("project peer_awareness=false not snapshotted into the view")
	}
	if cc.HintBudgetBytes != 64 {
		t.Errorf("hint_budget_bytes = %d, want 64", cc.HintBudgetBytes)
	}
}

// seedPeerWrite prepares a connSession whose peer-write cache is pre-populated
// (bypassing the session/stats scan) so peerHint's pure gating/formatting can be
// tested hermetically.
func seedPeerWrite(t *testing.T, ws string, cc config.CollabConfig, idle int, writeAge time.Duration) *connSession {
	t.Helper()
	s := &connSession{store: config.NewStore(config.Defaults()), peerWrites: &peerWriteCache{}, sessID: "self"}
	s.mutate(func(v *sessionView) {
		v.acquiredRoot = ws
		v.collab = cc
		v.session = config.SessionConfig{IdleThresholdMinutes: idle}
	})
	now := time.Now()
	abs := filepath.Join(ws, "a.go")
	s.peerWrites.ws = ws
	s.peerWrites.selfID = "self"
	s.peerWrites.builtAt = now
	s.peerWrites.byAbsPath = map[string]peerWrite{
		abs: {session: "swift-falcon", at: now.Add(-writeAge)},
	}
	return s
}

func TestPeerHint_HappyPath(t *testing.T) {
	ws := t.TempDir()
	s := seedPeerWrite(t, ws, config.CollabConfig{PeerAwareness: true, HintBudgetBytes: 512}, 30, 3*time.Minute)
	args := []byte(`{"file_path":"` + filepath.Join(ws, "a.go") + `"}`)
	got := s.peerHint(args, ws)
	if !strings.Contains(got, "swift-falcon") || !strings.Contains(got, "[Peer:") {
		t.Errorf("expected a peer hint naming the peer, got %q", got)
	}
}

// The hint's age comes from humaniseSince as a phrase that stands on its own
// ("just now", "3 mins ago"), so the sentence around it must not add an "ago"
// of its own: "edited this file just now ago" was what a fresh write read as.
// The whole sentence is pinned, for a write that is fresh and for one that is
// not, because each reads wrong in a different way.
func TestPeerHint_ReadsAsAnAgeOnce(t *testing.T) {
	for _, tc := range []struct {
		name string
		age  time.Duration
		want string
	}{
		{"a write seconds ago", 5 * time.Second, "[Peer: session swift-falcon edited this file just now — consider file_status before editing.]"},
		{"a write minutes ago", 3*time.Minute + time.Second, "[Peer: session swift-falcon edited this file 3 mins ago — consider file_status before editing.]"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ws := t.TempDir()
			s := seedPeerWrite(t, ws, config.CollabConfig{PeerAwareness: true, HintBudgetBytes: 512}, 30, tc.age)
			args := []byte(`{"file_path":"` + filepath.Join(ws, "a.go") + `"}`)
			got := s.peerHint(args, ws)
			if strings.TrimSpace(got) != tc.want {
				t.Errorf("peerHint =\n%q\nwant\n%q", strings.TrimSpace(got), tc.want)
			}
			if strings.Contains(got, "ago ago") || strings.Contains(got, "now ago") {
				t.Errorf("the age is followed by a second \"ago\": %q", got)
			}
		})
	}
}

func TestPeerHint_DisabledCleanly(t *testing.T) {
	ws := t.TempDir()
	s := seedPeerWrite(t, ws, config.CollabConfig{PeerAwareness: false, HintBudgetBytes: 512}, 30, 3*time.Minute)
	args := []byte(`{"file_path":"` + filepath.Join(ws, "a.go") + `"}`)
	if got := s.peerHint(args, ws); got != "" {
		t.Errorf("peer_awareness=false must suppress the hint, got %q", got)
	}
}

func TestPeerHint_OutsideRecencyWindow(t *testing.T) {
	ws := t.TempDir()
	// Write 40 min ago; window = min(idle=30, 30m) = 30m ⇒ suppressed.
	s := seedPeerWrite(t, ws, config.CollabConfig{PeerAwareness: true, HintBudgetBytes: 512}, 30, 40*time.Minute)
	args := []byte(`{"file_path":"` + filepath.Join(ws, "a.go") + `"}`)
	if got := s.peerHint(args, ws); got != "" {
		t.Errorf("a write older than the recency window must not hint, got %q", got)
	}
}

func TestPeerHint_BudgetCap(t *testing.T) {
	ws := t.TempDir()
	s := seedPeerWrite(t, ws, config.CollabConfig{PeerAwareness: true, HintBudgetBytes: 30}, 30, 3*time.Minute)
	args := []byte(`{"file_path":"` + filepath.Join(ws, "a.go") + `"}`)
	got := s.peerHint(args, ws)
	if got == "" {
		t.Fatal("expected a (clamped) hint")
	}
	if len([]byte(got)) > 30 {
		t.Errorf("peer hint %q exceeds the 30-byte budget (%d bytes)", got, len(got))
	}
	if !strings.HasSuffix(got, "…") {
		t.Errorf("clamped hint should end with an ellipsis, got %q", got)
	}
}

func TestPeerHint_NoPathArg(t *testing.T) {
	ws := t.TempDir()
	s := seedPeerWrite(t, ws, config.CollabConfig{PeerAwareness: true, HintBudgetBytes: 512}, 30, 3*time.Minute)
	if got := s.peerHint([]byte(`{"query":"x"}`), ws); got != "" {
		t.Errorf("no path arg must yield no hint, got %q", got)
	}
}

// TestPeerWriteCache_RefreshOnlyLandedWrites drives refresh through the real
// session registry and stats DB: the hint built from this cache claims
// "session X edited this file" as an observed fact, so a refused edit and a
// read-tier git call must not populate the cache — only the write that landed.
func TestPeerWriteCache_RefreshOnlyLandedWrites(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	ws := t.TempDir()

	reg, err := session.Register(session.Info{ID: "peer-lw", Name: "peer-lw", Folder: ws})
	if err != nil {
		t.Fatalf("register peer: %v", err)
	}
	db, err := stats.Open()
	if err != nil {
		t.Fatalf("stats.Open: %v", err)
	}
	defer db.Close()
	now := time.Now()
	calls := []stats.Call{
		{
			SessionID: reg.ID, Workspace: ws, Tool: "edit_file", CalledAt: now,
			Success: false, InputJSON: `{"file_path":"` + filepath.Join(ws, "refused.go") + `"}`,
		},
		{
			SessionID: reg.ID, Workspace: ws, Tool: "git", CalledAt: now,
			Success: true, InputJSON: `{"subcommand":"status"}`,
		},
		{
			SessionID: reg.ID, Workspace: ws, Tool: "edit_file", CalledAt: now,
			Success: true, InputJSON: `{"file_path":"` + filepath.Join(ws, "landed.go") + `"}`,
		},
	}
	for _, c := range calls {
		if err := db.Record(c); err != nil {
			t.Fatalf("Record: %v", err)
		}
	}

	c := &peerWriteCache{}
	c.mu.Lock()
	c.refresh(ws, "self", now)
	c.mu.Unlock()

	if _, ok := c.byAbsPath[filepath.Join(ws, "refused.go")]; ok {
		t.Errorf("a refused write populated the peer-write cache: %v", c.byAbsPath)
	}
	if _, ok := c.byAbsPath[filepath.Join(ws, "landed.go")]; !ok {
		t.Errorf("the landed write is missing from the peer-write cache: %v", c.byAbsPath)
	}
}

func TestPeerRecencyWindow(t *testing.T) {
	cases := []struct {
		idle int
		want time.Duration
	}{
		{10, 10 * time.Minute},
		{60, 30 * time.Minute}, // capped at peerHintMaxWindow
		{0, 30 * time.Minute},  // non-positive falls back to the 30-min default
	}
	for _, tc := range cases {
		s := &connSession{store: config.NewStore(config.Defaults())}
		s.mutate(func(v *sessionView) { v.session = config.SessionConfig{IdleThresholdMinutes: tc.idle} })
		if got := s.peerRecencyWindow(); got != tc.want {
			t.Errorf("idle=%d ⇒ window %s, want %s", tc.idle, got, tc.want)
		}
	}
}
