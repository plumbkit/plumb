package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/plumbkit/plumb/internal/collab"
	"github.com/plumbkit/plumb/internal/paths"
)

// LeaveNote is the leave_note MCP tool: a session leaves a short message for a
// named peer session, or for "whoever attaches to this workspace next". It is a
// minimal mailbox — notes only, no tasks, no threads, no arbitration. Gated on
// [collab] mailbox; refused with a clear error when the flag is off.
//
// Concurrency: Execute is safe for concurrent use — persistence is deferred to
// the per-workspace collab.Store (WAL-serialised).
type LeaveNote struct{ deps CollabDeps }

// NewLeaveNote constructs the leave_note tool.
func NewLeaveNote(deps CollabDeps) *LeaveNote { return &LeaveNote{deps: deps} }

func (*LeaveNote) Name() string { return "leave_note" }

func (*LeaveNote) Description() string {
	return "Send a message to a named peer session, or \"next\" (whoever attaches next). This is the send half of plumb's mailbox; check_messages is the receive half. Every message belongs to a thread: omit conversation_id to start one, or quote it to reply. A thread is capped at [collab] max_exchanges; once spent, replies are refused. Delivery is by polling: check_messages or session_start hands it over, exactly once. A peer idle on its human has not seen it, so silence is not refusal; do not re-send. Requires [collab] mailbox; the body is secret-scrubbed. Etiquette: the plumb-chat skill."
}

func (*LeaveNote) InputSchema() json.RawMessage {
	return json.RawMessage(`{
  "type": "object",
  "properties": {
    "body": {
      "type": "string",
      "description": "The message (free text)."
    },
    "to": {
      "type": "string",
      "description": "A peer session name, or \"next\" for whoever attaches next. Default: \"next\" on a new thread, the other participant on a reply. Another project's session needs that project's opt-in."
    },
    "conversation_id": {
      "type": "string",
      "description": "Reply into this thread; omit to start one."
    }
  },
  "required": ["body"],
  "additionalProperties": false
}`)
}

type leaveNoteArgs struct {
	Body           string `json:"body"`
	To             string `json:"to"`
	ConversationID string `json:"conversation_id"`
}

func parseLeaveNoteArgs(raw json.RawMessage) (leaveNoteArgs, error) {
	var a leaveNoteArgs
	if err := json.Unmarshal(raw, &a); err != nil {
		return a, fmt.Errorf("leave_note: %w", err)
	}
	if strings.TrimSpace(a.Body) == "" {
		return a, badArgument(errors.New("leave_note: body is required"))
	}
	a.To = strings.TrimSpace(a.To)
	a.ConversationID = strings.TrimSpace(a.ConversationID)
	// An omitted addressee means "next" ONLY when the caller is opening a new
	// thread. Quoting a conversation_id is an unambiguous statement of intent to
	// reply in that thread, and defaulting it to "next" contradicts that — so the
	// in-thread case is left empty here and resolved against the thread itself in
	// Execute, where the store is reachable.
	if a.To == "" && a.ConversationID == "" {
		a.To = collab.AddresseeNext
	}
	return a, nil
}

func (t *LeaveNote) Execute(ctx context.Context, raw json.RawMessage) (string, error) {
	args, err := parseLeaveNoteArgs(raw)
	if err != nil {
		return "", err
	}
	out, err := t.send(ctx, args)
	if refusal, ok := errors.AsType[*refusalError](err); ok {
		return refusal.msg, nil
	}
	return out, err
}

// SendNote sends a message from the calling agent on plumb's own initiative, under every
// rule leave_note applies. An error means it was not sent.
func SendNote(ctx context.Context, deps CollabDeps, to, body string) error {
	_, err := (&LeaveNote{deps: deps}).send(ctx, leaveNoteArgs{To: to, Body: body})
	return err
}

// send stores the message. A policy refusal is a *refusalError.
func (t *LeaveNote) send(ctx context.Context, args leaveNoteArgs) (string, error) {
	ws := t.deps.workspace(ctx) // first, as share_intent: no workspace, no policy to ask
	if ws == "" {
		return "", &refusalError{noWorkspaceRefusal}
	}
	policy := t.deps.policy(ctx)
	if !policy.Mailbox {
		return "", &refusalError{"leave_note is disabled — set [collab] mailbox = true (globally or in this " +
			"workspace's .plumb/config.toml) to leave notes for peers."}
	}
	var threadPeerID string
	switch {
	case args.To == "":
		to, peerID, refusal := t.resolveThreadAddressee(ctx, args.ConversationID)
		if refusal != "" {
			return "", &refusalError{refusal}
		}
		args.To, threadPeerID = to, peerID
	case args.ConversationID != "":
		// A reply that names its recipient binds to the identity the thread
		// records under that name, not to whoever answers to it now.
		threadPeerID = t.threadPeerNamed(ctx, args.ConversationID, args.To)
	}
	target, err := t.resolveTarget(ctx, args.To, ws, args.ConversationID, threadPeerID)
	if err != nil {
		return "", err
	}
	return t.run(ctx, target, policy, args)
}

// refusalError marks a resolveTarget failure as a POLICY refusal — an
// explanation the caller should see as an ordinary reply, not an MCP tool
// error, matching every other "not sent, here is why" case in this file
// (resolveThreadAddressee's refusal, the exchange-budget refusal in run).
// Distinct from the sibling infrastructure errors in resolveTarget (an
// unavailable store), which stay hard errors: those are the daemon's problem,
// not an outcome the caller's own choices could have avoided.
type refusalError struct{ msg string }

func (e *refusalError) Error() string { return e.msg }

func refusef(format string, args ...any) error {
	return &refusalError{msg: fmt.Sprintf(format, args...)}
}

// noteTarget is where a message will be stored and why. A same-project message
// goes to the workspace's own collab.db; one addressed to a session pinned
// elsewhere goes to the daemon-level store, stamped with the sender's workspace
// so the recipient can see where it came from. The sender never writes into the
// recipient's directory.
type noteTarget struct {
	store        *collab.Store
	crossProject bool
	// sameProject marks a daemon-level note between two checkouts of ONE
	// repository family (a worktree and its main checkout, a submodule and its
	// superproject): it travels like a cross-project note but needs no consent,
	// because no project boundary is crossed (#635).
	sameProject   bool
	peerWorkspace string
	origin        string // the sender's workspace; stamped only on a daemon-level note
	// addresseeID binds the message to the one live session that answered to the
	// addressee's name. Empty when the peer is not live (or the name resolves
	// ambiguously), which leaves the message addressed by name alone — the
	// historical behaviour, and the only one available for a peer that has not
	// attached yet.
	addresseeID string
	// peerUnknown records that no live session answers to this name and no
	// conversation history placed it, so the message was filed in this
	// workspace's own mailbox on the assumption the peer will attach here.
	peerUnknown bool
	// identity marks a BOUND note in the daemon-level store: it follows the
	// session it is bound to wherever that session is pinned, and
	// peerWorkspace is only a label of where it was when the note was sent.
	identity bool
	// consented carries the recipient project's confirmed [collab] cross_project
	// to the store, which admits a bound note between unrelated projects on it.
	consented bool
	// threadReply marks a bound note admitted only because it answers a
	// participant of its own thread, across a project boundary with no consent.
	threadReply bool
}

// resolveTarget decides which store a message belongs in.
//
// A BOUND message — one addressed to a session whose identity is known, because
// it is live now or because the thread being answered recorded it — goes to the
// daemon-level store, labelled with where its recipient was, and follows that
// session to whatever workspace it pins next. threadPeerID is the
// identity the thread's own record binds the reply to; it wins over a live name
// resolution, which can miss a peer that renamed since its last note, and an
// unbound reply would be claimable by whoever later draws that name.
//
// Routing an UNBOUND message cannot rest on "is a session with that name live
// right now": a peer that exits between turns of a cross-project conversation
// would make the next reply fall back to the sender's OWN mailbox, where the
// peer will never see it while the sender is told it was sent. So an existing
// conversation is consulted first — it records the workspace the peer was
// writing from — and only a genuinely unplaceable name falls back to the local
// store, which the caller is then told about explicitly.
//
// "next" is always same-workspace: "whoever attaches next" has no meaning
// anywhere else, so it is never routed to the daemon-level store.
//
// A live peer contributes its session ID, and only that session can then read
// the message; a peer placed from conversation history contributes none, because
// history proves where a name used to be, not who holds it now. That is the
// deliberate trade: a bound message dies unread if its recipient never comes
// back, which is better than being read by whoever inherits the name.
func (t *LeaveNote) resolveTarget(ctx context.Context, to, ws, convID, threadPeerID string) (noteTarget, error) {
	if to == collab.AddresseeNext {
		return t.localTarget(ctx)
	}
	peer, found := t.placePeer(ctx, to, convID)
	if threadPeerID != "" && peer.ID != "" && peer.ID != threadPeerID {
		// The name's live holder is not the participant the reply is bound to, so
		// where it is pinned says nothing about the recipient: fall back to where
		// the thread last heard from that name.
		peer, found = t.placeFromThread(ctx, to, convID)
	}
	addresseeID := peer.ID
	if threadPeerID != "" {
		addresseeID = threadPeerID
	}
	if addresseeID != "" {
		target, err := t.identityTarget(peer.Workspace, ws, addresseeID, threadPeerID != "")
		if err != nil || target.store != nil {
			return target, err
		}
		local, err := t.localTarget(ctx)
		local.addresseeID = addresseeID
		return local, err
	}
	if found && peer.Workspace != "" && !sameWorkspace(peer.Workspace, ws) {
		return t.daemonTarget(peer, ws)
	}
	local, err := t.localTarget(ctx)
	if err != nil {
		return local, err
	}
	local.peerUnknown = !found && addresseeID == ""
	local.addresseeID = addresseeID
	return local, nil
}

// placePeer finds the peer a note is addressed to: the live session answering
// to the name, or failing that the workspace this thread last heard it from.
func (t *LeaveNote) placePeer(ctx context.Context, to, convID string) (PeerSession, bool) {
	peer, found := PeerSession{}, false
	if t.deps.ResolvePeer != nil {
		peer, found = t.deps.ResolvePeer(to)
	}
	if !found {
		// The peer is not connected, but this thread may remember where it lives.
		return t.placeFromThread(ctx, to, convID)
	}
	return peer, found
}

// placeFromThread places a peer by the workspace a thread last heard its name
// from. It names no identity: history proves where a name was, not who holds it.
// A thread this workspace's own store holds places every name in it HERE: the
// store is scoped by the directory it lives in, so whoever wrote or was written
// to there was a session of this workspace.
func (t *LeaveNote) placeFromThread(ctx context.Context, to, convID string) (PeerSession, bool) {
	if convID == "" {
		return PeerSession{}, false
	}
	if g := t.globalIfExists(); g != nil {
		if w, ok := g.ConversationPeerWorkspace(ctx, convID, to); ok {
			return PeerSession{Workspace: w}, true
		}
	}
	if local := t.deps.storeIfExists(ctx); local != nil {
		rows, err := local.Conversation(ctx, convID, time.Now())
		if err == nil && slices.ContainsFunc(rows, func(r collab.Row) bool {
			return r.AuthorSession == to || r.Addressee == to
		}) {
			return PeerSession{Workspace: t.deps.workspace(ctx)}, true
		}
	}
	return PeerSession{}, false
}

// identityTarget routes a BOUND note to the daemon-level store, where it is read
// by the identity it is bound to from any workspace. peerWS is where
// the recipient was last seen, a label; "" labels it with the sender's own.
//
// Admission is decided here and again, authoritatively, by the store: one project
// (this workspace, or another checkout of the same repository family) needs no
// consent; otherwise the recipient project's [collab] cross_project admits it, and
// failing that only a reply to the participant this thread records may be
// written — the store checks that the addressee really is in the thread.
func (t *LeaveNote) identityTarget(peerWS, ws, addresseeID string, threadReply bool) (noteTarget, error) {
	// A recipient nobody can place — not live, and unheard-of in the thread — is
	// in NO known project, never "this one": treating an unknown workspace as the
	// sender's own would admit a note to anywhere without consent. Such a note is
	// written with no label and admitted only as a reply to a participant of its
	// thread, which the store verifies by identity.
	placed := peerWS != ""
	if !placed && !threadReply {
		// A live session pinned nowhere yet: the note keeps the home it had before
		// mail followed the agent, this workspace's own store, which it reads only
		// by pinning here. Nothing new is reachable from anywhere else.
		return noteTarget{addresseeID: addresseeID}, nil
	}
	same, sameProject, consented := t.admissionOf(peerWS, ws)
	if !sameProject && !consented && !threadReply {
		return noteTarget{}, &refusalError{notConsentedRefusal}
	}
	if t.deps.GlobalStore == nil {
		// No daemon-level store is wired at all — a harness that never built one,
		// never the daemon. A note to a session of this workspace, or one whose
		// whereabouts are unknown, keeps the workspace-scoped home it had before mail
		// followed the agent; anywhere else there is nowhere it could be read, so
		// the send is refused.
		if placed && !same {
			return noteTarget{}, errors.New("leave_note: daemon-level mail store unavailable")
		}
		return noteTarget{addresseeID: addresseeID}, nil
	}
	store := t.deps.GlobalStore()
	if store == nil {
		return noteTarget{}, errors.New("leave_note: daemon-level mail store unavailable")
	}
	return noteTarget{
		store: store, identity: true, consented: consented,
		crossProject: consented, sameProject: sameProject && !same,
		threadReply:   !sameProject && !consented,
		peerWorkspace: peerWS, origin: ws, addresseeID: addresseeID,
	}, nil
}

// admissionOf is what admits a bound note to a recipient pinned at peerWS ("" when
// nobody can place it, which is never this project): one workspace, one
// project verified on disk, or that project's own cross_project consent.
func (t *LeaveNote) admissionOf(peerWS, ws string) (same, sameProject, consented bool) {
	if peerWS == "" {
		return false, false, false
	}
	same = sameWorkspace(peerWS, ws)
	sameProject = same || paths.SameProject(ws, peerWS)
	consented = !sameProject && t.deps.TargetAllowsCrossProject != nil && t.deps.TargetAllowsCrossProject(peerWS)
	return same, sameProject, consented
}

// notConsentedRefusal explains a send refused for want of the recipient
// project's consent.
const notConsentedRefusal = "Not sent: the recipient's project has not enabled " +
	"[collab] cross_project, or its project config could not be confirmed — either way it will never " +
	"read messages from other projects, and this note would sit unclaimed until it expires with you " +
	"never told. cross_project is a trust-gated setting: a value in that project's own " +
	".plumb/config.toml only takes effect after `plumb trust` runs there, so whoever administers it " +
	"needs to either set cross_project = true in their GLOBAL config, or set it in-project and trust " +
	"it. Otherwise, address a peer in your own workspace, or in another checkout of this repository " +
	"(a worktree or submodule), or reply in a thread you already share with it, instead."

// daemonTarget routes a note to a peer pinned to another workspace, which always
// means the daemon-level store. One repository family needs no consent: the
// recipient reads the note through its store's read scope, which re-verifies the
// stamp PutNote takes from this sender's checkout. Verified on the live checkouts
// here, from the disk, never from the workspace paths' spelling — a directory
// nested inside the project but holding no checkout of its own is a different
// project, and so is a repository cloned inside it.
func (t *LeaveNote) daemonTarget(peer PeerSession, ws string) (noteTarget, error) {
	sameProject := paths.SameProject(ws, peer.Workspace)
	if !sameProject && (t.deps.TargetAllowsCrossProject == nil || !t.deps.TargetAllowsCrossProject(peer.Workspace)) {
		return noteTarget{}, &refusalError{notConsentedRefusal}
	}
	if t.deps.GlobalStore == nil {
		return noteTarget{}, errors.New("leave_note: cross-project store unavailable")
	}
	store := t.deps.GlobalStore()
	if store == nil {
		return noteTarget{}, errors.New("leave_note: cross-project store unavailable")
	}
	return noteTarget{
		store: store, crossProject: !sameProject, sameProject: sameProject,
		peerWorkspace: peer.Workspace, origin: ws, addresseeID: peer.ID,
	}, nil
}

func (t *LeaveNote) localTarget(ctx context.Context) (noteTarget, error) {
	store := t.deps.store(ctx)
	if store == nil {
		return noteTarget{}, errors.New("leave_note: cross-agent store unavailable for this workspace")
	}
	return noteTarget{store: store}, nil
}

// globalIfExists returns the daemon-level store only when it already exists, so
// a routing lookup never brings it into being.
func (t *LeaveNote) globalIfExists() *collab.Store {
	if t.deps.GlobalStoreIfExists == nil {
		return nil
	}
	return t.deps.GlobalStoreIfExists()
}

// sameWorkspace compares two workspace roots the way the session registry
// records them. An empty root on either side is not treated as a match — an
// unknown workspace must not silently pass for "the same project".
//
// A lexical clean is sufficient here ONLY because both roots arrive
// canonicalised: internal/cli resolves symlinks once when it acquires the
// workspace, so the pin and every session.Folder derived from it share one
// spelling (issue #263). Do not add EvalSymlinks here to "harden" it — that puts
// a syscall on the send path to re-derive something already guaranteed upstream.
// If two spellings of one project ever reach this function again, the acquisition
// site regressed; fix it there, because a false "different project" here routes
// the note to the cross-project store, where the default config drops it unread.
func sameWorkspace(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	return filepath.Clean(a) == filepath.Clean(b)
}

func (t *LeaveNote) run(ctx context.Context, target noteTarget, policy CollabPolicy, args leaveNoteArgs) (string, error) {
	body, redacted := redactBody(args.Body)
	ttl := resolveNoteTTL(policy)
	now := time.Now()
	limit := policy.maxExchanges()
	inherited := t.deps.inheritedIDs(ctx)
	in := collab.NoteInput{
		AuthorSession: t.deps.sessionName(ctx),
		AuthorID:      t.deps.sessionID(ctx),
		// A restarted session must still be able to reply into the threads its
		// predecessor was in; the store's membership guard keys on identity, and
		// these are the identities this session provably continues.
		AuthorInheritedIDs: inherited,
		Body:               body,
		Addressee:          args.To,
		AddresseeID:        target.addresseeID,
		Consented:          target.consented,
		TTL:                ttl,
		ConversationID:     args.ConversationID,
		OriginWorkspace:    target.origin,
		TargetWorkspace:    target.peerWorkspace,
		MaxExchanges:       limit,
	}
	// A thread that began in the other store continues in this one: one
	// membership, one budget.
	in.Prior = t.priorElsewhere(ctx, target.store, in, now)
	// The exchange budget is the backstop against two agents answering each other
	// forever, and the store applies it as part of the insert. Counting here first
	// and then sending would let two simultaneous replies each pass a check the
	// other then invalidates, so the runaway exchange the cap exists to stop is
	// exactly the case that slips through it. Opening a new conversation is still
	// always allowed — a fresh thread holds nothing.
	conv, err := target.store.PutNote(ctx, in, now)
	if errors.Is(err, collab.ErrNotAParticipant) {
		return "", refusef(
			"Not sent: conversation %s is not one of yours, so the note was NOT written to "+
				"it.\n\nA conversation id addresses a thread, and only its participants may "+
				"write into one — otherwise anyone holding an id could insert text into two "+
				"other agents' exchange, or spend its budget and sever it. Check the id you "+
				"quoted, or omit conversation_id to start a thread of your own.",
			args.ConversationID)
	}
	if errors.Is(err, collab.ErrNotAdmitted) {
		return "", &refusalError{notConsentedRefusal}
	}
	if errors.Is(err, collab.ErrConversationFull) {
		return "", refusef(
			"This conversation has reached its %d-message limit ([collab] max_exchanges), so the "+
				"reply was NOT sent.\n\nThat limit exists to stop two agents talking to each other "+
				"indefinitely without a human in the loop. Summarise the exchange and what you "+
				"still need for your human rather than opening a fresh thread to continue it.",
			limit)
	}
	if err != nil {
		return "", fmt.Errorf("leave_note: %w", err)
	}
	// Wake the recipient's fast path. Best-effort and in-process: a missed bump
	// is not merely latency — check_messages(wait_seconds) BLOCKS, so a waiter
	// woken by nothing reports "No messages" while its row sits claimable. Bump
	// the ADDRESSEE ID too: a message that #479 bound to a live session is
	// delivered by ID, and the name recorded in the thread can be stale after a
	// rename, so a name-only key leaves exactly those bound rows unwoken.
	keys := []string{collab.NotifyKey(t.deps.workspace(ctx), args.To)}
	if target.addresseeID != "" {
		keys = append(keys, target.addresseeID)
	}
	t.deps.Notifier.Bump(keys...)
	// "Kept" describes THIS workspace's policy, which governs the recipient only
	// when it claims here: a local note, or a bound one to a session pinned here.
	keptHere := !target.store.IsGlobal() || (target.identity && sameWorkspace(target.peerWorkspace, target.origin))
	return formatNoteResult(body, args.To, conv, ttl, redacted, target, policy.ChatBudget(),
		policy.KeepDeliveredNotes && keptHere), nil
}

// replyDeliveryLine names BOTH paths, because they are not alternatives an agent
// can infer from one another. Waiting server-side is the only way to hand your
// turn to a peer rather than poll, and it needs a tool call the agent must be
// told about; the passive path needs no action at all and is what actually fires
// for an agent that just carries on working. Naming only the active one left an
// agent believing a reply required a call it might never make.
//
// The passive path is a preview now, not a delivery — it shows the reply without
// marking it read — so the line says so rather than implying the reply is
// finished with once it appears. An agent that acts on a preview and never calls
// check_messages leaves the reply unread, and its sender watching an unanswered
// outbox.
func replyDeliveryLine() string {
	return "  To wait for a reply, call check_messages with a wait_seconds value; " +
		"otherwise it is previewed on the result of your next tool call, and " +
		"check_messages is what takes delivery.\n"
}

func formatNoteResult(body, to, conv string, ttl time.Duration, redacted bool, target noteTarget, budget int, keepDelivered bool) string {
	var sb strings.Builder
	dest := "session " + to
	if to == collab.AddresseeNext {
		dest = "the next session to attach (delivered once)"
	}
	fmt.Fprintf(&sb, "Message sent to %s (advisory; delivered by polling only).\n", dest)
	writeDeliveredBody(&sb, body, conv, budget)
	fmt.Fprintf(&sb, "  conversation: %s  — quote this as conversation_id to stay in the thread\n", conv)
	fmt.Fprintf(&sb, "  expires:      in %s\n", humaniseTTL(ttl))
	if keepDelivered {
		sb.WriteString("  kept:         this workspace keeps DELIVERED notes ([collab] keep_delivered_notes) — the \"expires\" line is the unread window, not the lifetime.\n")
	}
	if redacted {
		sb.WriteString("  note:         a likely secret in the body was redacted before storage.\n")
	}
	if target.addresseeID != "" {
		fmt.Fprintf(&sb, "  bound to:     the session called %q — only it can read this, from whichever "+
			"workspace it is pinned to when it does. If it ends first the message expires unread rather "+
			"than being handed to a later session that takes the name.\n", to)
	}
	if target.crossProject {
		fmt.Fprintf(&sb, "  cross-project:  the recipient is pinned to %s, which has confirmed [collab] "+
			"cross_project = true and will read this.\n", target.peerWorkspace)
	}
	if target.threadReply {
		where := "somewhere no session can place"
		if target.peerWorkspace != "" {
			where = target.peerWorkspace + ", another project"
		}
		fmt.Fprintf(&sb, "  thread reply:   the recipient was last pinned %s; this reply is admitted because "+
			"it answers a participant of its own thread, and reaches it wherever it is pinned.\n", "to "+where)
	}
	if target.sameProject {
		fmt.Fprintf(&sb, "  same project:   the recipient is pinned to %s, another checkout of this "+
			"repository (a worktree or submodule), so no cross_project opt-in is needed.\n", target.peerWorkspace)
	}
	if target.peerUnknown {
		fmt.Fprintf(&sb, "  unplaced:       no session named %q is connected, and no conversation places it. "+
			"The message was filed in THIS workspace's mailbox, so only a session called %q "+
			"attaching HERE will read it. If you meant an agent in another project, wait for "+
			"it to attach and send again.\n", to, to)
	}
	sb.WriteString(replyDeliveryLine())
	return sb.String()
}

// writeDeliveredBody reports the send-time truth about what the recipient
// will actually see, using the same clamp RenderMessages applies on delivery
// so the two agree about what fits. They agree exactly for a same-project
// send, which is every send the mailbox makes by default; a cross-project one
// is rendered under the RECIPIENT project's chat_budget_bytes, so a peer
// configured tighter than us can still cut a message this reply called whole.
// Warning against our own budget is the honest half of that — it is the only
// one we can read — and it is strictly better than the previous silence.
//
// Under budget: the body is echoed (there is nothing yet to hide) alongside
// the byte count, so a sender learns the shape of the limit before losing
// content to it rather than discovering it only once a message
// gets cut.
//
// Over budget: the full body is deliberately WITHHELD from this reply.
// Echoing it under a success line is what made the eventual delivery-time
// truncation invisible — the sender saw their complete message and reasonably
// concluded it arrived whole. Instead this names the word TRUNCATED, the
// exact byte counts, and the remedy: resend the remainder quoting
// conversation_id, or write the full text to a file and share its path
// (and the standing "notes are pointers" position).
func writeDeliveredBody(sb *strings.Builder, body, conv string, budget int) {
	_, marker, kept := clampWithTruncationMarker(body, budget)
	if marker == "" {
		fmt.Fprintf(sb, "  message:      %s\n", body)
		if budget > 0 {
			fmt.Fprintf(sb, "  bytes:        %d of %d\n", len(body), budget)
		}
		return
	}
	fmt.Fprintf(sb, "  message:      TRUNCATED for delivery — only %d of %d bytes will reach the recipient "+
		"(the %d-byte [collab] chat_budget_bytes limit, part of which the trim marker itself spends). The "+
		"full text is withheld from this reply so it cannot be mistaken for confirmed delivery.\n",
		kept, len(body), budget)
	fmt.Fprintf(sb, "  remedy:       resend the remaining %d bytes (everything from byte %d on) in a follow-up "+
		"leave_note quoting conversation_id %q, or write the full text to a file and share its path instead.\n",
		len(body)-kept, kept, conv)
}
