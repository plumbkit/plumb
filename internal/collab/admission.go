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
	originCommon  string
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
	if in.TargetWorkspace == "" {
		return admission{}, errors.New("collab: a daemon-level note requires a target workspace")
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
	adm.needAddressee = true
	return adm, nil
}

// noteGuards is the WHERE clauses a guarded insert carries, and their arguments
// in placeholder order.
func (s *Store) noteGuards(conv string, in NoteInput, addrID string, now time.Time, g guardSet) ([]string, []any) {
	var conds []string
	var args []any
	if g.threading {
		guard, guardArgs := participantGuard(conv, s.ns, in.authorIdentities(), in.AuthorSession)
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
		conds = append(conds, budgetGuard)
		args = append(args, string(KindNote), conv, s.ns, now.UnixNano(), in.MaxExchanges)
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
type guardSet struct{ threading, addressee, capped bool }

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
		ok, mErr := s.isParticipant(ctx, conv, in.authorIdentities(), in.AuthorSession)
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
