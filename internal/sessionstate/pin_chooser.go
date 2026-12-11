package sessionstate

// pin_chooser.go — who set a proxy session's CONNECTION pin.
//
// A connection that several conversations share (Claude desktop runs one plumb
// serve for every conversation) has one connection-level pin, and the daemon must
// not hand it to a conversation that did not set it: a conversation opened in
// project B that inherits the pin another one set to project A works in A. So the
// connection's pin row records WHO set it, and a restarted daemon routes from that
// row, not from whichever identity happens to call first.

import (
	"database/sql"
	"fmt"
	"time"
)

// PinChooserAnonymous is the chooser recorded for a connection pin an explicit
// session_start set with no identity at all. It is not a valid conversation id
// (identities never contain parentheses), so it cannot be mistaken for one.
const PinChooserAnonymous = "(anonymous)"

// PinSourceKept is the origin of a per-agent row written for an agent that was
// working in the connection's project when ANOTHER conversation moved the
// connection: the agent keeps that root, as its own, rather than being moved
// along with the connection. It is not an explicit session_start, so it is not
// sticky, but it is not a follower row either, so it restores.
const PinSourceKept PinSource = "kept"

// migrateV13 adds pinned_workspace.chosen_by: the conversation (the linkage, the
// part of a logical-agent id before `/`) whose explicit session_start set the
// connection's pin, PinChooserAnonymous for an explicit session_start with no
// identity, and "" when nobody chose it (the client's roots, a restore, or a row
// written before this column existed). Only the connection-level row (agent "")
// carries one. Additive and idempotent in its own right: a column that already
// exists is skipped.
func migrateV13(tx *sql.Tx) error {
	have, err := columnExists(tx, "pinned_workspace", "chosen_by")
	if err != nil {
		return fmt.Errorf("sessionstate: migrate v13 (pinned_workspace.chosen_by): %w", err)
	}
	if have {
		return nil
	}
	if _, err := tx.Exec(`ALTER TABLE pinned_workspace ADD COLUMN chosen_by TEXT NOT NULL DEFAULT ''`); err != nil {
		return fmt.Errorf("sessionstate: migrate v13 (pinned_workspace.chosen_by): %w", err)
	}
	return nil
}

// SetPinChooser records who set the connection pin currently persisted under
// proxySessionID, provided that pin is still workspace: a chooser is a fact about
// one pin, and must never be stamped onto a newer pin it did not set. A pin that
// moves clears its chooser in the same statement (UpsertPinForAgent), so a row
// whose chooser was never set reads as unchosen. nil-safe; a no-op when no such
// row exists.
func (s *Store) SetPinChooser(proxySessionID, workspace, chooser string) error {
	if s == nil || proxySessionID == "" || workspace == "" {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.Exec(
		`UPDATE pinned_workspace SET chosen_by=?, chosen_root=workspace, updated_at=?
		 WHERE proxy_session_id=? AND logical_agent_id='' AND workspace=?`,
		chooser, time.Now().UnixMilli(), proxySessionID, workspace,
	)
	if err != nil {
		return fmt.Errorf("sessionstate: set pin chooser: %w", err)
	}
	return nil
}

// LoadPinChooser returns who set the connection pin persisted under
// proxySessionID, when that pin is workspace; "" otherwise (no row, another root,
// or a pin nobody chose). nil-safe.
func (s *Store) LoadPinChooser(proxySessionID, workspace string) (string, error) {
	if s == nil || proxySessionID == "" || workspace == "" {
		return "", nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var chooser string
	err := s.db.QueryRow(
		`SELECT `+chooserColumn+` FROM pinned_workspace WHERE proxy_session_id=? AND logical_agent_id='' AND workspace=?`,
		proxySessionID, workspace,
	).Scan(&chooser)
	switch err {
	case nil:
		return chooser, nil
	case sql.ErrNoRows:
		return "", nil
	default:
		return "", fmt.Errorf("sessionstate: load pin chooser: %w", err)
	}
}
