package collab

// admission.go decides whether a note may be written, and attributes a refusal.
//
// Two questions are answered here and nowhere else. ADMISSION: may this note
// enter this store at all? Only the daemon-level store asks it, and only of a
// BOUND note — one read by identity alone, wherever its recipient is pinned
// (scope.go), so its consent is decided at write time, once (PLAN-574).
// MEMBERSHIP and BUDGET: when the note threads onto an existing conversation,
// is its author (and, for an admission-by-thread, its addressee) in that thread,
// and has the thread room left? Those are WHERE clauses on the INSERT itself, so
// a concurrent writer cannot slip between the check and the write.

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/plumbkit/plumb/internal/paths"
)

// ErrNotAdmitted reports that a BOUND note was refused entry to the daemon-level
// store because nothing admits it: sender and recipient are not one project, the
// recipient's project has not consented to cross-project mail, and the note is not
// a reply to someone already in its thread. A bound row is read by identity alone,
// wherever its recipient is pinned (scope.go), so this write-time check is where
// [collab] cross_project protects a recipient from bound mail (PLAN-574).
var ErrNotAdmitted = errors.New("collab: a bound note needs the same project, the recipient's consent, or a thread it is in")

// admission is what PutNote learns from admit: the origin stamp a daemon-level
// row carries, and whether the insert must prove its addressee is in the thread.
type admission struct {
	originCommon string
	// byThread: nothing but the thread admits the note — not one project, not
	// consent — so both of its ends must be in that thread by identity.
	byThread bool
	// needAddressee: the insert must prove the addressee is in the thread; false
	// when the other store already proved it (ThreadPrior).
	needAddressee bool
}

// admit validates a note against the store it is entering. A workspace's own
// collab.db admits everything its mailbox policy let through. The daemon-level
// store is shared by every project on the machine, so a row there must name the
// workspace it is aimed at, "next" is refused (it has no meaning across
// projects), and a BOUND note is admitted only between two checkouts of one
// project (verified from the disk, not from the caller), with the recipient
// project's consent, or as a reply to someone already in its thread — the last
// enforced by the addressee guard inside the insert.
func (s *Store) admit(in NoteInput, addr, addrID string, threading bool) (admission, error) {
	if !s.IsGlobal() {
		return admission{}, nil
	}
	// Refusing here rather than defaulting keeps the addressing invariant a
	// property of the store instead of a convention its callers are trusted to
	// follow.
	// A BOUND note may carry none: its recipient could not be placed, so it is
	// labelled nowhere, read by identity, and admitted below only by its thread.
	if in.TargetWorkspace == "" && addrID == "" {
		return admission{}, errors.New("collab: an unbound daemon-level note requires a target workspace")
	}
	if addr == AddresseeNext {
		return admission{}, errors.New(`collab: "next" has no meaning across projects`)
	}
	// Stamped HERE, from the sender's checkout as it is on disk now, rather than
	// taken from the caller: it is what lets a reader without cross_project consent
	// recognise unbound mail from its own repository family (scope.go), so it must
	// be the store's verified answer and never a value a caller supplied.
	adm := admission{originCommon: stampOrigin(in.OriginWorkspace)}
	if addrID == "" || in.Consented || sameProjectOnDisk(in.OriginWorkspace, in.TargetWorkspace) {
		return adm, nil
	}
	if !threading {
		return admission{}, ErrNotAdmitted
	}
	// The addressee may have joined the thread in the other store only.
	adm.byThread = true
	adm.needAddressee = !in.Prior.AddresseeMember
	return adm, nil
}

// ThreadPrior is one store's account of a thread that continues in another:
// whether a note's author and addressee are in it there, and how many unexpired
// notes it holds there. A thread split across the two stores is still ONE
// thread — one membership, one exchange budget — and this is how the store a
// reply is written to learns about the half it does not hold.
type ThreadPrior struct {
	// AuthorMember: the author took part in the thread in the other store, by
	// that store's own membership rule — which admits a name where a row
	// recorded no identity.
	AuthorMember bool
	// AuthorIdentity: the author is in the thread there by IDENTITY. A note
	// admitted across projects only by its thread needs this, never AuthorMember
	// (guardSet.authorName).
	AuthorIdentity bool
	// AddresseeMember: the addressee's identity is in the thread there. Identity
	// only, as for the addressee guard.
	AddresseeMember bool
	// Count is the thread's unexpired notes there, spent against the same
	// [collab] max_exchanges budget.
	Count int
}

// ThreadPrior reports what this store knows of in's conversation, for a reply
// about to be written to the OTHER store. Zero for a note that opens a thread.
func (s *Store) ThreadPrior(ctx context.Context, in NoteInput, now time.Time) (ThreadPrior, error) {
	conv := strings.TrimSpace(in.ConversationID)
	if s == nil || s.db == nil || conv == "" {
		return ThreadPrior{}, nil
	}
	var p ThreadPrior
	var err error
	if p.AuthorIdentity, err = s.isParticipant(ctx, conv, in.authorIdentities(), ""); err != nil {
		return ThreadPrior{}, err
	}
	p.AuthorMember = p.AuthorIdentity
	// On the daemon store a name proves nothing (design D4). Every project's
	// threads meet there, and a name is a label any agent can take. Reporting a
	// name-only member as a prior let an agent named after a thread's unbound row
	// write into that thread in its own store, where its row then carried its
	// identity, and from there reach a project that never consented (PR #742
	// review). A workspace store keeps the name arm: everyone reading it is
	// already inside that workspace, which the global name arm is not.
	if !p.AuthorMember && !s.IsGlobal() {
		if p.AuthorMember, err = s.isParticipant(ctx, conv, in.authorIdentities(), in.AuthorSession); err != nil {
			return ThreadPrior{}, err
		}
	}
	if id := strings.TrimSpace(in.AddresseeID); id != "" {
		if p.AddresseeMember, err = s.isParticipant(ctx, conv, []string{id}, ""); err != nil {
			return ThreadPrior{}, err
		}
	}
	err = s.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM collab_rows
		 WHERE kind = ? AND namespace = ? AND conversation_id = ? AND expires_at > ?`,
		string(KindNote), s.ns, conv, now.UnixNano()).Scan(&p.Count)
	if err != nil {
		return ThreadPrior{}, fmt.Errorf("collab: count prior conversation: %w", err)
	}
	return p, nil
}

// noteGuards is the WHERE clauses a guarded insert carries, and their arguments
// in placeholder order.
func (s *Store) noteGuards(conv string, in NoteInput, addrID string, now time.Time, g guardSet) ([]string, []any) {
	var conds []string
	var args []any
	if g.threading {
		guard, guardArgs := participantGuard(conv, s.ns, in.authorIdentities(), g.authorName(in))
		conds = append(conds, guard)
		args = append(args, guardArgs...)
	}
	if g.addressee {
		// Identity only: a name is not an identity, and on the daemon-level store a
		// name arm would let a note reach a stranger who shares a participant's name.
		guard, guardArgs := participantGuard(conv, s.ns, []string{addrID}, "")
		conds = append(conds, guard)
		args = append(args, guardArgs...)
	}
	if g.capped {
		// The notes the thread holds in the other store spend the same budget.
		conds = append(conds, budgetGuard)
		args = append(args, string(KindNote), conv, s.ns, now.UnixNano(), in.MaxExchanges-in.Prior.Count)
	}
	return conds, args
}

// sameProjectOnDisk reports whether a note's sender and recipient workspaces are
// one project: the same root, or two checkouts of one repository family verified
// from the disk (paths.SameProject). An empty side is never the same project.
func sameProjectOnDisk(origin, target string) bool {
	if origin == "" || target == "" {
		return false
	}
	return filepath.Clean(origin) == filepath.Clean(target) || paths.SameProject(origin, target)
}

// guardSet records which guards a guarded insert carried, so a refusal can be
// attributed to the right one.
type guardSet struct{ threading, addressee, byThread, capped bool }

// authorName is the name the author's membership may be proven by: its own,
// unless the note's admission rests on the thread (admission.byThread). Then
// both ends must be in the thread by IDENTITY — a name is reusable, and a session
// that took a departed participant's name must not be able to reach across a
// project boundary through that participant's thread.
func (g guardSet) authorName(in NoteInput) string {
	if g.byThread {
		return ""
	}
	return in.AuthorSession
}

// guardOutcome turns a guarded insert's row count into the right error, or nil.
//
// The guards are WHERE clauses, so a refusal is an insert that matched nothing
// rather than an error the driver reports. A RowsAffected error is surfaced
// rather than ignored: treating "cannot tell" as "accepted" would report a note
// as sent that may never have been written.
func (s *Store) guardOutcome(ctx context.Context, res sql.Result, conv string, in NoteInput, g guardSet) error {
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("collab: insert note: rows affected: %w", err)
	}
	if n > 0 {
		return nil
	}
	// Two guards can suppress the same insert and the caller needs to know which:
	// "the thread is full" and "this is not your thread" call for opposite
	// responses. Asked only on the refusal path, so the common case still costs
	// one statement.
	if g.threading {
		ok, mErr := s.isParticipant(ctx, conv, in.authorIdentities(), g.authorName(in))
		if mErr != nil {
			return mErr
		}
		if !ok {
			return ErrNotAParticipant
		}
	}
	if g.addressee {
		ok, mErr := s.isParticipant(ctx, conv, []string{strings.TrimSpace(in.AddresseeID)}, "")
		if mErr != nil {
			return mErr
		}
		if !ok {
			return ErrNotAdmitted
		}
	}
	if g.threading || g.addressee {
		if !g.capped {
			// Membership held and no budget was configured, so nothing here could
			// have refused the row — a concurrent insert landed between the guarded
			// statement and this check. Reporting a limit that was never set would
			// render to the agent as "reached its 0-message limit".
			return ErrNotAParticipant
		}
	}
	return ErrConversationFull
}
