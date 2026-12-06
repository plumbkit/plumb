package collab

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/plumbkit/plumb/internal/paths"
)

// scope.go is the one place that decides which rows of a store a reader may
// see. Every delivery read — the claim, the probe, the preview, the wake
// snapshot, the listing and the counts — resolves a readScope here first, and the
// predicates in mailbox.go and observe.go accept nothing else, so a reader cannot
// reach a row without passing through it.
//
// A scope has two ARMS, because a row answers "who may read me?" in one of two
// ways (PLAN-574):
//
//   - BOUND rows (addressee_id set) name the session they belong to, and that
//     identity is the whole gate. The workspace a bound row was written in, or is
//     labelled with, is a label: the agent it is bound to reads it from whatever
//     workspace it is pinned to now. Mail follows the agent. Whether the row
//     should have been written at all — across projects, without the recipient's
//     consent — is decided once, at write time, by PutNote's admission rule.
//   - UNBOUND rows (addressee_id empty: "next", a note to a name nobody held, a
//     pre-binding row) carry no identity, so WHERE the reader is pinned is all
//     there is, and the workspace and repository-family terms below apply
//     unchanged.
//
// The daemon-level store holds two kinds of unbound traffic, and the reader's
// consent separates them:
//
//   - cross-project mail, between unrelated repositories, which a recipient reads
//     only when its own project sets [collab] cross_project;
//   - same-project mail between two checkouts of ONE repository family — a
//     worktree and its main checkout, a submodule and its superproject — which
//     needs no opt-in, because nobody's boundary is being crossed (#635).
//
// The second kind is recognised from origin_git_common_dir: the sender's git
// common directory, which PutNote stamps from the sender's VERIFIED checkout (see
// paths.CheckoutAt). It is re-verified here, against the reader's own checkout, on
// the read side: the sender may be a worktree deleted minutes after sending, so its
// stamp is the only half of the question that survives, and the reader's half is
// whatever is on disk now. Without consent, a reader sees an unbound row only when
// it was aimed at the reader's workspace AND that stamp is one project with it.
//
// Concurrency: the ownership cache is guarded by its own mutex; readScope is a
// value type built per call.

// readScope is a Claimant resolved against one store: the namespace every read
// binds, and the workspace terms the UNBOUND arm applies. Only the constructors
// in this file make one, which is what makes the scope impossible to skip — the
// predicates take a readScope, not a Claimant.
//
// A reader that forgets to set a scope reads LESS, never more. That is what valid
// is for: only the constructors here set it, and a readScope that was not built
// by them — the zero value above all — renders as a predicate admitting no row on
// either arm (addresseeMatch, flat). Without it the zero value's empty term would
// read as "no restriction at all".
type readScope struct {
	who   Claimant
	valid bool
	// ns is the namespace every read of the store binds (namespace.go).
	ns string
	// unbound is the SQL that limits UNBOUND rows to this reader's workspace and,
	// on the daemon-level store without consent, its repository family. It begins
	// with AND, or is empty for no restriction; unboundArgs are its arguments in
	// placeholder order.
	unbound     string
	unboundArgs []any
	// unboundNone reports that the unbound arm admits no row at all — the global
	// store, read without consent, holding no unbound row this workspace's project
	// wrote. The bound arm is unaffected: an agent's bound mail is its own wherever
	// it is pinned.
	unboundNone bool
}

// none reports that the scope admits no row at all, so the caller can answer
// without running its query: an invalid scope, or one whose unbound arm is empty
// and whose reader holds no identity a bound row could name.
func (sc readScope) none() bool {
	return !sc.valid || (sc.unboundNone && !sc.who.hasIdentity())
}

// unboundTerm is the unbound arm's restriction and its arguments: "AND 0" when the
// arm admits nothing, so a caller that forgot to check none still matches nothing.
func (sc readScope) unboundTerm() (string, []any) {
	if !sc.valid || sc.unboundNone {
		return `AND 0`, nil
	}
	return sc.unbound, sc.unboundArgs
}

// flat is the scope as ONE term — the namespace and the unbound arm's workspace
// restriction — for a read that counts what is AIMED at a workspace rather than
// what one reader may claim (ConversationSummariesForWorkspace), and for the
// participant-scoped and operator reads, which use namespaceScope. It never
// admits a bound row by identity: those reads ask a question about places.
func (sc readScope) flat() (string, []any) {
	if !sc.valid {
		return `AND 0`, nil
	}
	term, args := sc.unboundTerm()
	return `AND namespace = ? ` + term, append([]any{sc.ns}, args...)
}

// flatNone is none for a read through flat: the unbound arm alone decides.
func (sc readScope) flatNone() bool { return !sc.valid || sc.unboundNone }

// scope resolves who against this store. unreadOnly narrows the stamp lookup to
// undelivered rows, which is all a delivery path can claim; observation paths
// (summaries, threads) count delivered rows too.
func (s *Store) scope(ctx context.Context, who Claimant, now time.Time, unreadOnly bool) (readScope, error) {
	sc, err := s.workspaceBoundScope(ctx, who, now, unreadOnly)
	sc.ns = s.ns
	return sc, err
}

// namespaceScope is the scope that admits every row of one namespace and nothing
// else: the term a read with no workspace restriction still applies.
func namespaceScope(ns string) readScope { return readScope{valid: true, ns: ns} }

// workspaceBoundScope is scope without the namespace: the workspace restriction,
// and on the daemon-level store the repository-family restriction, of the unbound
// arm.
func (s *Store) workspaceBoundScope(ctx context.Context, who Claimant, now time.Time, unreadOnly bool) (readScope, error) {
	if !s.IsGlobal() || who.CrossProject {
		return workspaceScope(who), nil
	}
	sc := readScope{who: who}
	origins, err := s.ownedOrigins(ctx, who.Workspace, now, unreadOnly)
	if err != nil {
		return sc, err
	}
	sc.valid = true
	if len(origins) == 0 {
		sc.unboundNone = true
		return sc, nil
	}
	marks := make([]string, len(origins))
	sc.unboundArgs = make([]any, 0, 1+len(origins))
	sc.unboundArgs = append(sc.unboundArgs, who.Workspace)
	for i, o := range origins {
		marks[i] = "?"
		sc.unboundArgs = append(sc.unboundArgs, o)
	}
	sc.unbound = `AND target_workspace = ? AND origin_git_common_dir IN (` + strings.Join(marks, ", ") + `)`
	return sc, nil
}

// workspaceScope is the scope with no family restriction: every unbound row aimed
// at the reader's workspace. A workspace's own collab.db is scoped by the file it
// lives in, and its rows carry no target; a consenting reader of the global store
// reads every unbound row aimed at its workspace, from any project — the
// historical rule.
func workspaceScope(who Claimant) readScope {
	return readScope{
		who:         who,
		valid:       true,
		unbound:     `AND (target_workspace = '' OR target_workspace = ?)`,
		unboundArgs: []any{who.Workspace},
	}
}

// ownedOrigins returns the stamped common directories of the rows aimed at
// workspace that verify as one project with it. The lookup is a DISTINCT over
// idx_collab_target, so it is bounded by the number of SENDING repositories, not
// by the number of rows — a handful at most.
func (s *Store) ownedOrigins(ctx context.Context, workspace string, now time.Time, unreadOnly bool) ([]string, error) {
	if workspace == "" {
		return nil, nil
	}
	query := `SELECT DISTINCT origin_git_common_dir FROM collab_rows
		 WHERE target_workspace = ? AND origin_git_common_dir != '' AND kind = ? AND expires_at > ?
		   AND namespace = ?`
	if unreadOnly {
		query += ` AND delivered_at = 0`
	}
	stmt, err := s.probeStmt(ctx, query)
	if err != nil {
		return nil, fmt.Errorf("collab: prepare origin lookup: %w", err)
	}
	rows, err := stmt.QueryContext(ctx, workspace, string(KindNote), now.UnixNano(), s.ns)
	if err != nil {
		return nil, fmt.Errorf("collab: look up origins: %w", err)
	}
	defer rows.Close()
	var stamps []string
	for rows.Next() {
		var stamp string
		if err := rows.Scan(&stamp); err != nil {
			return nil, fmt.Errorf("collab: scan origin: %w", err)
		}
		stamps = append(stamps, stamp)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("collab: look up origins: %w", err)
	}
	var owned []string
	for _, stamp := range stamps {
		if s.owns(stamp, workspace, now) {
			owned = append(owned, stamp)
		}
	}
	return owned, nil
}

// ownedRow reports whether a global row is visible to a reader without consent:
// its stamped origin verifies as one project with workspace. It is the per-row
// form of the scope, for a read that filters rows after fetching them (a thread's
// participants), and asks exactly the question ownedOrigins asks.
func (s *Store) ownedRow(r Row, workspace string, now time.Time) bool {
	return r.OriginGitCommonDir != "" && s.owns(r.OriginGitCommonDir, workspace, now)
}

// ownershipTTL is how long a verified answer is reused. The question is asked on
// every tool call's delivery probe and at every turn end, and answering it reads a
// handful of small files; a repository's layout changes on the scale of minutes
// (a worktree added or removed), so a short reuse costs no correctness worth
// having and saves the reads on the path that runs most.
const ownershipTTL = 30 * time.Second

// ownershipCacheMax bounds the cache. Entries are (stamp, workspace) pairs, so a
// daemon serving a few projects holds a few dozen; overflowing clears it rather
// than evicting, because a full clear is correct and the next call refills it.
const ownershipCacheMax = 256

type ownershipKey struct{ stamp, workspace string }

type ownershipAnswer struct {
	same bool
	at   time.Time
}

// ownership caches paths.SameCommonDir answers for one store.
//
// Concurrency: mu guards answers; safe for concurrent use. The zero value is
// ready to use.
type ownership struct {
	mu      sync.Mutex
	answers map[ownershipKey]ownershipAnswer
}

// owns reports whether stamp (a sender's verified common directory) is one
// project with the checkout at workspace, reusing a fresh answer when it has one.
func (s *Store) owns(stamp, workspace string, now time.Time) bool {
	key := ownershipKey{stamp, workspace}
	s.owned.mu.Lock()
	if a, ok := s.owned.answers[key]; ok && now.Sub(a.at) < ownershipTTL && !now.Before(a.at) {
		s.owned.mu.Unlock()
		return a.same
	}
	s.owned.mu.Unlock()

	// Verified outside the lock: it reads the disk, and two callers verifying the
	// same pair at once cost one redundant check, never a wrong answer.
	same := paths.SameCommonDir(stamp, workspace)

	s.owned.mu.Lock()
	defer s.owned.mu.Unlock()
	if s.owned.answers == nil || len(s.owned.answers) >= ownershipCacheMax {
		s.owned.answers = make(map[ownershipKey]ownershipAnswer, 8)
	}
	s.owned.answers[key] = ownershipAnswer{same: same, at: now}
	return same
}

// stampOrigin returns the verified git common directory of the sender's checkout,
// or "" when the sender's workspace is not a checkout this probe can verify. An
// unstamped row is ordinary cross-project mail: only a consenting reader sees it.
func stampOrigin(originWorkspace string) string {
	if originWorkspace == "" {
		return ""
	}
	c, ok := paths.CheckoutAt(originWorkspace)
	if !ok {
		return ""
	}
	return c.CommonDir
}
