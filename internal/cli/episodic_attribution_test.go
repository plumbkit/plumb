package cli

import (
	"context"
	"testing"
	"time"

	"github.com/plumbkit/plumb/internal/config"
	"github.com/plumbkit/plumb/internal/session"
	"github.com/plumbkit/plumb/internal/stats"
)

// episodicSession is a session attached to a fresh workspace, with generated
// summaries on (the default), against a private stats DB.
func episodicSession(t *testing.T) (*connSession, string) {
	t.Helper()
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	ws := t.TempDir()
	s := newConnSession(context.Background(), detectTestPool(), nil, config.NewStore(config.Defaults()), newStatsStore(), nil, newSharedBudgets())
	t.Cleanup(s.close)
	s.mutate(func(v *sessionView) { v.acquiredRoot = ws })
	return s, ws
}

// recordEpisodic stores one summary row and flushes it.
func recordEpisodic(t *testing.T, e stats.Episodic) {
	t.Helper()
	w := newStatsStore()
	w.RecordEpisodic(e)
	w.Close()
}

// TestLatestEpisodic_AnotherSessionsWorkIsNotTheCallers is the reported case: a
// brand-new conversation's session_start said "In your last session you
// modified …" about another session's three-week-old summary, because the block
// shows the newest summary ANY session left in the workspace and the row had
// the second person baked in.
func TestLatestEpisodic_AnotherSessionsWorkIsNotTheCallers(t *testing.T) {
	s, ws := episodicSession(t)
	// A row as plumb stored it before attribution: the old prefix is in the text.
	recordEpisodic(t, stats.Episodic{
		Workspace: ws, SessionID: "tall-otter-id", SessionName: "tall-otter",
		Summary:     legacyEpisodicPrefix + "modified `collection.go` (3 writes).",
		GeneratedAt: time.Now().Add(-22 * 24 * time.Hour),
	})

	got, ok := s.latestEpisodic(context.Background(), ws)
	if !ok {
		t.Fatal("control: the stored summary was not found")
	}
	if got.Mine {
		t.Error("another session's summary was attributed to the caller")
	}
	if got.SessionName != "tall-otter" {
		t.Errorf("SessionName = %q, want the producing session's", got.SessionName)
	}
	if got.Activity != "modified `collection.go` (3 writes)." {
		t.Errorf("the pre-attribution prefix was not stripped: %q", got.Activity)
	}
	if got.At.IsZero() {
		t.Error("the summary's time was dropped, so its age cannot be shown")
	}
}

// TestLatestEpisodic_TheCallersOwnWorkIsTheCallers: the control for the test
// above, both ways a summary is provably the caller's: its own session ID, and
// the predecessor it came back as.
func TestLatestEpisodic_TheCallersOwnWorkIsTheCallers(t *testing.T) {
	t.Run("its own session ID", func(t *testing.T) {
		s, ws := episodicSession(t)
		recordEpisodic(t, stats.Episodic{Workspace: ws, SessionID: s.sessionID(), Summary: "modified `a.go` (1 write).", GeneratedAt: time.Now()})
		if got, ok := s.latestEpisodic(context.Background(), ws); !ok || !got.Mine {
			t.Fatalf("the caller's own summary was not attributed to it: ok=%v %+v", ok, got)
		}
	})
	t.Run("a predecessor it provably resumed", func(t *testing.T) {
		s, ws := episodicSession(t)
		s.mutate(func(v *sessionView) { v.inheritedSessionIDs = []string{"predecessor-id"} })
		recordEpisodic(t, stats.Episodic{Workspace: ws, SessionID: "predecessor-id", Summary: "modified `a.go` (1 write).", GeneratedAt: time.Now()})
		if got, ok := s.latestEpisodic(context.Background(), ws); !ok || !got.Mine {
			t.Fatalf("the resumed predecessor's summary was not attributed to the caller: ok=%v %+v", ok, got)
		}
	})
	t.Run("an empty producer ID is nobody's, even to a caller with no ID", func(t *testing.T) {
		// An unattributable call on a connection several agents share (a Desktop
		// chat that declared nothing) has no identity: its session ID is "", the
		// same as a row's that has no producer.
		s := newIdentitySession(t)
		s.recordLogicalAgentCall("conv")
		s.recordLogicalAgentCall("conv/agent-1")
		anon := stampedCtx("")
		if id := s.sessionIDFor(anon); id != "" {
			t.Fatalf("control: the anonymous caller has session ID %q, so this case would not test the guard", id)
		}
		if s.ownsEpisodic(anon, "") {
			t.Fatal("a summary with no producer ID was attributed to a caller with no ID")
		}
	})
}

// TestOwnsEpisodic_OnASharedConnection: a summary is recorded under the
// CONNECTION's session ID, so on a connection several agents share, "yours" has
// to be decided on each caller's own identity. Reading the connection-level
// identity instead would hand a subagent its parent's summary, and the
// predecessor its parent resumed, as its own.
func TestOwnsEpisodic_OnASharedConnection(t *testing.T) {
	s := newIdentitySession(t)
	session.SetExternalID(s.sessionID(), "conv")
	s.inheritSessionID("pred-1")
	s.recordLogicalAgentCall("conv")
	s.recordLogicalAgentCall("conv/agent-1")
	connSummary, predSummary := s.sessionID(), "pred-1"

	owner, sub, anon := stampedCtx("conv"), stampedCtx("conv/agent-1"), stampedCtx("")
	// Controls: the subagent has an identity of its own, and the anonymous caller
	// has none, so neither case is decided by an empty ID.
	if id := s.sessionIDFor(sub); id == "" || id == connSummary {
		t.Fatalf("control: the subagent's session ID is %q, want one of its own", id)
	}
	if id := s.sessionIDFor(anon); id != "" {
		t.Fatalf("control: the anonymous caller has session ID %q, want none (a shared connection)", id)
	}

	for _, c := range []struct {
		name     string
		ctx      context.Context
		producer string
		want     bool
	}{
		{"the owner's own summary", owner, connSummary, true},
		{"the predecessor the owner resumed", owner, predSummary, true},
		{"a subagent is not its parent", sub, connSummary, false},
		{"a subagent did not resume its parent's predecessor", sub, predSummary, false},
		{"an anonymous caller is not the owner", anon, connSummary, false},
		{"an anonymous caller resumed nothing", anon, predSummary, false},
		{"the owner is not told its own connection's unattributed work is its own", owner, s.nobodyAuthor().producer, false},
		{"nor is a conversation told it of its connection", sub, s.nobodyAuthor().producer, false},
	} {
		if got := s.ownsEpisodic(c.ctx, c.producer); got != c.want {
			t.Errorf("%s: ownsEpisodic = %v, want %v", c.name, got, c.want)
		}
	}

	// An owner pinned off the connection's root is listed there under a roster row
	// of its own, so its session ID becomes that row's. Its summaries are still
	// recorded under the CONNECTION's ID, and they are still its own.
	sh := s.shardOf("conv")
	sh.mu.Lock()
	sh.rosterID, sh.rosterName = "owner-row", "owner-row-name"
	sh.mu.Unlock()
	if id := s.sessionIDFor(owner); id != "owner-row" {
		t.Fatalf("control: the owner's session ID is %q, want its roster row's", id)
	}
	if !s.ownsEpisodic(owner, connSummary) {
		t.Error("an owner holding a roster row no longer owns the summary recorded under its connection")
	}
	if s.ownsEpisodic(sub, "owner-row") {
		t.Error("a subagent owns the summary of its parent's roster row")
	}
}

// TestRenderEpisodic_HasNoSubject: the stored text says what was done, not who
// did it, so no reader is addressed as the session that did the work.
func TestRenderEpisodic_HasNoSubject(t *testing.T) {
	got := renderEpisodic([]string{"a.go"}, nil, 0, 1)
	if got != "modified `a.go` (1 write)." {
		t.Errorf("renderEpisodic = %q", got)
	}
	if episodicActivity(got) != got {
		t.Error("a current summary must pass through episodicActivity unchanged")
	}
}
