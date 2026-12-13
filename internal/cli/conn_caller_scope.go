package cli

// conn_caller_scope.go — what a tool call reads about the CALLER's project.
//
// One `plumb serve` connection can carry several conversations, each a logical
// agent with a shard and a workspace of its own. The sessionView holds one
// project's state — the connection's: its topology index, its [git] and
// [collab] policy, its memory index. A tool wired to that state answers every
// caller from that one project, so an agent pinned to project B was served
// project A's symbols, ran git under A's policy and filed findings in A's
// memories. The accessors here answer for the caller in ctx instead, and give
// a caller on the connection's own root exactly what the connection holds, so a
// single-conversation connection behaves as it always has.
//
// TestCallerScopedToolWiring (caller_scope_parity_test.go) fails when a
// registered tool is wired to the connection-level accessors these replace.

import (
	"context"
	"path/filepath"

	"github.com/plumbkit/plumb/internal/config"
	"github.com/plumbkit/plumb/internal/mcp"
	"github.com/plumbkit/plumb/internal/paths"
	"github.com/plumbkit/plumb/internal/tools"
	"github.com/plumbkit/plumb/internal/topology"
)

// callerOnConnectionRoot reports whether the call in ctx resolves against the
// connection's own workspace, so connection-level state (its [memory] and
// [collab] snapshots, its pending policy notice) describes the caller's project.
// False for a caller that holds no workspace.
func (s *connSession) callerOnConnectionRoot(ctx context.Context) bool {
	ws := s.workspaceFor(ctx)
	return ws != "" && ws == s.workspace()
}

// topologyStoreFor is the topology index of the caller's workspace: the
// connection's own store for a caller on the connection's root — exactly what
// every topology reader was handed before — and otherwise the store the daemon
// holds open for the caller's root, or one opened on demand for it. A per-agent
// re-pin opens no index by itself, so without the on-demand open an agent pinned
// away from the connection's root saw every topology tool answer "disabled".
// The open is bounded by the pool (maxOpenTopologyStores) and skipped when
// topology is off for that project; nil then degrades the reader to its "no
// index" answer, and it never falls back to the connection's store, which
// describes another project.
func (s *connSession) topologyStoreFor(ctx context.Context) *topology.Store {
	ws := s.workspaceFor(ctx)
	if ws == "" {
		return nil
	}
	if ws == s.workspace() {
		return s.topologyStoreLive()
	}
	root := paths.Canonical(ws)
	// The pool owns an open store for this root, re-tunes one opened under
	// another config (a global reload re-tunes every store to the global one) and
	// opens one on demand. The read-only accessor is the fallback for a nil pool
	// or a disabled project, so a store another path opened is still answered.
	if s.topologyPool != nil {
		if cfg := s.topologyConfigFor(ws); cfg.Enabled {
			if st := s.topologyPool.acquireForCaller(root, cfg); st != nil {
				return st
			}
		}
	}
	return s.topologyStoreForRoot(root)
}

// inConnectionRoot reports whether path names a file of the connection's own
// project, for the per-write hooks that only the connection holds (its quality
// runner, its index's re-index queue). A relative path is already
// connection-relative. This is a question of which project's machinery a file
// belongs to, not an access decision: the boundary policy has made that already.
func (s *connSession) inConnectionRoot(path string) bool {
	root := s.workspace()
	if root == "" {
		return false
	}
	if !filepath.IsAbs(path) {
		return true
	}
	_, inside := paths.WorkspaceRel(root, path)
	return inside
}

// gitPolicyFor is the git policy in force for the caller's workspace.
func (s *connSession) gitPolicyFor(ctx context.Context) tools.GitPolicy {
	p, _ := s.gitPolicyAndStatusFor(ctx)
	return p
}

// projectGitStatusFor is the caller's project's captured [git] request.
func (s *connSession) projectGitStatusFor(ctx context.Context) tools.ProjectGitStatus {
	_, st := s.gitPolicyAndStatusFor(ctx)
	return st
}

// gitPolicyAndStatusFor resolves the caller's git policy and the project [git]
// request it came from in ONE load, so what a refusal says about the policy and
// what the policy is cannot drift apart (the property projectGitStatus keeps for
// the connection). A caller on the root the connection's view was loaded for
// gets that view's snapshot, exactly as before. Any other root is resolved from
// disk under the same trust rules applyProjectConfig uses: an unreadable config
// yields the GLOBAL [git] block, never the connection project's grants. A
// caller holding no workspace on an attached connection gets no git grants at
// all; the git tool then refuses it on the workspace it does not have.
func (s *connSession) gitPolicyAndStatusFor(ctx context.Context) (tools.GitPolicy, tools.ProjectGitStatus) {
	ws := s.workspaceFor(ctx)
	v := s.view()
	if ws == "" {
		if v.acquiredRoot != "" {
			return tools.GitPolicy{}, tools.ProjectGitStatus{}
		}
		return gitPolicyFrom(v.git), v.projectGit
	}
	if onConfigRoot(&v, ws) {
		return gitPolicyFrom(v.git), v.projectGit
	}
	cfg, policy, err := config.LoadProjectWithPolicy(s.store.Current(), ws)
	status := projectGitStatusOf(policy)
	if err != nil {
		s.log().Warn("git: agent project config unreadable; global [git] policy in force", "workspace", ws, "err", err)
		status = tools.ProjectGitStatus{Unreadable: true}
	}
	status.Workspace = ws
	return gitPolicyFrom(cfg.Git), status
}

// gitCallerScope wires the git tool to the caller's project.
func (s *connSession) gitCallerScope() tools.GitCallerScope {
	return tools.GitCallerScope{
		Policy:      s.gitPolicyFor,
		Project:     s.projectGitStatusFor,
		Intents:     func(ctx context.Context) bool { return s.collabPolicyFor(ctx).Intents },
		CollabStore: s.collabStoreIfExistsFor,
		HintBudget:  func(ctx context.Context) int { return s.collabPolicyFor(ctx).HintBudgetBytes },
		// The mailbox ID, not the session ID: share_intent files an intent under
		// the mailbox ID (collabDeps), and the two differ for the connection's owner
		// while it holds a roster row of its own, when its session ID is the row's
		// and its intents are filed under the connection's.
		IntentAuthor: s.mailboxIDFor,
	}
}

// sessionStartCallerScope wires session_start to the caller's project.
func (s *connSession) sessionStartCallerScope() tools.SessionCallerScope {
	return tools.SessionCallerScope{
		OnConnectionRoot: s.callerOnConnectionRoot,
		GitPolicy:        s.gitPolicyFor,
		ProjectGit:       s.projectGitStatusFor,
		Collab: func(ctx context.Context) (bool, int) {
			p := s.collabPolicyFor(ctx)
			return p.PeerAwareness, p.HintBudgetBytes
		},
	}
}

// onConfigRoot reports whether ws is the root the connection's view holds the
// project config of, so its snapshot is ws's own. It keys on configRoot, the
// root the view's config blocks were LOADED for, never on acquiredRoot, which is
// published first: a first attach sets the pin and then applies the project
// config, exactly as a re-pin does, and a call in that gap would otherwise be
// handed the global blocks (the view's seed) as ws's own, so a project's
// `strict` or `block_dirty_writes` would not hold for it. A call off the config
// root loads ws from disk instead, which is the answer the apply is about to
// publish.
func onConfigRoot(v *sessionView, ws string) bool {
	return ws != "" && ws == v.configRoot
}

// generatedMemoryKeepFor is the caller's project's [memory]
// generated_memory_keep, the retention cap a shared finding counts against in
// that project's memories. An unreadable project config yields the global value.
func (s *connSession) generatedMemoryKeepFor(ctx context.Context) int {
	ws := s.workspaceFor(ctx)
	v := s.view()
	if ws == "" || onConfigRoot(&v, ws) {
		return v.memory.GeneratedMemoryKeep
	}
	base := s.store.Current()
	cfg, err := config.LoadProject(base, ws)
	if err != nil {
		return base.Memory.GeneratedMemoryKeep
	}
	return cfg.Memory.GeneratedMemoryKeep
}

// shareFindingsDeps wires share_findings to the caller: its workspace, its own
// session as the finding's author, its project's [collab] consent and
// retention cap. The connection's memory index is passed for a caller on the
// connection's root only; share_findings root-checks it either way.
func (s *connSession) shareFindingsDeps() tools.ShareFindingsDeps {
	return tools.ShareFindingsDeps{
		WorkspaceFor:           s.workspaceFor,
		SessionIDFor:           s.sessionIDFor,
		PolicyFor:              s.collabPolicyFor,
		Index:                  s.memoryIndexLive,
		GeneratedMemoryKeepFor: s.generatedMemoryKeepFor,
	}
}

// requestWorkspaceFor is the workspace MCP resources and prompts answer from.
// resources/list, resources/read and prompts/get carry no per-call identity, so
// on a connection shared by several conversations an unattributed request
// cannot be told apart from any of them: it gets "" — no memories, no
// context.md, no workspace named in a prompt — rather than the connection's
// project, which is one conversation's and not necessarily the asker's. On a
// connection one conversation holds, and for a request that does carry an
// identity, it is the caller's workspace exactly as the tools resolve it.
func (s *connSession) requestWorkspaceFor(ctx context.Context) string {
	if mcp.LogicalAgentFromCtx(ctx) == "" && s.logicalAgents.sharedWith("") {
		return ""
	}
	return s.workspaceFor(ctx)
}
