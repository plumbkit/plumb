package cli

// topology_roots_test.go — an agent pinned away from the connection's root gets
// its own index opened on demand, instead of every topology reader answering
// "disabled"; the connection's own root is unchanged (control).

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/plumbkit/plumb/internal/config"
	"github.com/plumbkit/plumb/internal/mcp"
)

func TestTopologyStatus_OpensAPinnedAgentsOwnRootOnDemand(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	pool := newTopologyPool(enabledTopologyConfig())
	t.Cleanup(pool.StopAll)
	s := newConnSession(context.Background(), detectTestPool(), pool, config.NewStore(config.Defaults()), nil, nil, newSharedBudgets())
	t.Cleanup(s.close)
	s.daemonCensus = func() string { return testCensusRow }
	srv := mcp.New(mcp.ServerInfo{Name: "test", Version: "0"})
	s.registerAllTools(srv, time.Now())
	tool, ok := srv.Lookup("topology_status")
	if !ok {
		t.Fatal("topology_status is not registered")
	}

	s.recordLogicalAgentAttach("agent-a")
	s.recordLogicalAgentCall("agent-b")
	rootA, rootB := shopWorkspace(t), shopWorkspace(t)
	ctxA := mcp.WithLogicalAgent(context.Background(), "agent-a")
	ctxB := mcp.WithLogicalAgent(context.Background(), "agent-b")
	for ctx, root := range map[context.Context]string{ctxA: rootA, ctxB: rootB} {
		if _, err := s.repinWorkspace(ctx, "file://"+root, "", false, false); err != nil {
			t.Fatal(err)
		}
	}
	if got := pool.storeCount(); got != 0 {
		t.Fatalf("precondition: a re-pin must open no index, %d open", got)
	}

	raw := json.RawMessage(`{}`)
	outB, err := tool.Execute(ctxB, raw)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(outB, "no topology index is available") {
		t.Fatalf("agent B's own root got no index:\n%s", outB)
	}
	if !strings.Contains(outB, rootB) {
		t.Errorf("agent B's report is not labelled with B:\n%s", outB)
	}
	if strings.Contains(outB, rootA) {
		t.Errorf("agent B's report names agent A's root:\n%s", outB)
	}

	outA, err := tool.Execute(ctxA, raw)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(outA, rootA) {
		t.Errorf("agent A's report is not labelled with A:\n%s", outA)
	}
	if strings.Contains(outA, rootB) {
		t.Errorf("agent A's report names agent B's root:\n%s", outA)
	}
	if got := pool.storeCount(); got != 2 {
		t.Errorf("open stores = %d, want one per pinned root", got)
	}
}
