package tools

// workspace_sessions_collab.go holds the two OBSERVATIONAL mailbox sections of
// the workspace_sessions listing: what this session has sent and whether it
// landed, and how much traffic each live conversation is carrying.
//
// Split from workspace_sessions.go by subject rather than by size: everything
// there answers "who else is here and what did they touch", while these two
// answer "what is the mailbox doing" — a different source, a different failure
// mode (a missing collab.db is normal), and a different disclosure rule.

import (
	"context"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/plumbkit/plumb/internal/collab"
	"github.com/plumbkit/plumb/internal/textfmt"
)

// collabNoteBodyCap bounds a single rendered intent/note body in
// workspace_sessions so one verbose claim cannot dominate the output (UTF-8
// boundary). workspace_sessions is the dedicated read surface, not an injected
// hint, so this is a display guard rather than the [collab] hint budget.
const collabNoteBodyCap = 240

// collabSentCap and collabVolumeCap bound each section. A listing is read by a
// human scanning for something wrong; an unbounded list of every note ever sent
// buries the one row that matters. A section that was cut says so under its last
// row, because a reader told nothing takes eight rows for all of them.
const (
	collabSentCap   = 8
	collabVolumeCap = 8
)

// collabListing is what the two observational sections show, and whether each was
// trimmed to its cap.
type collabListing struct {
	sent    []collab.Row
	sentCut bool
	vols    []collab.ConversationSummary
	volsCut bool
}

// trimTo cuts rows to limit and reports whether any were past it. The queries ask
// for one row more than the limit, so a listing that exactly fills it is not
// reported as cut.
func trimTo[T any](rows []T, limit int) ([]T, bool) {
	if len(rows) <= limit {
		return rows, false
	}
	return rows[:limit], true
}

// writeCollabSent renders the caller's own recent notes and whether each has
// been read yet.
//
// This is the only place a sender can see delivery state alongside the rest of
// the workspace picture. check_messages already reports unread sent mail, but
// only when called, and only the failures — so a session that never calls it
// learns nothing, and a session that does cannot tell "no unread" from "sent
// nothing". Showing delivered rows too is what separates those.
//
// Bodies are deliberately NOT rendered. The notes-for-you section above prints
// bodies because those messages were addressed to this session; these were
// addressed to someone else, and a sender's own outbox is not a licence to
// re-display content in a surface a human may screenshot or paste. The metadata
// answers the question the section exists for.
func writeCollabSent(sb *strings.Builder, sent []collab.Row, cut bool, now time.Time) {
	if len(sent) == 0 {
		return
	}
	sb.WriteString("\nyour recent notes (delivery state; bodies omitted):\n")
	for _, r := range sent {
		state := "pending"
		if !r.DeliveredAt.IsZero() {
			to := r.DeliveredTo
			if to == "" {
				to = "a peer"
			}
			state = "delivered to " + to
		}
		fmt.Fprintf(sb, "  to %s — %s, %d bytes", addresseeLabel(r), state, len(r.Body))
		if r.ConversationID != "" {
			fmt.Fprintf(sb, ", conversation %s", r.ConversationID)
		}
		fmt.Fprintf(sb, "  (%s ago)\n", humaniseAge(now.Sub(r.CreatedAt)))
	}
	if cut {
		fmt.Fprintf(sb, "  (the %d most recent are shown; older notes are not listed)\n", collabSentCap)
	}
	sb.WriteString("  \"pending\" means nobody has claimed it yet — plumb does not push, " +
		"so a peer idle on its human has not seen it. It is not a refusal.\n")
}

// addresseeLabel names where a note went, without implying more precision than
// the row carries. A bound note names the session it belongs to; an unbound one
// names only what the sender typed, because that is genuinely all that is known.
func addresseeLabel(r collab.Row) string {
	if r.Addressee == collab.AddresseeNext {
		return `"next" (whoever attaches next)`
	}
	if r.AddresseeID == "" {
		return r.Addressee + " (by name; not bound to a live session)"
	}
	return r.Addressee
}

// writeConversationVolumes renders note volume per live conversation.
//
// This is the replacement for enforcement, and the reason it is worth building:
// the exchange cap answers "are these agents talking a lot?" by SEVERING the
// conversation after the fact, destroying whatever was being composed. Counting
// answers the same question without destroying anything — a human who can see a
// thread growing can intervene, and a legitimate exchange pays nothing.
//
// Labelled observational so nobody reads it as a control. Nothing here throttles
// or refuses; it is a number on a screen.
func writeConversationVolumes(sb *strings.Builder, vols []collab.ConversationSummary, cut bool, now time.Time) {
	if len(vols) == 0 {
		return
	}
	sb.WriteString("\nconversation volume (live notes; observational only — nothing here throttles anything):\n")
	for _, v := range vols {
		fmt.Fprintf(sb, "  %s — %d note(s)", v.ID, v.Notes)
		if v.Pending > 0 {
			fmt.Fprintf(sb, ", %d unread", v.Pending)
		}
		fmt.Fprintf(sb, ", last %s ago\n", humaniseAge(now.Sub(v.LastAt)))
	}
	if cut {
		fmt.Fprintf(sb, "  (the %d busiest are shown; quieter conversations are not listed)\n", collabVolumeCap)
	}
}

// collabObservations gathers both sections' data.
//
// CROSS-PROJECT METADATA IS SHOWN ONLY TO THE RECIPIENT. The daemon-level store
// holds traffic between every project on the machine, and this listing runs
// inside one of them. It is queried with ConversationSummariesForWorkspace,
// scoped to THIS workspace as the target and under this workspace's [collab]
// cross_project consent, which the store's read scope applies: without it, only
// the threads this repository family's own checkouts wrote are counted.
//
// The consent that matters is the RECIPIENT's, not the sender's. A sender
// choosing to write across projects cannot consent on the recipient's behalf to
// that traffic being visible inside the recipient's project — the recipient is
// the one whose screen it appears on, and whose human is being told that
// another project is talking to theirs. The same rule already governs whether
// the message itself is delivered; this keeps the metadata from becoming a way
// around it.
//
// The sent list needs no such gate: those rows are the caller's own, scoped by
// author_id, so reading them across stores discloses nothing the caller did not
// write.
func (t *WorkspaceSessions) collabObservations(
	ctx context.Context, store *collab.Store, workspace string, caller wsCaller, now time.Time,
) (listing collabListing) {
	callerID := caller.id
	if callerID != "" {
		var sent []collab.Row
		// Every identity the caller's notes may be authored under: an owner
		// listed under a row of its own authors under its connection's mailbox ID,
		// so the row's ID alone would show it an empty outbox.
		for _, id := range callerIdentities(caller) {
			if rows, err := store.SentBy(ctx, id, now, collabSentCap+1); err == nil {
				sent = append(sent, rows...)
			}
			if g := t.globalStoreIfExists(); g != nil {
				if rows, err := g.SentBy(ctx, id, now, collabSentCap+1); err == nil {
					sent = append(sent, rows...)
				}
			}
		}
		// Each store returns its own rows newest-first, so concatenating two of
		// them is neither sorted nor capped: the section would render up to twice
		// collabSentCap, with a note sent seconds ago printed below one sent hours
		// ago, under a heading that says "recent". Sort across the two, THEN cap —
		// the same order of operations MergeConversationSummaries uses below, and
		// for the same reason.
		sort.SliceStable(sent, func(i, j int) bool {
			return sent[i].CreatedAt.After(sent[j].CreatedAt)
		})
		listing.sent, listing.sentCut = trimTo(sent, collabSentCap)
	}

	// Scoped to the caller's own threads. An uninvolved session has no business
	// enumerating exchanges between two other agents, and the id it would print is
	// the thread's address, not decoration.
	self := collab.Claimant{
		Name: caller.name, ID: callerID,
		InheritedIDs: caller.inherited, Workspace: workspace,
	}
	// Each source is asked for one conversation past the cap, so the merge below can
	// tell a listing that was cut from one that exactly fills it.
	local, err := store.ConversationSummaries(ctx, self, now, collabVolumeCap+1)
	if err != nil {
		local = nil
	}
	var aimed, own []collab.ConversationSummary
	if g := t.globalStoreIfExists(); g != nil {
		reader := collab.Claimant{Workspace: workspace, CrossProject: caller.sw.crossProject}
		if rows, gErr := g.ConversationSummariesForWorkspace(
			ctx, reader, now, collabVolumeCap+1,
		); gErr == nil {
			aimed = rows
		}
		// The caller's own bound threads, which follow it from workspace to
		// workspace. By identity only: on the daemon-level store a name
		// is not evidence of having been in another project's thread.
		bySelf := self
		bySelf.Name = ""
		if rows, gErr := g.ConversationSummaries(ctx, bySelf, now, collabVolumeCap+1); gErr == nil {
			own = rows
		}
	}
	// Merged rather than concatenated: one thread can hold notes in both stores
	// under the same id, and listing it twice would overstate the number of
	// conversations while understating each one's length.
	merged := collab.MergeConversationSummaries(collabVolumeCap+1, local, mergeSameStore(own, aimed))
	listing.vols, listing.volsCut = trimTo(merged, collabVolumeCap)
	return listing
}

// pendingFor is every note waiting for the caller, newest first: this
// workspace's own, and from the daemon-level store the mail bound to the caller —
// which follows it to every workspace it pins — and the unbound mail
// this workspace's consent lets it read, exactly as delivery reads it.
func (t *WorkspaceSessions) pendingFor(
	ctx context.Context, store *collab.Store, workspace string, caller wsCaller, now time.Time,
) []collab.Row {
	who := collab.Claimant{
		Name: caller.name, ID: caller.id, InheritedIDs: caller.inherited, Workspace: workspace,
	}
	notes, _ := store.PendingNotes(ctx, who, now)
	if g := t.globalStoreIfExists(); g != nil {
		who.CrossProject = caller.sw.crossProject
		if more, err := g.PendingNotes(ctx, who, now); err == nil {
			notes = append(notes, more...)
		}
	}
	sort.SliceStable(notes, func(i, j int) bool { return notes[i].CreatedAt.After(notes[j].CreatedAt) })
	return notes
}

// mergeSameStore unions two summary lists read from ONE store: a thread both
// list is the same rows counted twice, so the first copy wins rather than the
// counts being added. The caller passes its own threads first, whose counts are
// of every row rather than only the unbound ones.
func mergeSameStore(a, b []collab.ConversationSummary) []collab.ConversationSummary {
	out := a
	for _, s := range b {
		if !slices.ContainsFunc(out, func(x collab.ConversationSummary) bool { return x.ID == s.ID }) {
			out = append(out, s)
		}
	}
	return out
}

// globalStoreIfExists returns the daemon-level store only when it already
// exists, so a listing never brings one into being.
func (t *WorkspaceSessions) globalStoreIfExists() *collab.Store {
	if t.collabGlobalStore == nil {
		return nil
	}
	return t.collabGlobalStore()
}

// collabBlock renders the phase-2 sharing surface: every active session's live
// intent (when [collab] intents is on), the caller's pending notes, its own
// sent notes with delivery state, and per-conversation note volume (all when
// [collab] mailbox is on). Returns "" when the feature is off or collab.db does
// not exist — a listing never creates one. Best-effort: a query error yields no
// block rather than failing the tool.
func (t *WorkspaceSessions) collabBlock(workspace string, caller wsCaller, now time.Time) string {
	if (t.collabStore == nil && t.collabStoreFor == nil) || (t.collabPolicy == nil && t.collabPolicyFor == nil) {
		return ""
	}
	intentsOn, mailboxOn := caller.sw.intents, caller.sw.mailbox
	if !intentsOn && !mailboxOn {
		return ""
	}
	store := t.resolveCollabStore(workspace)
	if store == nil && t.globalStoreIfExists() == nil {
		// Neither store exists: nothing has ever been written anywhere this caller
		// could read. A workspace with no collab.db of its own may still hold its
		// agents' bound mail in the daemon-level store, so that alone is not enough.
		return ""
	}
	ctx, cancel := context.WithTimeout(context.Background(), wsSessionsTimeout)
	defer cancel()

	var sb strings.Builder
	if intentsOn {
		intents, err := store.LiveIntents(ctx, now)
		if err == nil {
			writeCollabIntents(&sb, caller.id, intents, now)
		}
	}
	// callerID is checked as well as the name because this block PRINTS the
	// sender and body of every pending note. A session whose registration failed
	// has no mailbox address — its name entered no file any peer's uniqueness
	// check can see, so it may shadow a live peer — and listing is a disclosure
	// even though it consumes nothing. The caller wires addressableName, which is
	// already empty in that case; this is the tool refusing to depend on its
	// caller having done so.
	if mailboxOn && caller.name != "" && caller.id != "" {
		writeCollabNotes(&sb, t.pendingFor(ctx, store, workspace, caller, now), now)
	}
	// Observational sections last: they are the least urgent thing in the block,
	// and a human scanning for a message addressed to them should not have to read
	// past a volume table to find it.
	if mailboxOn {
		observed := t.collabObservations(ctx, store, workspace, caller, now)
		writeCollabSent(&sb, observed.sent, observed.sentCut, now)
		writeConversationVolumes(&sb, observed.vols, observed.volsCut, now)
	}
	return sb.String()
}

// resolveCollabStore is the listed workspace's own collab.db. The per-workspace
// resolver's nil is final: a workspace with none was otherwise listed the
// connection project's intents and threads.
func (t *WorkspaceSessions) resolveCollabStore(workspace string) *collab.Store {
	if t.collabStoreFor != nil {
		return t.collabStoreFor(workspace)
	}
	if t.collabStore != nil {
		return t.collabStore()
	}
	return nil
}

// writeCollabIntents renders each active session's live intent as an unverified
// claim, distinct from the observed recent_writes above it.
func writeCollabIntents(sb *strings.Builder, callerID string, intents []collab.Row, now time.Time) {
	if len(intents) == 0 {
		return
	}
	sb.WriteString("\npeer intents (claims, unverified — what agents SAY they are doing, not observed writes):\n")
	for _, r := range intents {
		who := r.AuthorSession
		if r.AuthorID == callerID {
			who += " (you)"
		}
		fmt.Fprintf(sb, "  %s — \"%s\"", who, textfmt.ClampBytes(r.Body, collabNoteBodyCap))
		if len(r.PathGlobs) > 0 {
			fmt.Fprintf(sb, " [%s]", strings.Join(r.PathGlobs, ", "))
		}
		fmt.Fprintf(sb, "  (declared %s ago)\n", humaniseAge(now.Sub(r.CreatedAt)))
	}
}

// writeCollabNotes renders the notes addressed to the caller (pending; not
// consumed here — session_start delivers and consumes).
func writeCollabNotes(sb *strings.Builder, notes []collab.Row, now time.Time) {
	if len(notes) == 0 {
		return
	}
	sb.WriteString("\nnotes for you (from peers; delivered at session_start too):\n")
	for _, r := range notes {
		fmt.Fprintf(sb, "  from %s — \"%s\"  (%s ago)\n",
			r.AuthorSession, textfmt.ClampBytes(r.Body, collabNoteBodyCap), humaniseAge(now.Sub(r.CreatedAt)))
	}
}

// callerIdentities is the caller's own ID followed by every other identity it
// provably holds, blanks and duplicates dropped.
func callerIdentities(c wsCaller) []string {
	out := make([]string, 0, 1+len(c.inherited))
	for _, id := range append([]string{c.id}, c.inherited...) {
		if id != "" && !slices.Contains(out, id) {
			out = append(out, id)
		}
	}
	return out
}
