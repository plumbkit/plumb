package sessionstate

// retention.go — when the expendable rows of a serve are reclaimed.
//
// Split from db.go by responsibility: db.go owns the live queries, this file
// owns the one question of when a row may be deleted.

import (
	"database/sql"
	"fmt"
	"strings"
	"time"
)

// expendableTables lists every table Prune reclaims, each keyed by proxy session
// ID. session_names and resume_credential are deliberately absent: see Prune.
var expendableTables = []string{
	"read_tracking",
	"pinned_workspace",
	"logical_agent",
	"declared_linkage",
	"declaration_refusal",
	"connection_state",
}

// Prune reclaims the EXPENDABLE state of every serve that has been gone for
// longer than the TTL: not connected now (live), not seen connected since
// olderThan, and with no row of its own written since olderThan. nil-safe.
//
// A serve is reclaimed WHOLE or not at all. Its rows are one routing state — the
// identities it committed, the roots its agents chose, the declarations it made
// and refused — and deleting some of them by age while keeping the rest builds a
// state nobody ever had: an agent whose pin row is gone while its committed row
// survives, or a connection that reads as unshared because one agent's row aged
// out first. A row's own age says nothing about whether its serve is still
// there: a pin is written once and then held for as long as the conversation
// works, which is why a connected serve's rows are never reclaimed, however old.
//
// Connected is a fact this store keeps (connection_state.last_seen_at), not only
// the caller's live list. The live list names serves connected to THIS daemon at
// this pass, so a serve that is between connections at that moment — reconnecting
// after a dropped transport, or after a daemon restart — is not in it. Each pass
// therefore first stamps every live serve as seen now, and a serve that drops off
// the list is reclaimed only once the TTL has passed since it was last seen. For
// the same reason the daemon calls this only from its idle reaper, never at
// startup (issue #525).
//
// session_names and resume_credential are not expendable. The identity row is
// the canonical proof of WHO a reconnecting serve is, the only thing that
// authorises it to resume its predecessor's ID, name and mailbox, so deleting it
// does not degrade a session, it forks one. The cost is one small row per proxy
// session, kept indefinitely, whose name stays reserved (see Reservations).
func (s *Store) Prune(olderThan time.Time, live ...string) error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return withTx(s.db, "prune", func(tx *sql.Tx) error {
		now := time.Now()
		for _, id := range live {
			if err := markConnected(tx, id, now); err != nil {
				return err
			}
		}
		gone, err := goneServes(tx, olderThan, live)
		if err != nil {
			return err
		}
		for _, id := range gone {
			for _, tbl := range expendableTables {
				// tbl comes from the constant list above, never from a caller.
				if _, err := tx.Exec(`DELETE FROM `+tbl+` WHERE proxy_session_id=?`, id); err != nil { //nolint:gosec // G202: tbl is a constant from the list above
					return fmt.Errorf("%s: %w", tbl, err)
				}
			}
		}
		return nil
	})
}

// goneServes lists the proxy sessions with expendable state whose newest sign of
// life — a connection stamp or any row they wrote — is older than olderThan, and
// which are not live now.
func goneServes(tx *sql.Tx, olderThan time.Time, live []string) ([]string, error) {
	args := []any{olderThan.UnixMilli()}
	var keep strings.Builder
	if len(live) > 0 {
		keep.WriteString(" AND proxy_session_id NOT IN (")
		for i, id := range live {
			if i > 0 {
				keep.WriteString(", ")
			}
			keep.WriteString("?")
			args = append(args, id)
		}
		keep.WriteString(")")
	}
	// keep is built only from "?" placeholders; the IDs travel as bound arguments.
	q := `SELECT proxy_session_id FROM (` + lastActivityUnion + `
UNION ALL SELECT proxy_session_id, last_seen_at FROM connection_state
UNION ALL SELECT proxy_session_id, MAX(updated_at) FROM declaration_refusal GROUP BY proxy_session_id)
GROUP BY proxy_session_id HAVING MAX(at) < ?` + keep.String()
	rows, err := tx.Query(q, args...) //nolint:gosec // G202: keep is a placeholder-only fragment, IDs are bound args
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// BackdateSession ages every EXPENDABLE row under a proxy session, its
// last-seen stamp included, for tests that need a serve gone longer than the TTL
// without sleeping. The identity record is left alone, as Prune leaves it. The
// list is Prune's own, so a test of the sweep can age, and so cover, every table
// it reclaims.
func (s *Store) BackdateSession(proxySessionID string, to time.Time) error {
	if s == nil || proxySessionID == "" {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, tbl := range expendableTables {
		set := `updated_at=?`
		args := []any{to.UnixMilli()}
		if tbl == "connection_state" {
			set += `, last_seen_at=?`
			args = append(args, to.UnixMilli())
		}
		args = append(args, proxySessionID)
		if _, err := s.db.Exec(`UPDATE `+tbl+` SET `+set+` WHERE proxy_session_id=?`, args...); err != nil { //nolint:gosec // G202: tbl and set are constants
			return fmt.Errorf("sessionstate: backdate %s: %w", tbl, err)
		}
	}
	return nil
}
