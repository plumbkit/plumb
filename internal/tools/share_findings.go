package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/plumbkit/plumb/internal/memory"
)

// ShareFindings is the share_findings MCP tool: a session flushes what it has
// learned into a durable, generated memory RIGHT NOW, instead of waiting for the
// idle episodic pipeline to fire. It rides that same pipeline end-to-end (redact
// → provenance stamp → markdown under .plumb/memories/ → FTS index →
// generated_memory_keep retention), so the finding is instantly discoverable by
// peers through every existing channel — search_memories, workspace_search,
// relevant_memories, hint injection, and the next session_start. Gated on
// [collab] knowledge_handoff; refused with a clear error when the flag is off.
//
// The finding is agent-authored GENERATED content — lower confidence than a
// user-written memory, provenance-stamped as such, and it never displaces a
// user memory in a capped hint slot.
//
// Concurrency: Execute is safe for concurrent use — it holds no state of its own
// and defers persistence to the memory store (per-file locked) and its FTS index.
type ShareFindings struct{ deps ShareFindingsDeps }

// ShareFindingsDeps bundles the share_findings dependencies. Unlike the phase-2
// collab tools it does not touch collab.db — it reuses the memory pipeline, so it
// takes the connection's live memory index and resolved generated-memory
// retention count rather than the collab store.
type ShareFindingsDeps struct {
	// Workspace returns the connection's pinned workspace root ("" pre-attach).
	Workspace func() string
	// SessionID is this session's stable ID — the provenance author and the seed
	// for the memory's distinguishing name suffix. An accessor, so an adopted ID
	// is seen live.
	SessionID func() string
	// Policy returns the resolved [collab] snapshot; KnowledgeHandoff gates the tool.
	Policy func() CollabPolicy
	// Index returns the connection's live memory FTS index, or nil when memory
	// indexing is disabled (the write then degrades to a plain markdown memory,
	// still discoverable by session_start and grep — the index is rebuildable).
	Index func() *memory.Index
	// GeneratedMemoryKeep returns the resolved [memory] generated_memory_keep, the
	// shared retention cap this finding counts against alongside episodic summaries.
	GeneratedMemoryKeep func() int

	// The per-call resolvers below answer for the CALLER — the logical agent in
	// ctx — and, when wired, are final: their "" or zero is the answer, never a
	// cue to consult the connection-level field above. One connection can carry
	// conversations pinned to different projects, and the ctx-less fields
	// describe the connection's: a finding shared by an agent in project B was
	// written into project A's memories, under A's [collab] consent.
	//
	// WorkspaceFor is the caller's workspace ("" refuses, naming session_start).
	WorkspaceFor WorkspaceFn
	// SessionIDFor is the caller's own session ID, the finding's author.
	SessionIDFor func(ctx context.Context) string
	// PolicyFor is the caller's project's [collab] snapshot.
	PolicyFor func(ctx context.Context) CollabPolicy
	// GeneratedMemoryKeepFor is the caller's project's generated_memory_keep.
	GeneratedMemoryKeepFor func(ctx context.Context) int
}

// shareFindingsCall is ShareFindingsDeps resolved for one caller.
type shareFindingsCall struct {
	ws        string
	sessionID string
	policy    CollabPolicy
	keep      func() int
	index     *memory.Index
}

// forCall resolves the deps for the caller in ctx. The memory index is
// root-checked: the connection's index is used only when it is the index of the
// caller's workspace, and otherwise the finding is written as a plain markdown
// memory, which the caller's own index picks up when it next syncs.
func (d ShareFindingsDeps) forCall(ctx context.Context) shareFindingsCall {
	c := shareFindingsCall{sessionID: d.sessionID(), keep: d.GeneratedMemoryKeep}
	if d.WorkspaceFor != nil {
		c.ws = d.WorkspaceFor(ctx)
	} else if d.Workspace != nil {
		c.ws = d.Workspace()
	}
	if d.SessionIDFor != nil {
		c.sessionID = d.SessionIDFor(ctx)
	}
	switch {
	case d.PolicyFor != nil:
		c.policy = d.PolicyFor(ctx)
	case d.Policy != nil:
		c.policy = d.Policy()
	}
	if d.GeneratedMemoryKeepFor != nil {
		c.keep = func() int { return d.GeneratedMemoryKeepFor(ctx) }
	}
	if c.keep == nil {
		c.keep = func() int { return 0 }
	}
	c.index = resolveMemoryIndex(d.Index, c.ws)
	return c
}

// sessionID returns the session ID, or "" when unwired.
func (d ShareFindingsDeps) sessionID() string {
	if d.SessionID == nil {
		return ""
	}
	return d.SessionID()
}

// NewShareFindings constructs the share_findings tool.
func NewShareFindings(deps ShareFindingsDeps) *ShareFindings { return &ShareFindings{deps: deps} }

func (*ShareFindings) Name() string { return "share_findings" }

func (*ShareFindings) Description() string {
	return "Hand what you just learned (a subsystem mapped, a gotcha pinned) to peers on this workspace now, as a durable searchable memory, instead of waiting for the idle summary. Secret-scrubbed, stamped with your session and date, indexed, and found through search_memories, workspace_search, relevant_memories, hints and session_start. Labelled agent-generated: lower confidence than a user memory, never displacing one, and subject to [memory] generated_memory_keep. You supply the text. Requires [collab] knowledge_handoff; per-workspace."
}

func (*ShareFindings) InputSchema() json.RawMessage {
	return json.RawMessage(`{
  "type": "object",
  "properties": {
    "summary": {
      "type": "string",
      "description": "One- or two-line headline of the finding; the indexed memory body."
    },
    "description": {
      "type": "string",
      "description": "Longer detail, appended below the summary."
    },
    "paths": {
      "type": "array",
      "items": { "type": "string" },
      "description": "Workspace-relative globs the finding is about; routes it to those files in relevant_memories and hints."
    }
  },
  "required": ["summary"],
  "additionalProperties": false
}`)
}

type shareFindingsArgs struct {
	Summary     string   `json:"summary"`
	Description string   `json:"description"`
	Paths       []string `json:"paths"`
}

func parseShareFindingsArgs(raw json.RawMessage) (shareFindingsArgs, error) {
	var a shareFindingsArgs
	if err := json.Unmarshal(raw, &a); err != nil {
		return a, fmt.Errorf("share_findings: %w", err)
	}
	if strings.TrimSpace(a.Summary) == "" {
		return a, badArgument(errors.New("share_findings: summary is required"))
	}
	return a, nil
}

func (t *ShareFindings) Execute(ctx context.Context, raw json.RawMessage) (string, error) {
	args, err := parseShareFindingsArgs(raw)
	if err != nil {
		return "", err
	}
	c := t.deps.forCall(ctx)
	if c.ws == "" {
		return noWorkspaceRefusal, nil
	}
	if !c.policy.KnowledgeHandoff {
		return "share_findings is disabled — set [collab] knowledge_handoff = true (globally or in " +
			"this workspace's .plumb/config.toml) to hand findings to peers.", nil
	}
	if refusal := unregisteredSessionRefusal("share_findings", c.sessionID); refusal != "" {
		return refusal, nil
	}
	return t.run(c, args)
}

func (*ShareFindings) run(c shareFindingsCall, args shareFindingsArgs) (string, error) {
	ws := c.ws
	body, redacted := shareFindingsBody(args.Summary, args.Description)
	now := time.Now().UTC()
	// Nanosecond component keeps the name unique when one session shares two
	// findings inside the same wall-clock second (e.g. two batched calls in a
	// single turn) — the store overwrites on name collision, so a second-
	// resolution timestamp alone would silently clobber the first finding.
	name := fmt.Sprintf("finding-%s-%09d-%s", now.Format("20060102-150405"), now.Nanosecond(), shortSessionSuffix(c.sessionID))
	ix := c.index
	// WriteGenerated redacts again before persistence (idempotent) — the belt-and-
	// braces guarantee no agent-supplied secret reaches durable storage.
	err := memory.WriteGenerated(ix, ws, name, "Shared finding (agent-generated)", body, memory.Provenance{
		Confidence:    memory.ConfidenceGenerated,
		SourceSession: c.sessionID,
		SourcePaths:   args.Paths,
		CreatedAt:     now,
	})
	if err != nil {
		return "", fmt.Errorf("share_findings: %w", err)
	}
	if _, err := memory.PruneGeneratedEpisodic(ix, ws, c.keep()); err != nil {
		// Non-fatal: the finding is already persisted; a failed prune only means the
		// retention pool is briefly over cap and will be trimmed on the next write.
		slog.Warn("share_findings: generated-memory prune failed", "err", err)
	}
	return formatFindingResult(name, args.Paths, redacted), nil
}

// shareFindingsBody assembles the memory body from the summary and optional
// description and reports whether redaction scrubbed anything (so the reply can
// note it). The persisted body is redacted again by WriteGenerated regardless.
func shareFindingsBody(summary, description string) (string, bool) {
	body := strings.TrimSpace(summary)
	if d := strings.TrimSpace(description); d != "" {
		body += "\n\n" + d
	}
	clean, redacted := redactBody(body)
	return clean + "\n", redacted
}

// shortSessionSuffix returns a short, filename-safe suffix from a session ID so a
// finding's name is distinguishable per session, mirroring the episodic naming.
func shortSessionSuffix(id string) string {
	if len(id) > 8 {
		return id[:8]
	}
	if id == "" {
		return "session"
	}
	return id
}

func formatFindingResult(name string, globs []string, redacted bool) string {
	var sb strings.Builder
	sb.WriteString("Finding shared as a generated memory (agent-authored; discoverable by peers now).\n")
	fmt.Fprintf(&sb, "  memory:  %s\n", name)
	if len(globs) > 0 {
		fmt.Fprintf(&sb, "  paths:   %s\n", strings.Join(globs, ", "))
	}
	sb.WriteString("  visible: search_memories, workspace_search, relevant_memories, hints, next session_start\n")
	if redacted {
		sb.WriteString("  note:    a likely secret in the body was redacted before storage.\n")
	}
	return sb.String()
}
