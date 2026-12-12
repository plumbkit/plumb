package stats

import (
	"strings"
	"sync"
	"testing"
	"time"
)

// TestEpisodic_ConcurrentReadDuringWrite pins that the now-unlocked episodic
// reads run safely against the d.mu-guarded writer. Most valuable under -race:
// it must report no data race and no error (database/sql + SetMaxOpenConns(1)
// serialises the connection; the dropped read lock was pure overhead).
func TestEpisodic_ConcurrentReadDuringWrite(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	db, err := Open()
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer db.Close()

	now := time.Now()
	if err := db.recordEpisodic(Episodic{Workspace: "/ws", SessionID: "s1", GeneratedAt: now, Summary: "seed"}); err != nil {
		t.Fatalf("seed episodic: %v", err)
	}
	if err := db.Record(Call{Workspace: "/ws", SessionID: "s1", Tool: "read_file", CalledAt: now, Success: true}); err != nil {
		t.Fatalf("seed call: %v", err)
	}

	const iters = 100
	var wg sync.WaitGroup
	wg.Add(3)

	go func() { // writer — takes d.mu
		defer wg.Done()
		for i := range iters {
			_ = db.recordEpisodic(Episodic{Workspace: "/ws", SessionID: "s1", GeneratedAt: now.Add(time.Duration(i) * time.Millisecond), Summary: "w"})
		}
	}()
	go func() { // reader — LatestEpisodic, no mutex
		defer wg.Done()
		for range iters {
			if _, _, err := db.LatestEpisodic("/ws", ""); err != nil {
				t.Errorf("LatestEpisodic: %v", err)
				return
			}
		}
	}()
	go func() { // reader — ToolCallsForSession, no mutex
		defer wg.Done()
		for range iters {
			if _, err := db.ToolCallsForSession("/ws", "s1", now.Add(-time.Hour)); err != nil {
				t.Errorf("ToolCallsForSession: %v", err)
				return
			}
		}
	}()
	wg.Wait()
}

func TestEpisodic_RecordAndLatest(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	db, err := Open()
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer db.Close()

	base := Episodic{
		Workspace: "/ws", SessionID: "s1", SessionName: "swift",
		GeneratedAt: time.UnixMilli(1000), Summary: "did stuff",
		TouchedFiles: []string{"a.go", "b.go"}, ReadCount: 3, WriteCount: 2,
	}
	if err := db.recordEpisodic(base); err != nil {
		t.Fatalf("recordEpisodic: %v", err)
	}
	newer := base
	newer.Summary = "newer summary"
	newer.GeneratedAt = time.UnixMilli(2000)
	if err := db.recordEpisodic(newer); err != nil {
		t.Fatalf("recordEpisodic newer: %v", err)
	}

	got, ok, err := db.LatestEpisodic("/ws", "")
	if err != nil || !ok {
		t.Fatalf("LatestEpisodic ok=%v err=%v", ok, err)
	}
	if got.Summary != "newer summary" {
		t.Errorf("want newest summary, got %q", got.Summary)
	}
	if len(got.TouchedFiles) != 2 {
		t.Errorf("touched files not round-tripped: %v", got.TouchedFiles)
	}
	// Workspace partitioning: another workspace must not see /ws's summary.
	if _, ok, _ := db.LatestEpisodic("/other", ""); ok {
		t.Error("episodic summary leaked across workspaces")
	}
}

// openEpisodicDB is a fresh stats database for the episodic tests below.
func openEpisodicDB(t *testing.T) *DB {
	t.Helper()
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	db, err := Open()
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(db.Close)
	return db
}

// Several agents on a connection each leave a summary under their own ID, and an
// agent reads back its own: not the newest of them all, which is whichever agent
// idled last.
func TestLatestEpisodicBy_IsTheProducersOwn(t *testing.T) {
	db := openEpisodicDB(t)
	record := func(producer, summary string, at int64, ns string) {
		t.Helper()
		e := Episodic{Namespace: ns, Workspace: "/ws", SessionID: producer, Summary: summary, GeneratedAt: time.UnixMilli(at)}
		if err := db.recordEpisodic(e); err != nil {
			t.Fatalf("recordEpisodic: %v", err)
		}
	}
	record("owner", "owner old", 1000, "")
	record("owner", "owner new", 2000, "")
	record("peer", "peer newest", 3000, "")
	record("", "unattributed newest", 4000, "")
	record("owner", "owner in a namespace", 5000, "ns")

	cases := []struct {
		name      string
		producers []string
		want      string // "" means none
	}{
		{"the producer's own newest, not the newest overall", []string{"owner"}, "owner new"},
		{"any of the agent's IDs, the newest of them", []string{"stale-alias", "owner", "peer"}, "peer newest"},
		{"an ID nobody recorded under", []string{"stranger"}, ""},
		{"a blank ID is nobody's, so it claims no unattributed summary", []string{""}, ""},
		{"a blank ID beside a real one is dropped", []string{"", "owner"}, "owner new"},
		{"no IDs at all", nil, ""},
	}
	for _, c := range cases {
		got, ok, err := db.LatestEpisodicBy("/ws", "", c.producers)
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if c.want == "" {
			if ok {
				t.Errorf("%s: got %q, want none", c.name, got.Summary)
			}
			continue
		}
		if !ok || got.Summary != c.want {
			t.Errorf("%s: got %q (ok=%v), want %q", c.name, got.Summary, ok, c.want)
		}
	}

	// A namespace sees only its own, and another workspace none of them.
	if got, ok, _ := db.LatestEpisodicBy("/ws", "ns", []string{"owner"}); !ok || got.Summary != "owner in a namespace" {
		t.Errorf("namespace ns: got %q (ok=%v)", got.Summary, ok)
	}
	if _, ok, _ := db.LatestEpisodicBy("/other", "", []string{"owner"}); ok {
		t.Error("a producer's summary leaked into another workspace")
	}
	// The caller's slice is its own: dropping the blank must not rewrite it.
	ids := []string{"", "owner"}
	_, _, _ = db.LatestEpisodicBy("/ws", "", ids)
	if ids[0] != "" || ids[1] != "owner" {
		t.Errorf("LatestEpisodicBy rewrote its argument: %q", ids)
	}
}

// Whether an author has been summarised since is asked of its own summaries only,
// and of the author nobody can claim too: the question is not who may read it.
func TestLastEpisodicAt(t *testing.T) {
	db := openEpisodicDB(t)
	for _, e := range []Episodic{
		{Workspace: "/ws", SessionID: "owner", GeneratedAt: time.UnixMilli(1000), Summary: "old"},
		{Workspace: "/ws", SessionID: "owner", GeneratedAt: time.UnixMilli(2000), Summary: "new"},
		{Workspace: "/ws", SessionID: "peer", GeneratedAt: time.UnixMilli(9000), Summary: "peer"},
		{Workspace: "/ws", SessionID: "", GeneratedAt: time.UnixMilli(4000), Summary: "nobody's"},
		{Workspace: "/ws", Namespace: "ns", SessionID: "owner", GeneratedAt: time.UnixMilli(7000), Summary: "ns"},
		{Workspace: "/other", SessionID: "owner", GeneratedAt: time.UnixMilli(8000), Summary: "other ws"},
	} {
		if err := db.recordEpisodic(e); err != nil {
			t.Fatalf("recordEpisodic: %v", err)
		}
	}
	for _, c := range []struct {
		name                  string
		workspace, ns, author string
		want                  int64 // 0 means none
	}{
		{"the author's newest, not another's newer", "/ws", "", "owner", 2000},
		{"the unclaimable author is asked after like any other", "/ws", "", "", 4000},
		{"an author with no summary", "/ws", "", "stranger", 0},
		{"a namespace sees its own", "/ws", "ns", "owner", 7000},
		{"another workspace sees its own", "/other", "", "owner", 8000},
		{"no workspace", "", "", "owner", 0},
	} {
		got, ok, err := db.LastEpisodicAt(c.workspace, c.ns, c.author)
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if c.want == 0 {
			if ok {
				t.Errorf("%s: got %v, want none", c.name, got)
			}
			continue
		}
		if !ok || got.UnixMilli() != c.want {
			t.Errorf("%s: got %v (ok=%v), want %d ms", c.name, got, ok, c.want)
		}
	}
}

// queryPlan is the EXPLAIN QUERY PLAN of query, one line per step.
func queryPlan(t *testing.T, db *DB, query string, args ...any) string {
	t.Helper()
	rows, err := db.db.Query("EXPLAIN QUERY PLAN "+query, args...)
	if err != nil {
		t.Fatalf("explain: %v", err)
	}
	defer rows.Close()
	var plan []string
	for rows.Next() {
		var id, parent, unused int
		var detail string
		if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
			t.Fatal(err)
		}
		plan = append(plan, detail)
	}
	return strings.Join(plan, "\n")
}

// The narrowed query must stay keyed by idx_em_ws, which serves the workspace
// scope and the newest-first order, so a producer filter costs a walk of one
// workspace's summaries rather than a scan of the table and a sort of what it
// keeps; and the connection's first agent call by the connection's own rows.
func TestEpisodicQueries_PlansAreKeyed(t *testing.T) {
	db := openEpisodicDB(t)
	for name, producers := range map[string][]string{"unnarrowed": nil, "narrowed": {"a", "b"}} {
		query, args := latestEpisodicSQL("/ws", "", producers)
		plan := queryPlan(t, db, query, args...)
		if !strings.Contains(plan, "idx_em_ws (workspace=?)") {
			t.Errorf("%s: the plan does not search episodic_memories by workspace:\n%s", name, plan)
		}
		if strings.Contains(plan, "TEMP B-TREE") || strings.Contains(plan, "SCAN episodic_memories") {
			t.Errorf("%s: the plan scans or sorts:\n%s", name, plan)
		}
	}
	plan := queryPlan(t, db, firstAgentCallSQL, "/ws", "s1")
	if !strings.Contains(plan, "idx_tc_ws_session (workspace=? AND session_id=?)") || strings.Contains(plan, "SCAN tool_calls") {
		t.Errorf("first agent call is not keyed by the connection:\n%s", plan)
	}
}

// A connection records every agent's calls under one session ID, so the summary
// generator needs each call's agent to split them.
func TestToolCallsForSession_CarriesTheAgent(t *testing.T) {
	db := openEpisodicDB(t)
	now := time.Now()
	for _, agent := range []string{"", "conv", "conv-2/agent-1"} {
		if err := db.Record(Call{Workspace: "/ws", SessionID: "s1", Tool: "edit_file", CalledAt: now, Success: true, LogicalAgent: agent}); err != nil {
			t.Fatalf("Record: %v", err)
		}
	}
	calls, err := db.ToolCallsForSession("/ws", "s1", now.Add(-time.Hour))
	if err != nil || len(calls) != 3 {
		t.Fatalf("ToolCallsForSession: %d calls, %v", len(calls), err)
	}
	seen := map[string]bool{}
	for _, c := range calls {
		seen[c.LogicalAgent] = true
	}
	for _, agent := range []string{"", "conv", "conv-2/agent-1"} {
		if !seen[agent] {
			t.Errorf("the call by agent %q lost its agent: %v", agent, seen)
		}
	}
}

// FirstAgentCallAt is when a connection turned shared: the first row that names an
// agent, in the connection's own session and workspace, however old.
func TestFirstAgentCallAt(t *testing.T) {
	db := openEpisodicDB(t)
	at := func(sec int64) time.Time { return time.UnixMilli(sec * 1000) }
	for _, c := range []Call{
		{Workspace: "/ws", SessionID: "s1", Tool: "read_file", CalledAt: at(10), Success: true},
		{Workspace: "/ws", SessionID: "s1", Tool: "edit_file", CalledAt: at(40), Success: true, LogicalAgent: "conv-2"},
		{Workspace: "/ws", SessionID: "s1", Tool: "edit_file", CalledAt: at(30), Success: true, LogicalAgent: "conv"},
		{Workspace: "/ws", SessionID: "s2", Tool: "edit_file", CalledAt: at(5), Success: true, LogicalAgent: "conv"},
		{Workspace: "/other", SessionID: "s1", Tool: "edit_file", CalledAt: at(1), Success: true, LogicalAgent: "conv"},
		{Workspace: "/ws", SessionID: "unshared", Tool: "edit_file", CalledAt: at(2), Success: true},
	} {
		if err := db.Record(c); err != nil {
			t.Fatalf("Record: %v", err)
		}
	}
	got, ok, err := db.FirstAgentCallAt("/ws", "s1")
	if err != nil || !ok || !got.Equal(at(30)) {
		t.Errorf("FirstAgentCallAt(s1) = %v ok=%v err=%v, want %v: another session's or workspace's earlier agent call must not count", got, ok, err, at(30))
	}
	if got, ok, err := db.FirstAgentCallAt("/ws", "unshared"); err != nil || ok || !got.IsZero() {
		t.Errorf("a connection that never named an agent: %v ok=%v err=%v, want zero", got, ok, err)
	}
	if _, ok, _ := db.FirstAgentCallAt("/ws", ""); ok {
		t.Error("a blank session matched")
	}
}

func TestToolCallsForSession_Partitioned(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	db, err := Open()
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer db.Close()

	now := time.Now()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(db.Record(Call{Workspace: "/ws", SessionID: "s1", Tool: "edit_file", CalledAt: now, InputJSON: `{"file_path":"/ws/a.go"}`, Success: true}))
	must(db.Record(Call{Workspace: "/ws", SessionID: "s1", Tool: "read_file", CalledAt: now, InputJSON: `{}`, Success: true}))
	must(db.Record(Call{Workspace: "/other", SessionID: "s1", Tool: "edit_file", CalledAt: now, InputJSON: `{}`, Success: true}))

	calls, err := db.ToolCallsForSession("/ws", "s1", now.Add(-time.Hour))
	if err != nil {
		t.Fatalf("ToolCallsForSession: %v", err)
	}
	if len(calls) != 2 {
		t.Fatalf("want 2 calls for /ws, got %d", len(calls))
	}
}
