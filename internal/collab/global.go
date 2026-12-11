package collab

import (
	"errors"
	"os"
	"path/filepath"
	"time"

	"github.com/plumbkit/plumb/internal/paths"
	"github.com/plumbkit/plumb/internal/sqlitex"
)

// global.go holds the daemon-level store: where mail lives that no single
// workspace can be the home of.
//
// Two kinds of message land here.
//
//   - BOUND mail — every note addressed to a session whose identity is known, and
//     every reply in a thread that records its peer's identity — whichever
//     workspaces the two sessions are pinned to, the same one included. A bound
//     note follows the session it is bound to: that session reads it from
//     whatever workspace it pins next, a sibling worktree, an unrelated
//     repository or a submodule's worktree, without re-pinning back.
//     Only the daemon-level store can be reached from all of them, and only an
//     identity — never a workspace — decides who reads it (scope.go).
//   - UNBOUND mail to a session pinned in another workspace — a reply to a peer
//     that is not connected, placed by its thread's history — addressed by name
//     and scoped by the recipient's workspace, its repository family and its
//     consent, as it always was.
//
// "next" mail and a note to a name nobody holds stay in <workspace>/.plumb/
// collab.db: for them the place is the point. So do intents.
//
// THE PRIVACY PROPERTY THIS GIVES UP, deliberately. Before mail followed the
// agent, a message between two sessions of one workspace never left that
// workspace's directory. Bound mail now lives in the user's data directory, beside
// stats.db and session_state.db — which is also why deleting a worktree no longer
// deletes the threads its agents held: they belong to the agents, not to the
// checkout. What still holds: no session ever writes into ANOTHER project's
// directory (the class of bug the workspace-pin hardening closed), and a project
// that has not opted in to [collab] cross_project is protected from other
// projects' mail on both kinds.
//
//   - For unbound mail, consent is enforced on DELIVERY: a recipient whose
//     cross_project is off reads only the unbound rows its own repository family
//     wrote, so a row this package accepts is never handed to a project that
//     declined it.
//   - For bound mail, consent is enforced on WRITE: PutNote admits a bound note
//     only between two checkouts of one project (verified from the disk), with
//     the recipient project's confirmed consent, or as a reply to a participant
//     of its own thread (ErrNotAdmitted). A bound note is then read by identity
//     alone, so the workspace its recipient later pins is a label, not a gate.
//
// internal/tools' leave_note also checks the target's consent before it ever
// calls PutNote, so a send to an unconsenting project is refused up front with an
// honest reply rather than accepted and left to expire unread.
//
// The schema is identical to the per-workspace one, so the same Store type and
// every query serve both. Only the file location and the origin/target stamps
// differ.

// globalDBName is the daemon-level message store, kept in the data
// directory (persistent, alongside stats.db) rather than the state directory:
// like a per-workspace collab.db its rows are the only copy of the data, not a
// rebuildable index.
const globalDBName = "collab-xproject.db"

// GlobalDBPath returns the canonical path of the daemon-level store. The file
// keeps its historical name: older plumb binaries read and write the same one.
func GlobalDBPath() string { return filepath.Join(paths.DataDir(), globalDBName) }

// GlobalExists reports whether the daemon-level store already exists, without
// creating it. Delivery and prune paths call this first so a daemon whose
// sessions never send bound or cross-project mail never materialises the file.
func GlobalExists() bool {
	_, err := os.Stat(GlobalDBPath())
	return err == nil
}

// OpenGlobal opens or creates the daemon-level cross-project store. Only the
// send path should call it unconditionally; delivery and prune paths guard with
// GlobalExists first.
func OpenGlobal() (*Store, error) {
	if paths.DataDir() == "" {
		return nil, errors.New("collab: no data directory for the cross-project store")
	}
	return OpenGlobalAt(GlobalDBPath())
}

// OpenGlobalAt opens a cross-project store at an explicit path. Production uses
// OpenGlobal; this exists so tests can exercise the REAL daemon-level store
// semantics — an empty workspace, so IsGlobal reports true and the
// target-workspace addressing rules actually apply — without writing to the
// user's data directory.
func OpenGlobalAt(path string) (*Store, error) {
	db, err := sqlitex.Open(path, sqlitex.Options{PrivateDir: true})
	if err != nil {
		return nil, err
	}
	if err := initDB(db); err != nil {
		db.Close()
		return nil, err
	}
	// ws is deliberately empty: this store belongs to the daemon, not to any one
	// workspace, and nothing may treat it as a workspace's own database.
	return &Store{storeCore: &storeCore{db: db, ws: ""}}, nil
}

// OpenGlobalReadOnly opens the daemon-level cross-project store strictly for
// reading, without creating or migrating it.
//
// It exists for a reader outside the daemon process — today the TUI dashboard,
// which is a separate process talking to the daemon only over its control
// socket for a handful of live commands, so it has no access to the daemon's
// in-memory collabPool the way internal/cli's connSession does and must read
// collab-xproject.db off disk the same way OpenReadOnly lets `plumb mail` read
// a workspace's collab.db. Guard with GlobalExists first when "absent" is a
// normal answer rather than an error.
func OpenGlobalReadOnly() (*Store, error) {
	path := GlobalDBPath()
	if _, err := os.Stat(path); err != nil {
		return nil, err
	}
	db, err := sqlitex.OpenReadOnly(path, sqlitex.ReadOnlyOptions{BusyTimeout: 2 * time.Second})
	if err != nil {
		return nil, err
	}
	// ws is deliberately empty, as in OpenGlobalAt: this store belongs to the
	// daemon, not to any one workspace.
	return &Store{storeCore: &storeCore{db: db, ws: ""}}, nil
}

// IsGlobal reports whether this store is the daemon-level cross-project one.
// Used by callers that must refuse workspace-scoped semantics — notably
// AddresseeNext, which has no meaning across projects ("whoever attaches next"
// to which project?) and so is only ever resolved against a workspace store.
func (s *Store) IsGlobal() bool { return s != nil && s.ws == "" }
