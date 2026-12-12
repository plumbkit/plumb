package tools

// git_caller_scope.go — the git tool's policy, and the peer intents it warns
// about, are the CALLER's project's.
//
// One connection can carry conversations pinned to different projects. The git
// tool's ctx-less accessors (NewGit's policy, WithProjectPolicy, WithPeerIntents)
// describe the connection's project, so an agent pinned to project B ran git
// under project A's [git] policy — writes, destructive or push allowed because A
// allows them — and was warned about A's peers' intents. WithCallerScope wires
// per-call resolvers that take precedence; a connection with one caller resolves
// them to exactly what the ctx-less accessors return.

import (
	"context"

	"github.com/plumbkit/plumb/internal/collab"
)

// GitCallerScope holds the per-call resolvers. Each is optional; an unset one
// leaves the ctx-less accessor in force.
type GitCallerScope struct {
	// Policy is the git policy in force for the caller's workspace.
	Policy func(ctx context.Context) GitPolicy
	// Project is the caller's project's captured [git] request, read only to
	// explain a tier refusal.
	Project func(ctx context.Context) ProjectGitStatus
	// Intents reports whether [collab] intents is on for the caller's project.
	Intents func(ctx context.Context) bool
	// CollabStore opens the caller's workspace's collab.db only when it already
	// exists. Its nil is final: no warning, never the connection's store.
	CollabStore func(ctx context.Context) *collab.Store
	// HintBudget is the caller's project's [collab] hint_budget_bytes.
	HintBudget func(ctx context.Context) int
	// IntentAuthor is the ID the caller's own intents are filed under: its
	// mailbox ID, which is what share_intent authors by. The peer-intent warning
	// leaves out the intents filed under it and reports every other. Unset, the
	// caller's session ID stands in, which is the same ID except for the
	// connection's owner while it holds a roster row of its own.
	IntentAuthor func(ctx context.Context) string
}

// WithCallerScope wires the per-call resolvers; see GitCallerScope. Returns the
// receiver for chaining.
func (t *Git) WithCallerScope(s GitCallerScope) *Git {
	t.scope = s
	return t
}

// resolvePolicy is the git policy for the caller in ctx. Unwired, writes are
// allowed and nothing riskier is (the historical default).
func (t *Git) resolvePolicy(ctx context.Context) GitPolicy {
	if t.scope.Policy != nil {
		return t.scope.Policy(ctx)
	}
	if t.policy == nil {
		return GitPolicy{AllowWrites: true}
	}
	return t.policy()
}

// projectGitStatus is the caller's project's captured [git] request.
func (t *Git) projectGitStatus(ctx context.Context) ProjectGitStatus {
	if t.scope.Project != nil {
		return t.scope.Project(ctx)
	}
	if t.projectGit == nil {
		return ProjectGitStatus{}
	}
	return t.projectGit()
}

// peerIntentsOn reports whether the repo-intent warning is wired and [collab]
// intents is on for the caller's project.
func (t *Git) peerIntentsOn(ctx context.Context) bool {
	if t.scope.Intents != nil {
		return t.scope.CollabStore != nil && t.scope.Intents(ctx)
	}
	return t.intentsOn != nil && t.collabStore != nil && t.intentsOn()
}

// intentAuthorAt is the ID the caller's own intents are filed under, so the
// peer-intent warning can tell them from a peer's. "" for a caller with no
// identity of its own, which makes every intent look like a peer's.
func (t *Git) intentAuthorAt(ctx context.Context) string {
	if t.scope.IntentAuthor != nil {
		return t.scope.IntentAuthor(ctx)
	}
	return t.sessionIDAt(ctx)
}

// peerCollabStore is the caller's workspace's collab store, or nil.
func (t *Git) peerCollabStore(ctx context.Context) *collab.Store {
	if t.scope.CollabStore != nil {
		return t.scope.CollabStore(ctx)
	}
	if t.collabStore == nil {
		return nil
	}
	return t.collabStore()
}

// intentWarningBudget returns the caller's project's hint budget, or 0
// (unbounded, matching textfmt.ClampBytes' convention) when none is wired — a
// test double that only sets intentsOn/collabStore, say.
func (t *Git) intentWarningBudget(ctx context.Context) int {
	if t.scope.HintBudget != nil {
		return t.scope.HintBudget(ctx)
	}
	if t.hintBudgetBytes == nil {
		return 0
	}
	return t.hintBudgetBytes()
}
