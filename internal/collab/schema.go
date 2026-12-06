package collab

import (
	"database/sql"
	"fmt"

	"github.com/plumbkit/plumb/internal/sqlitex"
)

// schema.go holds collab.db's on-disk shape and the migration that brings an
// older file up to it. It is separate from the queries in store.go because the
// two answer different questions — what the table IS, versus what the mailbox
// DOES with it — and because the migration carries the constraint that shapes
// everything here: collab.db is NOT a rebuildable index. Its rows are the only
// copy of the data, so the schema may only ever grow, additively and in place.

const schema = `
CREATE TABLE IF NOT EXISTS collab_rows (
    id             INTEGER PRIMARY KEY AUTOINCREMENT,
    kind           TEXT    NOT NULL,
    author_session TEXT    NOT NULL DEFAULT '',
    author_id      TEXT    NOT NULL DEFAULT '',
    body           TEXT    NOT NULL DEFAULT '',
    path_globs     TEXT    NOT NULL DEFAULT '',
    addressee      TEXT    NOT NULL DEFAULT '',
    created_at     INTEGER NOT NULL DEFAULT 0,
    expires_at     INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS idx_collab_kind    ON collab_rows(kind);
CREATE INDEX IF NOT EXISTS idx_collab_expires ON collab_rows(expires_at);
CREATE INDEX IF NOT EXISTS idx_collab_author  ON collab_rows(author_id);
`

// chatColumns are every column added to collab_rows since the mailbox shipped:
// v2 turned a one-way note into a threaded, read-tracked message, and v3 added
// addressee_id, which binds a message to one particular session rather than to
// whoever happens to answer to its name.
//
// They are applied by ALTER TABLE rather than folded into the CREATE above so
// that an existing collab.db — which is NOT a rebuildable index; its rows are
// the only copy of the data — migrates in place instead of being dropped and
// recreated. Adding a column with a NOT NULL DEFAULT backfills every existing
// row, so an older note lands with an empty conversation, a zero delivered_at
// (i.e. unread), no origin workspace and no addressee id — exactly the values a
// note written before each of those existed should carry, and exactly what keeps
// it deliverable by name alone.
var chatColumns = []struct{ name, ddl string }{
	{"conversation_id", `ALTER TABLE collab_rows ADD COLUMN conversation_id TEXT NOT NULL DEFAULT ''`},
	{"delivered_at", `ALTER TABLE collab_rows ADD COLUMN delivered_at INTEGER NOT NULL DEFAULT 0`},
	{"delivered_to", `ALTER TABLE collab_rows ADD COLUMN delivered_to TEXT NOT NULL DEFAULT ''`},
	{"origin_workspace", `ALTER TABLE collab_rows ADD COLUMN origin_workspace TEXT NOT NULL DEFAULT ''`},
	{"target_workspace", `ALTER TABLE collab_rows ADD COLUMN target_workspace TEXT NOT NULL DEFAULT ''`},
	{"addressee_id", `ALTER TABLE collab_rows ADD COLUMN addressee_id TEXT NOT NULL DEFAULT ''`},
	// delivered_to_id is what makes a claim's record of its recipient an IDENTITY
	// rather than a name. delivered_to alone is a name, and names are reusable, so
	// using it to decide conversation membership let a session that later took a
	// departed claimant's name inherit that claimant's place in the thread. An
	// existing row backfills to '', which membershipPredicate reads as "this claim
	// predates identity" and falls back to the name for — the same shape
	// addressee_id already uses.
	//
	// That fallback is a bounded, deliberate concession: on a row claimed BEFORE
	// this column existed, a session taking the old claimant's name still passes
	// the membership check. Locking those rows out instead would refuse real
	// claimants their own threads, and every such row ages out at
	// intent_ttl_minutes, so the exposure ends with the TTL rather than persisting.
	{"delivered_to_id", `ALTER TABLE collab_rows ADD COLUMN delivered_to_id TEXT NOT NULL DEFAULT ''`},
	// origin_git_common_dir (v4) is the sender's verified git common directory,
	// stamped on a daemon-level note so a reader without cross_project consent can
	// still read mail from its own repository family (scope.go, #635). An existing
	// row backfills to '', which no reader treats as its own family: an older note
	// stays readable exactly by whoever could read it before.
	{"origin_git_common_dir", `ALTER TABLE collab_rows ADD COLUMN origin_git_common_dir TEXT NOT NULL DEFAULT ''`},
	// namespace (v5) is the private slice of the shared daemon a row was written
	// in (namespace.go). Every store is shared by every namespace — one *sql.DB per
	// file — so the namespace is carried by the ROW, and every read, claim and
	// delete a namespaced view makes binds it. An existing row backfills to '', the
	// default namespace, so a file written before namespaces existed reads exactly
	// as it did and the default store loses nothing.
	{"namespace", `ALTER TABLE collab_rows ADD COLUMN namespace TEXT NOT NULL DEFAULT ''`},
}

// chatIndexes accelerate the two hot chat queries: "what is unread for me" and
// "how many exchanges has this conversation had". Created after the columns
// exist, so they are separate from the base schema above.
//
// idx_collab_inbox_id is what keeps the delivery probe indexed now that a row is
// addressed EITHER by identity or, when unbound, by name. The addressing
// predicate is a disjunction over addressee_id (see addresseeMatch), and a name
// no longer sits in a top-level AND — so idx_collab_inbox, whose leading column
// is `addressee`, stops being usable and SQLite falls back to idx_collab_kind,
// i.e. `kind = 'note'`, which selects every row in the table.
//
// Verified with EXPLAIN QUERY PLAN on a real collab.db rather than reasoned
// about: without this index the plan is SEARCH ... USING INDEX idx_collab_kind;
// with it, MULTI-INDEX OR with BOTH arms served by idx_collab_inbox_id — the
// bound arm matches addressee_id = <id> and the unbound arm addressee_id = ”,
// which is an equality on the same leading column, so one index covers both.
//
// It matters most where it is least visible. This is the probe on every tool
// call and every turn-end wake, and under [collab] keep_delivered_notes the
// delivered rows are retained indefinitely: the predicate still filters them
// with delivered_at = 0, but unindexed the scan visits every one of them while
// the result stays tiny. idx_collab_inbox is kept — PendingNotes and the
// membership queries still lead with the name.
//
// idx_collab_delivered_id serves the one identity arm of membershipPredicate no
// other index leads with. Without it the arms cannot be a MULTI-INDEX OR, so the
// membership subquery in ConversationSummaries scans every row. Since mail
// follows the agent (PLAN-574) the daemon store holds every bound thread on the
// machine, and that scan ran on every workspace_sessions listing (PR #742
// review).
const chatIndexes = `
CREATE INDEX IF NOT EXISTS idx_collab_inbox ON collab_rows(addressee, delivered_at, expires_at);
CREATE INDEX IF NOT EXISTS idx_collab_inbox_id ON collab_rows(addressee_id, delivered_at, expires_at);
CREATE INDEX IF NOT EXISTS idx_collab_conv  ON collab_rows(conversation_id);
CREATE INDEX IF NOT EXISTS idx_collab_target ON collab_rows(target_workspace, origin_git_common_dir);
CREATE INDEX IF NOT EXISTS idx_collab_delivered_id ON collab_rows(delivered_to_id);
`

// schemaVersion is the current on-disk collab schema version, stamped in PRAGMA
// user_version. Unlike topology.db, collab.db is NOT a rebuildable index — its
// rows are the only copy of expiring advisory data — so a schema change must
// migrate additively rather than dropping the table. v1 was the initial shape;
// v2 added the chat columns and v3 addressee_id (see chatColumns), applied in
// place. v4 added origin_git_common_dir and idx_collab_target, which serves the
// read scope's per-call lookup of a workspace's sending repositories (scope.go).
// v5 added namespace, which scopes every row to the namespace it was written in.
//
// It has NO index of its own, deliberately. Measured with EXPLAIN QUERY PLAN on a
// populated table: every statement that filters on namespace also filters on a
// column that already has an index (addressee_id, conversation_id, author_id), and
// with a bare idx_collab_ns SQLite — which has no row statistics unless ANALYZE has
// run — preferred it for the exchange-budget count and the intent delete, trading
// a seek on conversation_id or author_id for a walk of every row in the namespace.
// Without it the planner keeps the old indexes for all of them and the probe,
// claim and snapshot still run MULTI-INDEX OR on idx_collab_inbox_id. The one
// statement that would use it, PurgeNamespace, is a rare retirement of a whole
// namespace on a table of expiring rows, and a scan there costs nothing that
// matters.
const schemaVersion = 5

func initDB(db *sql.DB) error {
	if _, err := db.Exec(schema); err != nil {
		return fmt.Errorf("collab: apply schema: %w", err)
	}
	if err := migrateChatColumns(db); err != nil {
		return err
	}
	if _, err := db.Exec(chatIndexes); err != nil {
		return fmt.Errorf("collab: apply chat indexes: %w", err)
	}
	// Stamped unconditionally: it records what wrote the file. The migration above
	// is driven by which columns actually exist rather than by this stamp, so a
	// file written by a future plumb and reopened by an older one cannot be
	// mis-migrated on the strength of a version number alone.
	return sqlitex.StampVersion(db, schemaVersion)
}

// migrateChatColumns adds any chat column the table is missing. It is driven by
// PRAGMA table_info rather than the stamped version so it is idempotent and safe
// to run on every open, including on an older file that a crashed migration left
// half-way, and on one written by a plumb that knew fewer columns than this.
func migrateChatColumns(db *sql.DB) error {
	have, err := collabRowsColumns(db)
	if err != nil {
		return err
	}
	for _, c := range chatColumns {
		if have[c.name] {
			continue
		}
		if _, err := db.Exec(c.ddl); err != nil {
			// SQLite has no ADD COLUMN IF NOT EXISTS, so the inspection above and
			// this ALTER are two steps another process opening the same collab.db can
			// slip between — the loser gets "duplicate column name" and, without this,
			// its whole Open fails on work that has in fact been done. Re-inspect
			// rather than matching the driver's message text: if the column is present
			// now, a peer added it and there is nothing left to do; if it is still
			// absent, the failure is genuine and propagates.
			if after, qErr := collabRowsColumns(db); qErr == nil && after[c.name] {
				continue
			}
			return fmt.Errorf("collab: add column %s: %w", c.name, err)
		}
	}
	return nil
}

// collabRowsColumns returns the set of column names currently on collab_rows.
// It drives the migration, which must be decided by what the table actually has
// rather than by the stamped schema version.
func collabRowsColumns(db *sql.DB) (map[string]bool, error) {
	rows, err := db.Query(`SELECT name FROM pragma_table_info('collab_rows')`)
	if err != nil {
		return nil, fmt.Errorf("collab: inspect collab_rows: %w", err)
	}
	defer rows.Close()
	out := make(map[string]bool)
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, fmt.Errorf("collab: inspect collab_rows: %w", err)
		}
		out[name] = true
	}
	return out, rows.Err()
}
