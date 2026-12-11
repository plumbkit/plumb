package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/plumbkit/plumb/internal/collab"
)

// CheckMessages is the check_messages MCP tool: the receive half of plumb's
// mailbox, and the reason two agents can hold a conversation rather than trade
// one-way notes.
//
// Messages already ride along on ordinary tool results, which is enough for an
// agent that is busy working. It is not enough for turn-taking: after sending a
// question you have nothing to do until the answer comes, and polling for it
// burns a tool call per attempt. This tool lets a session hand its turn over —
// parking server-side on the daemon's in-process notifier until a message
// arrives or the wait expires — so a back-and-forth costs one call per turn.
//
// Concurrency: Execute is safe for concurrent use; the wait holds no lock.
type CheckMessages struct{ deps CollabDeps }

// NewCheckMessages constructs the check_messages tool.
func NewCheckMessages(deps CollabDeps) *CheckMessages { return &CheckMessages{deps: deps} }

func (*CheckMessages) Name() string { return "check_messages" }

func (*CheckMessages) Description() string {
	return "Read messages other agents sent you, optionally waiting for one: the receive half of plumb's mailbox (leave_note sends). A positive wait_seconds BLOCKS until a message arrives; prefer that to polling. Each message is handed over exactly ONCE, here or by session_start; a preview on another tool's result marks nothing read. Quote a message's conversation_id in leave_note to reply. Also lists your own sent mail nobody has taken yet, without consuming it. Requires [collab] mailbox. Etiquette: the plumb-chat skill."
}

func (*CheckMessages) InputSchema() json.RawMessage {
	return json.RawMessage(`{
  "type": "object",
  "properties": {
    "wait_seconds": {
      "type": "integer",
      "minimum": 0,
      "description": "Block up to this long for a message (default 0: return at once). Capped by [collab] max_wait_seconds."
    }
  },
  "additionalProperties": false
}`)
}

type checkMessagesArgs struct {
	WaitSeconds int `json:"wait_seconds"`
}

func (t *CheckMessages) Execute(ctx context.Context, raw json.RawMessage) (string, error) {
	var args checkMessagesArgs
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &args); err != nil {
			return "", fmt.Errorf("check_messages: %w", err)
		}
	}
	if t.deps.WorkspaceFor != nil && t.deps.workspace(ctx) == "" {
		return noWorkspaceRefusal, nil // as share_intent: no workspace, no policy to ask
	}
	policy := t.deps.policy(ctx)
	if !policy.Mailbox {
		return "check_messages is disabled — set [collab] mailbox = true (globally or in " +
			"this workspace's .plumb/config.toml) to exchange messages with peers.", nil
	}
	self := t.deps.sessionName(ctx)
	if self == "" {
		return "workspace not yet attached — call session_start first", nil
	}
	// A session whose registration failed keeps a display name for the TUI and
	// logs, but that name was drawn without a uniqueness check and sits in no
	// file any peer's check can see, so it may shadow a live session. Claiming is
	// destructive — a message is handed over exactly once — so a shadow would
	// swallow the real recipient's mail.
	//
	// This tool built its address from the display name rather than taking it
	// from connSession.inbox, which already withholds one here. workspace_sessions
	// had the same defect on its listing path, found later by an independent
	// review; both are closed now. Do not restate either as "the only one" — the
	// pattern is that each surface deriving its own address is a fresh chance to
	// skip the gate, so the guard belongs at every one of them.
	if t.deps.sessionID(ctx) == "" {
		return "This session is not registered in the session directory, so it has no mailbox " +
			"address and no peer can write to it. Registration failed at startup — see the " +
			"daemon log.", nil
	}
	inbox := Inbox{
		Self:         self,
		SelfID:       t.deps.sessionID(ctx),
		InheritedIDs: t.deps.inheritedIDs(ctx),
		Root:         t.deps.workspace(ctx),
		Policy:       policy,
		Workspace:    func() *collab.Store { return t.deps.storeIfExists(ctx) },
		Global:       t.deps.GlobalStoreIfExists,
		GlobalReader: t.deps.GlobalStoreReader,
	}
	if t.deps.StoreReader != nil {
		inbox.WorkspaceReader = func() (*collab.Store, error) { return t.deps.StoreReader(ctx) }
	}
	if t.deps.InboxFor != nil {
		inbox = t.deps.InboxFor(ctx)
		policy = inbox.Policy
		if !policy.Mailbox {
			return "check_messages is disabled for this recipient's workspace.", nil
		}
		if inbox.Self == "" || inbox.SelfID == "" {
			return "", errors.New("check_messages: mailbox recipient unavailable")
		}
	}
	// The receipt is appended to whichever branch below answers, and is resolved
	// after them so its ages are current even at the end of a 55-second wait.
	result, err := t.read(ctx, args, policy, inbox)
	if err != nil {
		return result, err
	}
	return result + t.outboxReceipt(ctx), nil
}

// claimResult keeps partial delivery visible: those rows are already consumed.
// The underlying failure is logged; the client receives a bounded diagnostic.
func (t *CheckMessages) claimResult(ctx context.Context, rows []collab.Row, err error, policy CollabPolicy, inbox Inbox) (string, error) {
	if err == nil {
		return t.render(ctx, rows, policy, inbox), nil
	}
	slog.Debug("check_messages: mailbox read failed", "err", err)
	const notice = "Mailbox unavailable or incomplete: Plumb could not finish reading it. This is not an empty-mailbox result. Check daemon health before retrying."
	if len(rows) > 0 {
		return t.render(ctx, rows, policy, inbox) + "\n" + notice + "\n", nil
	}
	return "", fmt.Errorf("check_messages: %s", notice)
}

// read is Execute's body once the gates have passed: claim, or wait and claim.
// A failed explicit read must never be rendered as an empty mailbox.
func (t *CheckMessages) read(ctx context.Context, args checkMessagesArgs, policy CollabPolicy, inbox Inbox) (string, error) {
	// Snapshot before claiming: a send between the claim and park must wake us.
	keys := inbox.Keys()
	since := t.deps.Notifier.Gens(keys)
	if rows, err := inbox.ClaimResult(ctx); len(rows) > 0 || err != nil {
		return t.claimResult(ctx, rows, err, policy, inbox)
	}
	wait, clamped := clampWait(args.WaitSeconds, policy.maxWaitSeconds())
	if wait <= 0 {
		return t.empty(policy), nil
	}
	notice := waitClampNotice(args.WaitSeconds, policy.maxWaitSeconds(), clamped)

	waitCtx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	if woke := t.deps.Notifier.Wait(waitCtx, keys, since); !woke {
		if err := ctx.Err(); err != nil {
			return t.claimResult(ctx, nil, err, policy, inbox)
		}
		// Re-read at the deadline: notifier loss is not proof of emptiness.
		if rows, err := inbox.ClaimResult(ctx); len(rows) > 0 || err != nil {
			return t.claimResult(ctx, rows, err, policy, inbox)
		}
		return fmt.Sprintf("No messages (waited %s).%s", humaniseAge(wait), notice), nil
	}
	if rows, err := inbox.ClaimResult(ctx); len(rows) > 0 || err != nil {
		return t.claimResult(ctx, rows, err, policy, inbox)
	}
	// Woken but nothing to claim. One legitimate cause is a race: a session_start
	// in this session, or — for a note left to "next" — a peer, got there first,
	// which is the watermark doing its job. The piggybacked block is no longer a
	// candidate: it previews without claiming, so it cannot be what emptied this.
	// But a wake-up is not evidence that a message for us exists either — a session
	// name is a daemon-wide notifier key, so a send to a same-named peer in another
	// project wakes us too, and one this project has not opted in to read is
	// invisible here. Announcing an arrival would then be both false and a
	// disclosure of something the agent may not read, so the reply states only what
	// is certainly true and offers the race as a possibility.
	return t.empty(policy) +
		"  If a peer did write to you during the wait, something claimed it first — a " +
		"session_start here, or another session if it was addressed to \"next\".\n" + notice, nil
}

// receiptTimeout bounds the outbox read. It shares the delivery budget's
// reasoning: a receipt is a courtesy on someone else's call, never a reason to
// make that call slow.
const receiptTimeout = 250 * time.Millisecond

// maxReceiptRows caps how many unread sent messages are listed, so a sender that
// has written to a dozen absent peers gets the oldest few — the ones worth
// acting on — rather than a wall of its own text.
const maxReceiptRows = 5

// outboxReceipt reports this session's own messages that nobody has read yet.
//
// It is the half of the mailbox a sender could not otherwise see. Delivery is
// polling-only, so "no reply" has always had two indistinguishable causes: the
// peer read it and has not answered, or the peer never read it at all. Binding a
// message to a session sharpened that — a bound message expires unread rather
// than being inherited — which makes the difference something the sender must be
// able to observe rather than infer.
//
// It reads BOTH stores regardless of this session's cross_project flag, which
// gates delivery in the other direction: that flag decides whether this project
// will READ another project's messages, and these rows are the caller's own. It
// is also the case where the receipt matters most — a cross-project message to a
// recipient who never opted in expires unread by default. Errors are swallowed
// and the store is never created; a receipt must not fail the call it rides on.
func (t *CheckMessages) outboxReceipt(ctx context.Context) string {
	if t.deps.sessionID(ctx) == "" {
		return ""
	}
	ctx, cancel := context.WithTimeout(ctx, receiptTimeout)
	defer cancel()

	now := time.Now()
	var unread []collab.Row
	for _, get := range []func() *collab.Store{func() *collab.Store { return t.deps.storeIfExists(ctx) }, t.deps.GlobalStoreIfExists} {
		if get == nil {
			continue
		}
		s := get()
		if s == nil {
			continue
		}
		// One past the display cap, per store, so the render can say there is more
		// without an unbounded scan. The cap cannot be applied per store and then
		// trusted as a total: two stores each capped at the display limit yield
		// twice it, and the overflow count would be measuring the query rather than
		// the mailbox.
		rows, err := s.UnreadSentBy(ctx, t.deps.sessionID(ctx), now, maxReceiptRows+1)
		if err != nil {
			slog.Debug("collab: outbox receipt failed", "session", t.deps.sessionID(ctx), "err", err)
			continue
		}
		unread = append(unread, rows...)
	}
	// Each store returns its own rows oldest-first; concatenating two of them does
	// not. Sort so the messages shown are genuinely the oldest — the ones whose
	// silence has lasted longest and is worth acting on.
	slices.SortStableFunc(unread, func(a, b collab.Row) int { return a.CreatedAt.Compare(b.CreatedAt) })
	return renderReceipt(unread, now, t.deps.ResolvePeer, t.deps.RecordUnended)
}

// renderReceipt formats the unread-sent block, or "" when everything the session
// sent has been read. Silence is the common case and carries its own meaning.
//
// resolve (CollabDeps.ResolvePeer, may be nil) lets each row say whether its
// recipient can still read it. "Unread" alone left a sender unable to
// tell a peer that is merely busy from one whose session has ended — and a note
// bound to an ended session expires unread whatever the sender waits for.
//
// notEnded (CollabDeps.RecordUnended, may be nil) separates the other two: a
// session that is merely DISCONNECTED, its record not yet ended, from one that has
// ended for good. It is consulted only for a row with a bound
// AddresseeID and no live holder, and its case is worded as a possibility,
// because an un-ended record is not a promise of return.
func renderReceipt(unread []collab.Row, now time.Time, resolve func(name string) (PeerSession, bool), notEnded func(id string) bool) string {
	if len(unread) == 0 {
		return ""
	}
	shown := unread
	if len(shown) > maxReceiptRows {
		shown = shown[:maxReceiptRows]
	}
	var sb strings.Builder
	sb.WriteString("\nYour own messages that NOBODY has read yet:\n")
	bound := false
	for _, r := range shown {
		to := r.Addressee
		if to == collab.AddresseeNext {
			to = `"next" (nobody has attached since)`
		}
		fmt.Fprintf(&sb, "  to %s — sent %s ago, still unread", to, humaniseAge(now.Sub(r.CreatedAt)))
		if r.TargetWorkspace != "" {
			fmt.Fprintf(&sb, " (cross-project, to %s)", r.TargetWorkspace)
		}
		sb.WriteString(recipientState(r, resolve, notEnded))
		sb.WriteString("\n")
		bound = bound || r.AddresseeID != ""
	}
	if n := len(unread) - len(shown); n > 0 {
		// "at least": each store was queried with its own cap, so this counts what
		// was fetched, not what exists. Reporting it as an exact total would be a
		// number the query cannot support.
		fmt.Fprintf(&sb, "  …and at least %d more.\n", n)
	}
	// "Unread" is a statement about the watermark, and since the piggybacked block
	// previews without claiming, it no longer implies the peer has done nothing. It
	// may have seen the preview on a tool result and not yet taken delivery. Both
	// readings share the conclusion the sender needs — that no answer is owed yet —
	// but "has made no tool call" would now be a guess stated as a fact, and this
	// line exists precisely to stop the sender guessing.
	sb.WriteString("  Unread means nobody has taken delivery: the peer is idle, or has seen a " +
		"preview and not read it properly yet. Either way it is not a refusal. ")
	if bound {
		sb.WriteString("A message bound to a session that has since ended will expire unread rather " +
			"than pass to a later session of the same name, so re-send if you need it read. ")
	}
	sb.WriteString("Tell your human rather than waiting indefinitely.\n")
	return sb.String()
}

// recipientState is the per-row liveness clause of the receipt: whether the
// session a note is waiting for can still take it. resolve reports the ONE live
// session answering to a name, and found=false when none does or several do, so
// that case is worded as what it is — no single holder — rather than as an ending
// the resolver cannot see. notEnded then splits that case: a bound session whose
// record has not ended is disconnected rather than gone, and telling a sender to
// re-send a note that is about to be delivered would bind a duplicate to a
// different session. A "next" note has no recipient yet, and a nil
// resolve means liveness is unknown; both add nothing.
func recipientState(r collab.Row, resolve func(name string) (PeerSession, bool), notEnded func(id string) bool) string {
	if resolve == nil || r.Addressee == collab.AddresseeNext {
		return ""
	}
	peer, ok := resolve(r.Addressee)
	switch {
	case r.AddresseeID == "" && ok:
		return "; a live session answers to that name"
	case r.AddresseeID == "":
		return "; no single live session answers to that name now — the next session to take it will receive it"
	case ok && peer.ID == r.AddresseeID:
		return "; the session it is bound to is live"
	case ok:
		return "; the session it is bound to has ended and the name now belongs to another session, " +
			"so it will expire unread — re-send to reach the current holder"
	case notEnded != nil && r.AddresseeID != "" && notEnded(r.AddresseeID):
		// Not attached, but its record has not ended. Deliberately NOT advice to
		// re-send: the note is still bound to that session and reaches it if the
		// session comes back, and a duplicate bound to a different session would
		// defeat the binding. "Not ended" is not "will return" — see RecordUnended.
		return "; the session it is bound to is not attached right now, but its record has not ended — " +
			"the note stays bound and reaches it if that session comes back; re-send only if you know it is gone"
	default:
		return "; no single live session answers to that name now, so the session it is bound to " +
			"has most likely ended and it will expire unread — re-send if it still matters"
	}
}

func (t *CheckMessages) render(ctx context.Context, rows []collab.Row, policy CollabPolicy, inbox Inbox) string {
	body := RenderMessages(rows, policy.ChatBudget(), time.Now())
	if AtCap(rows) {
		// The claim filled the per-call cap, so "3 new" cannot say whether it
		// means three or three-of-more. The count is one indexed read on this
		// rare path only — never on the empty-mailbox path every call takes.
		body += RenderBacklog(inbox.PendingCount(ctx))
	}
	return strings.TrimLeft(body, "\n")
}

// empty explains the one thing an agent will otherwise get wrong: silence is not
// a reply. A peer idling on its human makes no tool calls and has not seen the
// message yet.
func (t *CheckMessages) empty(policy CollabPolicy) string {
	var sb strings.Builder
	sb.WriteString("No messages.\n")
	if !policy.CrossProject {
		sb.WriteString("  ([collab] cross_project is off: another project's session can reach you only by " +
			"replying in a thread you share. Mail from this project — this workspace and its git worktrees " +
			"and submodules — reaches you, and mail bound to you follows you wherever you are pinned.)\n")
	}
	sb.WriteString("  A peer that is idle waiting on its human makes no tool calls, so it may not " +
		"have read yours yet. Silence is not a refusal.\n")
	return sb.String()
}

// clampWait bounds a requested wait to [0, max] seconds, and reports whether it
// had to. The caller needs the second value: a caller that asks for 300s and is
// silently given 55 builds its turn-handoff around a number that was never in
// force, and the only evidence it gets back is an elapsed time that looks like
// the call returned early.
func clampWait(requested, maxSeconds int) (wait time.Duration, clamped bool) {
	if requested <= 0 {
		return 0, false
	}
	if requested > maxSeconds {
		return time.Duration(maxSeconds) * time.Second, true
	}
	return time.Duration(requested) * time.Second, false
}

// waitClampNotice states that a requested wait was reduced, and names the knob.
// Empty when nothing was clamped, so the common case stays silent.
func waitClampNotice(requested, maxSeconds int, clamped bool) string {
	if !clamped {
		return ""
	}
	return fmt.Sprintf("  Your requested wait of %ds was clamped to %ds — the ceiling is "+
		"[collab] max_wait_seconds, kept below the client's own call timeout so the wait "+
		"cannot outlive the request carrying it.\n", requested, maxSeconds)
}
