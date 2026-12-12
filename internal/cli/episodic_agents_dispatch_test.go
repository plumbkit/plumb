package cli

// episodic_agents_dispatch_test.go — a summary of what the real dispatch path
// recorded. The rows here are the ones the after-tool hook writes (attributedAgent
// decides which carry an agent id), not rows a test seeded in the shape it expects.

import (
	"encoding/json"
	"maps"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/plumbkit/plumb/internal/stats"
)

// One conversation and a hook-stamped subagent of it both write a file through the
// tool. The conversation's next session_start is told both, as its own work,
// whether or not the subagent took an identity of its own: it is its conversation's
// work either way, and nothing should file it anywhere else.
func TestSessionStart_AConversationIsToldItsSubagentsWorkAsItsOwn(t *testing.T) {
	for _, tc := range []struct {
		name     string
		holdsRow bool // the subagent called session_start, which gives it a roster row
	}{
		{"a subagent with no identity of its own", false},
		{"a subagent that holds a roster row", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newIdentityWorld(t)
			ws := identityRepo(t)
			c := w.conn("")
			c.s.statsStore = newStatsStore()
			c.start(convA, ws, convA, nil)
			root := c.s.view().acquiredRoot
			subagent := convA + "/agent-1"
			write := func(agent, name string) {
				t.Helper()
				if out, isErr := c.call(agent, "write_file", map[string]any{"file_path": filepath.Join(root, name), "content": "package x\n"}); isErr {
					t.Fatalf("%s's write of %s: %s", agent, name, out)
				}
			}
			write(convA, "before_work.go") // while the conversation is the only agent the connection has seen
			if tc.holdsRow {
				if out, isErr := c.call(subagent, "session_start", map[string]any{"detail": "brief"}); isErr {
					t.Fatalf("the subagent's session_start: %s", out)
				}
				if id := c.s.mailboxIDFor(stampedCtx(subagent)); id == "" || id == c.s.sessionID() {
					t.Fatalf("control: the subagent's mailbox ID is %q, want a roster row of its own", id)
				}
			}
			write(subagent, "sub_work.go") // the second identity: the connection turns shared
			write(convA, "after_work.go")  // once it is shared

			// Controls: the rows are the ones production records, so the connection's own
			// calls before it turned shared carry no agent id and every later one does.
			settle(c.s)
			ro, err := stats.SharedReadOnly()
			if err != nil || ro == nil {
				t.Fatalf("SharedReadOnly: %v", err)
			}
			calls, err := ro.ToolCallsForSession(root, c.s.sessionID(), time.Now().Add(-time.Hour))
			if err != nil {
				t.Fatalf("ToolCallsForSession: %v", err)
			}
			agentOf := map[string]string{}
			for _, call := range calls {
				if call.Tool == "write_file" {
					agentOf[writtenName(call)] = call.LogicalAgent
				}
			}
			want := map[string]string{"before_work.go": "", "sub_work.go": subagent, "after_work.go": convA}
			if !maps.Equal(agentOf, want) {
				t.Fatalf("control: the recorded writes carry the agents %v, want %v", agentOf, want)
			}

			idle(t, c.s)
			block := lastSessionBlock(c.start(convA, "", convA, nil))
			if !strings.Contains(block, "In your last session") || strings.Contains(block, "not you") {
				t.Errorf("the conversation's \"Last session\" is %q, want its own, said to be its own", block)
			}
			for name := range want {
				if !strings.Contains(block, name) {
					t.Errorf("the conversation's \"Last session\" is %q, want %s in it", block, name)
				}
			}
			if tc.holdsRow {
				// The subagent's row is its own, and what it did is not filed under it.
				if got, ok := c.s.latestEpisodic(stampedCtx(subagent), root); ok && got.Mine {
					t.Errorf("the subagent was told its conversation's summary is its own: %+v", got)
				}
			}
		})
	}
}

// writtenName is the base name of the file a recorded write_file call wrote.
func writtenName(c stats.Call) string {
	var args struct {
		Path string `json:"file_path"`
	}
	_ = json.Unmarshal([]byte(c.InputJSON), &args)
	return filepath.Base(args.Path)
}
