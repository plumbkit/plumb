package cli

import (
	"context"
	"fmt"
	"time"

	"github.com/plumbkit/plumb/internal/collab"
	"github.com/plumbkit/plumb/internal/config"
	"github.com/plumbkit/plumb/internal/session"
	"github.com/plumbkit/plumb/internal/textfmt"
	"github.com/plumbkit/plumb/internal/tools"
)

// conn_collab.go — the connection-side wiring for the phase-2 cross-agent
// sharing tier ([collab] intents/mailbox): the collab.db store accessors (one
// that creates, one that never does), the resolved policy snapshot handed to the
// write tools, the intent-aware write hint, and session-close intent cleanup.
// Everything is advisory (never blocks a write), byte-budgeted, and strictly
// per-workspace.

// collabStoreCreate returns the workspace's collab store, CREATING collab.db on
// first use. Only the intents/mailbox write tools use it — a workspace whose
// flags stay off never gets a collab.db. Nil when no workspace is attached.
func (s *connSession) collabStoreCreate() *collab.Store {
	if s.collabPool == nil {
		return nil
	}
	ws := s.workspace()
	if ws == "" {
		return nil
	}
	return s.nsCollabWrite(s.collabPool.acquire(ws), ws)
}

// collabStoreFor returns the calling agent's workspace collab store, creating it
// on first use.
func (s *connSession) collabStoreFor(ctx context.Context) *collab.Store {
	if s.collabPool == nil {
		return nil
	}
	ws := s.workspaceFor(ctx)
	if ws == "" {
		return nil
	}
	return s.nsCollabWrite(s.collabPool.acquire(ws), ws)
}

// collabStoreIfExists returns the workspace's collab store ONLY when collab.db
// already exists on disk (never creating one), so read/hint/close paths cannot
// materialise a database for a workspace that never used the feature.
func (s *connSession) collabStoreIfExists() *collab.Store {
	if s.collabPool == nil {
		return nil
	}
	ws := s.workspace()
	if ws == "" {
		return nil
	}
	return s.nsCollab(s.collabPool.get(ws))
}

// collabStoreIfExistsFor returns the calling agent's workspace collab store only
// when it already exists on disk.
func (s *connSession) collabStoreIfExistsFor(ctx context.Context) *collab.Store {
	if s.collabPool == nil {
		return nil
	}
	ws := s.workspaceFor(ctx)
	if ws == "" {
		return nil
	}
	return s.nsCollab(s.collabPool.get(ws))
}

// collabStoreReader distinguishes a missing mailbox from a failed open.
func (s *connSession) collabStoreReader(ctx context.Context) (*collab.Store, error) {
	return s.nsCollabResult(s.collabPool.getResult(s.workspaceFor(ctx)))
}

// collabStoreIfExistsForWorkspace returns the collab store for a workspace root
// only when it already exists on disk.
func (s *connSession) collabStoreIfExistsForWorkspace(workspace string) *collab.Store {
	if s.collabPool == nil || workspace == "" {
		return nil
	}
	return s.nsCollab(s.collabPool.get(workspace))
}

// collabPolicy resolves the connection's [collab] intents/mailbox snapshot for
// the write tools, off the lock-free view (no per-call config read).
func (s *connSession) collabPolicy() tools.CollabPolicy {
	return collabPolicyOf(s.collabConfig())
}

// collabPolicyFor belongs to the caller's pinned project. A separately pinned
// shard must never inherit the connection project's mailbox or cross-project
// consent. LoadProjectWithPolicy applies the same trust rules as normal attach.
func (s *connSession) collabPolicyFor(ctx context.Context) tools.CollabPolicy {
	return s.collabPolicyAt(s.workspaceFor(ctx))
}

func (s *connSession) collabPolicyAt(root string) tools.CollabPolicy {
	view := s.view()
	if root == "" {
		return tools.CollabPolicy{}
	}
	if onConfigRoot(&view, root) {
		return collabPolicyOf(view.collab)
	}
	if s.store == nil {
		return tools.CollabPolicy{}
	}
	cfg, _, err := config.LoadProjectWithPolicy(s.store.Current(), root)
	if err != nil {
		s.log().Warn("collab: recipient project config unreadable; mailbox disabled", "workspace", root, "err", err)
		return tools.CollabPolicy{}
	}
	return collabPolicyOf(cfg.Collab)
}

func collabPolicyOf(c config.CollabConfig) tools.CollabPolicy {
	return tools.CollabPolicy{
		Intents:            c.Intents,
		Mailbox:            c.Mailbox,
		KnowledgeHandoff:   c.KnowledgeHandoff,
		IntentTTLMinutes:   c.IntentTTLMinutes,
		HoldMinutes:        c.HoldMinutes,
		NoteTTLMinutes:     c.NoteTTLMinutes,
		KeepDeliveredNotes: c.KeepDeliveredNotes,
		CrossProject:       c.CrossProject,
		MaxExchanges:       c.MaxExchanges,
		ChatBudgetBytes:    c.ChatBudgetBytes,
		MaxWaitSeconds:     c.MaxWaitSeconds,
		PeerAwareness:      c.PeerAwareness,
		HintBudgetBytes:    c.HintBudgetBytes,
	}
}

// collabGlobalCreate returns the daemon-level cross-project store, CREATING it
// on first use. Only the send path calls it, and only for a message already
// known to cross a project boundary.
func (s *connSession) collabGlobalCreate() *collab.Store {
	if s.collabPool == nil {
		return nil
	}
	return s.nsCollab(s.collabPool.acquireGlobal())
}

// collabGlobalIfExists returns the daemon-level cross-project store only when it
// already exists, so delivery never creates it.
func (s *connSession) collabGlobalIfExists() *collab.Store {
	if s.collabPool == nil {
		return nil
	}
	return s.nsCollab(s.collabPool.getGlobal())
}

// daemonWideConversationsFetchLimit is how many daemon-wide conversations a
// dashboard may ask for. It is a small, fixed cap rather than a caller-chosen
// one: this is a display surface (TUI/web dashboards), not a paginated
// listing, and every candidate costs one extra ConversationWorkspaces query.
const daemonWideConversationsFetchLimit = 8

// targetAllowsCrossProject reports whether the named workspace — which is NOT
// necessarily this connection's own pinned workspace — has opted in to
// [collab] cross_project, with no live connection to that project required.
// It serves two callers with the same question:
//
//   - leave_note's RECIPIENT consent check (via collabDeps), which refuses a
//     cross-project send the addressee would never read;
//   - the daemon-wide dashboards (see daemonWideConversations), which have no
//     single recipient to ask and so must resolve the opt-in per participating
//     workspace rather than off the cached per-connection config snapshot.
//
// Thin wrapper: config.TargetAllowsCrossProject does the actual LoadProject +
// `plumb trust` resolution (an untrusted project's own config.toml cannot
// grant itself the channel), and fails closed on every shape of "cannot
// determine consent" — an unresolvable workspace, or a config that will not
// load. Consent must be affirmatively readable; the alternative is a send
// accepted and reported successful while the recipient silently never reads
// it, or a conversation displayed on the strength of participants nobody
// could place.
func (s *connSession) targetAllowsCrossProject(workspace string) bool {
	return config.TargetAllowsCrossProject(s.store.Current(), workspace)
}

// daemonWideConversations returns live conversations from the daemon-level
// store, filtered to those where EVERY participating workspace has opted in
// to [collab] cross_project — the daemon dashboards have no single recipient
// to ask consent of, so consent must be unanimous among everyone in the
// thread (see collab.(*Store).FilterDaemonWideConversations for the "any one"
// vs "none at all" reasoning). Read-only: never creates the global store, and
// answers nothing when it does not already exist.
func (s *connSession) daemonWideConversations(ctx context.Context) ([]collab.ConversationSummary, error) {
	g := s.collabGlobalIfExists()
	if g == nil {
		return nil, nil
	}
	return g.FilterDaemonWideConversations(ctx, time.Now(), daemonWideConversationsFetchLimit, s.targetAllowsCrossProject)
}

// resolvePeer reports the live session answering to a name: the workspace it is
// pinned to (which decides whether a message stays in this workspace's collab.db
// or crosses into the daemon-level store) and its stable session ID (which binds
// the message to that session alone).
//
// A name that matches no live session is reported as not found, and the caller
// then treats the message as same-project, unbound — addressing a peer that has
// not connected yet is a legitimate thing to do. So is a name matching SEVERAL
// live sessions: Register and Rename refuse a name a live session already holds,
// so it should not happen, but binding to a guess when it does would deliver the
// message to the wrong agent while telling the sender it reached the right one.
// Matching is exact, as delivery is; the uniqueness check is case-insensitive
// and so can only be stricter.
func (s *connSession) resolvePeer(name string) (tools.PeerSession, bool) {
	if name == "" {
		return tools.PeerSession{}, false
	}
	all, err := session.List()
	if err != nil {
		return tools.PeerSession{}, false
	}
	// Mail is addressed only inside the sender's namespace.
	all = session.InNamespace(all, s.view().namespace)
	var found tools.PeerSession
	matches := 0
	for _, p := range all {
		if p.Name == name {
			// The mailbox identity, not the row's ID: an owner listed under a row
			// of its own at this root claims under its connection's ID.
			found = tools.PeerSession{Workspace: p.Folder, ID: p.MailboxIdentity()}
			matches++
		}
	}
	if matches != 1 {
		return tools.PeerSession{}, false
	}
	return found, true
}

// collabDeps bundles everything the mailbox tools need. Note the deliberate
// asymmetry between the create and if-exists accessors: only a send may bring a
// database into existence, so every read path is wired to the if-exists variant.
//
// Only the per-call accessors are wired. The connection-level ones (Workspace,
// SessionName, SessionID, Policy, Store, StoreIfExists) describe the
// CONNECTION's project and identity, which on a shared serve belong to another
// conversation; a caller-blind fallback to them is how a caller with no
// workspace of its own had its intents and notes filed in that project.
func (s *connSession) collabDeps() tools.CollabDeps {
	return tools.CollabDeps{
		WorkspaceFor:             s.workspaceFor,
		SessionNameFor:           s.sessionNameFor,
		SessionIDFor:             s.mailboxIDFor,
		PolicyFor:                s.collabPolicyFor,
		InboxFor:                 s.inboxFor,
		StoreFor:                 s.collabStoreFor,
		StoreIfExistsFor:         s.collabStoreIfExistsFor,
		GlobalStore:              s.collabGlobalCreate,
		GlobalStoreIfExists:      s.collabGlobalIfExists,
		StoreReader:              s.collabStoreReader,
		GlobalStoreReader:        s.nsGlobalReader,
		Notifier:                 s.collabPool.notifier(),
		ResolvePeer:              s.resolvePeer,
		RecordUnended:            session.RecordUnended,
		InheritedSessionIDs:      s.mailboxAliasesFor,
		TargetAllowsCrossProject: s.targetAllowsCrossProject,
	}
}

// The message inbox of the calling agent — its address, its resolved policy, the
// predecessor identities it owns, and the two stores it may read from — is
// inboxFor, in conn_agent_identity.go, because which agent is asking decides
// every field of it.

// intentHintTimeout bounds the collab.db read on the hot enrich path so a slow
// disk never stalls a tool response for the sake of an advisory hint.
const intentHintTimeout = 200 * time.Millisecond

// intentHint returns a bounded "[Peer intent (claim, unverified): …]" block when
// another live session has declared an intent whose path globs match the tool's
// target file. Gated on [collab] intents (read from the per-connection snapshot).
// Advisory only — it never blocks the write. Labelled as an unverified CLAIM,
// distinct from the phase-1 peer-activity hint's observed fact.
func (s *connSession) intentHint(ctx context.Context, args []byte, ws string) string {
	ccfg := s.collabConfig()
	if !ccfg.Intents {
		return ""
	}
	rel := hintRelPath(ws, args)
	if rel == "" {
		return ""
	}
	store := s.collabStoreIfExists()
	if store == nil {
		return ""
	}
	qctx, cancel := context.WithTimeout(s.ctx, intentHintTimeout)
	defer cancel()
	now := time.Now()
	intents, err := store.LiveIntents(qctx, now)
	if err != nil {
		return ""
	}
	// The caller is the identity share_intent files its intents under (its mailbox
	// ID), not the connection's session ID: on a shared connection that is the
	// owner's, so a second agent was hinted about its own intent and not the
	// owner's. It is read without registering a roster row (knownMailboxIDFor): an
	// agent with no row has filed no intent, so every intent is a peer's. And not
	// from the inbox, which has no address for an agent whose row is catching up
	// with a move, and would show it its own claim.
	r, ok := firstPeerIntent(intents, rel, func() string { return s.knownMailboxIDFor(ctx) })
	if !ok {
		return ""
	}
	block := fmt.Sprintf(
		"\n\n[Peer intent (claim, unverified): session %s declared %s: %q. This is advisory.]",
		r.AuthorSession, humaniseSince(now.Sub(r.CreatedAt)), r.Body)
	return textfmt.ClampBytes(block, ccfg.HintBudgetBytes)
}

// firstPeerIntent is the first of intents (newest first) that covers rel and was
// not filed by the caller. self resolves the caller's identity, and is called at
// most once, and only when an intent covers rel: with no intents, or none on this
// path, there is nothing to tell apart and the lookup is not paid for.
func firstPeerIntent(intents []collab.Row, rel string, self func() string) (collab.Row, bool) {
	selfID, resolved := "", false
	for _, r := range intents {
		if !collab.MatchPath(r.PathGlobs, rel) {
			continue
		}
		if !resolved {
			selfID, resolved = self(), true
		}
		if r.AuthorID == selfID { // never hint an agent about its own intent
			continue
		}
		return r, true
	}
	return collab.Row{}, false
}

// clearSessionIntents removes this session's intents when its connection closes —
// an intent must not outlive its session. Notes are left in place (they survive
// their author). Uses the open-if-exists accessor so close never creates a
// collab.db; best-effort and time-bounded.
func (s *connSession) clearSessionIntents() {
	store := s.collabStoreIfExists()
	if store == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := store.ClearSessionIntents(ctx, s.sessionID()); err != nil {
		s.log().Debug("collab: clear session intents on close", "err", err)
	}
}
