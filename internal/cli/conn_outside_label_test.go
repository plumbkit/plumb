package cli

// conn_outside_label_test.go — the "read-only — outside the workspace" label a
// read carries names a root of the CALLING agent's policy, not the connection's.
// The label is advisory and returns no content, but it states which roots the
// caller may read, so a subagent must not learn the owner's, nor lose its own.

import (
	"path/filepath"
	"testing"

	"github.com/plumbkit/plumb/internal/testkit"
	"github.com/plumbkit/plumb/internal/tools"
)

func TestOutsideWorkspaceLabel_NamesTheCallersOwnRoots(t *testing.T) {
	store, ss := newOriginStore(t)
	s := newPersistSession(t, store, ss, "proxy-outside-label")
	t.Cleanup(s.close)

	rootA, rootB := testkit.TempDir(t), testkit.TempDir(t)
	agentCtx := pinSharedConnection(t, s, rootA, rootB)

	// Each side has a read-only root the other does not: the connection (the
	// owner's pin) one named for A, the subagent's shard one named for B.
	depA, depB := testkit.TempDir(t), testkit.TempDir(t)
	policy := func(root, dep string) *tools.PathPolicy {
		return tools.NewPathPolicy(root, []tools.AllowedRoot{
			{Path: root, Access: tools.AccessReadWrite, Label: "workspace"},
			{Path: dep, Access: tools.AccessRead, Label: "read-root"},
		})
	}
	s.mutate(func(v *sessionView) { v.policy = policy(rootA, depA) })
	s.shardsMu.Lock()
	sh := s.shards["agent-A"]
	s.shardsMu.Unlock()
	if sh == nil {
		t.Fatal("precondition: the subagent has no shard")
	}
	sh.mu.Lock()
	sh.policy = policy(rootB, depB)
	sh.mu.Unlock()

	owner := t.Context()
	for _, tc := range []struct {
		name string
		ctx  func() (label string)
		want string
	}{
		// Positive controls: each side labels its OWN read-only root.
		{"the owner's own read root", func() string { return s.outsideWorkspaceLabelFor(owner, filepath.Join(depA, "x.go")) }, "read-root"},
		{"the subagent's own read root", func() string { return s.outsideWorkspaceLabelFor(agentCtx, filepath.Join(depB, "x.go")) }, "read-root"},
		// The defect: the connection's policy answered for everyone.
		{"the owner's root, asked by the subagent", func() string { return s.outsideWorkspaceLabelFor(agentCtx, filepath.Join(depA, "x.go")) }, ""},
		{"the subagent's root, asked by the owner", func() string { return s.outsideWorkspaceLabelFor(owner, filepath.Join(depB, "x.go")) }, ""},
		// A path inside the caller's workspace is never labelled outside it.
		{"the subagent's own workspace", func() string { return s.outsideWorkspaceLabelFor(agentCtx, filepath.Join(rootB, "x.go")) }, ""},
	} {
		if got := tc.ctx(); got != tc.want {
			t.Errorf("%s: label = %q, want %q", tc.name, got, tc.want)
		}
	}
}
