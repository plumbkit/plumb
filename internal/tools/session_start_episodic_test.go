package tools

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/plumbkit/plumb/internal/mcp"
)

// TestSessionStart_EpisodicBlock covers the session_start surfacing seam: when
// the episodic accessor returns a summary, session_start renders a "Last
// session" block; otherwise it renders nothing.
func TestSessionStart_EpisodicBlock(t *testing.T) {
	t.Run("present", func(t *testing.T) {
		var sb strings.Builder
		s := &SessionStart{episodicFn: func(string) (EpisodicSummary, bool) {
			return EpisodicSummary{Activity: "modified `a.go` (1 write).", Mine: true}, true
		}}
		s.writeSessionEpisodic(&sb, "/ws")
		out := sb.String()
		if !strings.Contains(out, "## Last session") || !strings.Contains(out, "In your last session you modified `a.go`") {
			t.Errorf("expected a Last session block, got: %q", out)
		}
	})

	t.Run("absent", func(t *testing.T) {
		var sb strings.Builder
		s := &SessionStart{episodicFn: func(string) (EpisodicSummary, bool) { return EpisodicSummary{}, false }}
		s.writeSessionEpisodic(&sb, "/ws")
		if sb.Len() != 0 {
			t.Errorf("no block expected when episodicFn returns false, got: %q", sb.String())
		}
	})

	t.Run("nil accessor", func(t *testing.T) {
		var sb strings.Builder
		(&SessionStart{}).writeSessionEpisodic(&sb, "/ws")
		if sb.Len() != 0 {
			t.Errorf("no block expected when episodicFn is nil, got: %q", sb.String())
		}
	})
}

// TestRenderEpisodicSummary_OnlyTheCallersOwnIsYours: a brand-new conversation
// was told "In your last session you modified …" about another session's
// three-week-old, uncommitted work. "your" is now reserved for a summary the
// caller provably produced; anything else names its session and its age.
func TestRenderEpisodicSummary_OnlyTheCallersOwnIsYours(t *testing.T) {
	now := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	const act = "modified `collection.go` (3 writes)."
	cases := []struct {
		name   string
		e      EpisodicSummary
		caller string
		want   string
		never  []string
	}{
		{
			name:   "another session's work names it and its age",
			e:      EpisodicSummary{Activity: act, SessionName: "tall-otter", At: now.Add(-22 * 24 * time.Hour)},
			caller: "bronze-spruce",
			want:   "Session tall-otter (22 days ago), not you, modified `collection.go` (3 writes).",
			never:  []string{"your", "You "},
		},
		{
			name:   "an unnamed producer is still not the caller",
			e:      EpisodicSummary{Activity: act, At: now.Add(-3 * time.Hour)},
			caller: "bronze-spruce",
			want:   "Another session (3 hours ago), not you, modified `collection.go` (3 writes).",
			never:  []string{"your"},
		},
		{
			name:   "a shared name is a hint, not proof",
			e:      EpisodicSummary{Activity: act, SessionName: "teal-mink", At: now.Add(-90 * time.Minute)},
			caller: "teal-mink",
			want:   "A session also named teal-mink (1 hour ago) modified `collection.go` (3 writes). It may have been you, but plumb cannot confirm it.",
			never:  []string{"your last session"},
		},
		{
			name:   "control: the caller's own summary is worded as its own",
			e:      EpisodicSummary{Activity: act, SessionName: "teal-mink", At: now.Add(-2 * 24 * time.Hour), Mine: true},
			caller: "teal-mink",
			want:   "In your last session, 2 days ago, you modified `collection.go` (3 writes).",
		},
		{
			name: "control: an own summary with no time",
			e:    EpisodicSummary{Activity: act, Mine: true},
			want: "In your last session you modified `collection.go` (3 writes).",
		},
		{
			name:   "an unnamed caller does not match an unnamed producer",
			e:      EpisodicSummary{Activity: act},
			caller: "",
			want:   "Another session, not you, modified `collection.go` (3 writes).",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := renderEpisodicSummary(c.e, c.caller, now)
			if got != c.want {
				t.Errorf("got  %q\nwant %q", got, c.want)
			}
			for _, bad := range c.never {
				if strings.Contains(got, bad) {
					t.Errorf("%q must not appear: %q", bad, got)
				}
			}
		})
	}
}

// TestEpisodicAge pins the coarse age buckets.
func TestEpisodicAge(t *testing.T) {
	now := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	for d, want := range map[time.Duration]string{
		10 * time.Second:    "just now",
		time.Minute:         "1 minute ago",
		45 * time.Minute:    "45 minutes ago",
		time.Hour:           "1 hour ago",
		47 * time.Hour:      "47 hours ago",
		48 * time.Hour:      "2 days ago",
		22 * 24 * time.Hour: "22 days ago",
	} {
		if got := episodicAge(now.Add(-d), now); got != want {
			t.Errorf("episodicAge(-%v) = %q, want %q", d, got, want)
		}
	}
	if got := episodicAge(time.Time{}, now); got != "" {
		t.Errorf("an unknown time has no age, got %q", got)
	}
}

// TestSessionStart_EpisodicIsAskedForTheCaller: one SessionStart answers every
// caller on a connection, so whether the summary is "yours" has to be decided
// against the caller of THIS call. The accessor must receive the call's ctx,
// not a connection-level one, through the per-call copy Execute runs on.
func TestSessionStart_EpisodicIsAskedForTheCaller(t *testing.T) {
	var asked []string
	tool := NewSessionStart(func(context.Context) string { return t.TempDir() }, nil, nil, nil, func() string { return "" }, nil).
		WithEpisodic(func(ctx context.Context, _ string) (EpisodicSummary, bool) {
			agent := mcp.LogicalAgentFromCtx(ctx)
			asked = append(asked, agent)
			return EpisodicSummary{Activity: "modified `a.go` (1 write).", SessionName: "owner-name", Mine: agent == "owner"}, true
		})

	own, err := tool.Execute(mcp.WithLogicalAgent(context.Background(), "owner"), []byte(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	other, err := tool.Execute(mcp.WithLogicalAgent(context.Background(), "someone-else"), []byte(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	if len(asked) != 2 || asked[0] != "owner" || asked[1] != "someone-else" {
		t.Fatalf("the accessor was not asked for each call's own caller: %q", asked)
	}
	if !strings.Contains(own, "In your last session you modified `a.go`") {
		t.Errorf("control: the owner's own summary should read as its own:\n%s", own)
	}
	if strings.Contains(other, "In your last session") || !strings.Contains(other, "Session owner-name, not you,") {
		t.Errorf("another caller was handed the owner's summary as its own:\n%s", other)
	}
}

// TestSessionStart_EpisodicIgnoresATypedSessionID: "yours" is an identity claim,
// so it is decided on the identity the call ARRIVED with, as the Session line and
// the mailbox are, never on a session_id the call merely typed. An unstamped call
// that types the owner's id must not be told the owner's work is its own.
func TestSessionStart_EpisodicIgnoresATypedSessionID(t *testing.T) {
	var asked []string
	tool := NewSessionStart(func(context.Context) string { return t.TempDir() }, nil, nil, nil, func() string { return "" }, nil).
		WithDeclaredAgent(func(ctx context.Context, id string) context.Context { return mcp.WithLogicalAgent(ctx, id) }).
		WithEpisodic(func(ctx context.Context, _ string) (EpisodicSummary, bool) {
			asked = append(asked, mcp.LogicalAgentFromCtx(ctx))
			return EpisodicSummary{Activity: "modified `a.go` (1 write).", Mine: mcp.LogicalAgentFromCtx(ctx) == "owner"}, true
		})
	out, err := tool.Execute(context.Background(), []byte(`{"session_id":"owner"}`))
	if err != nil {
		t.Fatal(err)
	}
	if len(asked) != 1 || asked[0] != "" {
		t.Fatalf("the accessor was asked as %q, want the call's own (unstamped) identity", asked)
	}
	if strings.Contains(out, "In your last session") {
		t.Errorf("a typed session_id made the owner's summary the caller's:\n%s", out)
	}
}
