package topology

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"path/filepath"

	"github.com/plumbkit/plumb/internal/paths"
	"github.com/plumbkit/plumb/internal/sqlitex"

	_ "modernc.org/sqlite" // register the SQLite driver
)

const schema = `
PRAGMA foreign_keys = ON;

CREATE TABLE IF NOT EXISTS topology_meta (
    key   TEXT PRIMARY KEY,
    value TEXT NOT NULL DEFAULT ''
);

CREATE TABLE IF NOT EXISTS topology_files (
    id            INTEGER PRIMARY KEY AUTOINCREMENT,
    path          TEXT    NOT NULL UNIQUE,
    language      TEXT    NOT NULL DEFAULT '',
    mtime_ns      INTEGER NOT NULL DEFAULT 0,
    content_hash  TEXT    NOT NULL DEFAULT '',
    extractor_ver TEXT    NOT NULL DEFAULT '',
    indexed_at    INTEGER NOT NULL DEFAULT 0,
    error_msg     TEXT    NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS idx_tf_path ON topology_files(path);

CREATE TABLE IF NOT EXISTS topology_nodes (
    id         INTEGER PRIMARY KEY AUTOINCREMENT,
    file_id    INTEGER NOT NULL REFERENCES topology_files(id) ON DELETE CASCADE,
    kind       TEXT    NOT NULL,
    name       TEXT    NOT NULL DEFAULT '',
    qualified  TEXT    NOT NULL DEFAULT '',
    signature  TEXT    NOT NULL DEFAULT '',
    start_line INTEGER NOT NULL DEFAULT 0,
    end_line   INTEGER NOT NULL DEFAULT 0,
    docstring  TEXT    NOT NULL DEFAULT '',
    language   TEXT    NOT NULL DEFAULT '',
    -- Byte-precise declaration span (see topology.Node). has_bytes=0 ⇒ the
    -- byte/column columns are absent and consumers fall back to the line range.
    has_bytes      INTEGER NOT NULL DEFAULT 0,
    start_byte     INTEGER NOT NULL DEFAULT 0,
    end_byte       INTEGER NOT NULL DEFAULT 0,
    start_col      INTEGER NOT NULL DEFAULT 0,
    end_col        INTEGER NOT NULL DEFAULT 0,
    -- Optional doc-comment byte span; present only when doc_end_byte > doc_start_byte.
    doc_start_byte INTEGER NOT NULL DEFAULT 0,
    doc_end_byte   INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS idx_tn_file ON topology_nodes(file_id);
CREATE INDEX IF NOT EXISTS idx_tn_name ON topology_nodes(name);
CREATE INDEX IF NOT EXISTS idx_tn_kind ON topology_nodes(kind);

CREATE TABLE IF NOT EXISTS topology_edges (
    id         INTEGER PRIMARY KEY AUTOINCREMENT,
    from_id    INTEGER NOT NULL REFERENCES topology_nodes(id) ON DELETE CASCADE,
    to_id      INTEGER NOT NULL REFERENCES topology_nodes(id) ON DELETE CASCADE,
    kind       TEXT    NOT NULL,
    confidence REAL    NOT NULL DEFAULT 1.0,
    source     TEXT    NOT NULL DEFAULT 'extractor',
    -- Stable identity of the target for derived edges; never a node rowid.
    -- Format is target file path + NUL + qualified/name.
    to_identity TEXT    NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS idx_te_from ON topology_edges(from_id);
CREATE INDEX IF NOT EXISTS idx_te_to   ON topology_edges(to_id);
CREATE INDEX IF NOT EXISTS idx_te_identity ON topology_edges(source, to_identity);
CREATE INDEX IF NOT EXISTS idx_te_source_from ON topology_edges(source, from_id);

CREATE VIRTUAL TABLE IF NOT EXISTS topology_fts USING fts5(
    name,
    name_tokens,
    qualified,
    signature,
    docstring,
    path,
    kind,
    tokenize='unicode61 remove_diacritics 2'
);

-- Raw call sites, recorded per file BEFORE resolution. Cross-file call
-- resolution needs to see a call the extractor could not match, and today those
-- are dropped; this table is where they are kept.
--
-- Everything addressable across files is TEXT (qualifier, callee), never a node
-- rowid: an extractor sees one file, so a rowid could only ever name a callee in
-- that same file. enclosing_id is a rowid because the enclosing declaration IS in
-- this file and dies with it.
CREATE TABLE IF NOT EXISTS topology_call_sites (
    id           INTEGER PRIMARY KEY AUTOINCREMENT,
    file_id      INTEGER NOT NULL REFERENCES topology_files(id) ON DELETE CASCADE,
    enclosing_id INTEGER          REFERENCES topology_nodes(id) ON DELETE CASCADE,
    language     TEXT    NOT NULL DEFAULT '',
    site_kind    TEXT    NOT NULL DEFAULT 'call',
    callee       TEXT    NOT NULL DEFAULT '',
    -- NULL, not '', when the call has no qualifier: "no qualifier" and "an empty
    -- qualifier" are different facts and the resolver must not confuse them.
    qualifier    TEXT,
    start_byte   INTEGER NOT NULL DEFAULT 0,
    start_line   INTEGER NOT NULL DEFAULT 0,
    -- NULL when the call had no string-literal argument; '' when it had an empty one.
    first_string_arg TEXT,
    arg_idents   TEXT    NOT NULL DEFAULT '',
    arg_count    INTEGER NOT NULL DEFAULT 0,
    arg_spread   INTEGER NOT NULL DEFAULT 0,
    -- Go only: what the enclosing function's own declarations say about the
    -- qualifier when it is a local variable (CallSite.ReceiverType). '' when
    -- nothing is evident.
    receiver_type TEXT   NOT NULL DEFAULT '',
    -- The call resolver's outcome for the site (resolveBucket), written by every
    -- pass that reads it; -1 until a pass has. It is what lets a reader say that
    -- every call of a name resolved, rather than only list the ones that did.
    outcome      INTEGER NOT NULL DEFAULT -1
);
CREATE INDEX IF NOT EXISTS idx_tcs_file ON topology_call_sites(file_id);
-- Not for any query: without it, the cascade from topology_nodes scans every call site
-- in the index once per node deleted, on every re-index of a file.
CREATE INDEX IF NOT EXISTS idx_tcs_enclosing ON topology_call_sites(enclosing_id);
CREATE INDEX IF NOT EXISTS idx_tcs_lookup ON topology_call_sites(language, site_kind, qualifier);
CREATE INDEX IF NOT EXISTS idx_tcs_callee ON topology_call_sites(language, callee);

-- Opt-in semantic-search cache: one row per (embedding model, content hash).
-- Keyed by content hash (not node id) so it survives re-indexing and shares a
-- vector across identical symbol text. Populated lazily when a symbol appears as
-- a topology_search rerank candidate. vector is dim little-endian float32s.
CREATE TABLE IF NOT EXISTS topology_embeddings (
    model        TEXT    NOT NULL,
    content_hash TEXT    NOT NULL,
    dim          INTEGER NOT NULL,
    vector       BLOB    NOT NULL,
    PRIMARY KEY (model, content_hash)
);
`

// SchemaVersion is the current on-disk topology schema version, persisted in
// PRAGMA user_version. topology.db is a REBUILDABLE index, so there is no
// data-preserving migration path: when the on-disk version is older, the
// topology tables are DROPped and recreated, and the indexer repopulates them
// on the resync that runs at every attach.
//
// Bump it when the TABLES change, or what this package writes to them. An extractor
// that changes needs no bump: every file row carries the version of the extractor that
// read it, and only that language's files are read again (extractor_version.go). The
// entries below that say an unchanged file is never re-extracted predate that.
//
// Version 2 exists because uncovered-language stamping cannot backfill itself.
// An uncovered file is stored with an EMPTY content hash — that is what makes it
// re-index for free once an extractor lands — but isStale compares the stored
// hash against the newly computed one, and for an uncovered file that one is
// empty too. So a row written before this feature, carrying no language and no
// hash, sees two empty hashes and an unchanged mtime: it is never re-examined
// and its language is never stamped. Report then counts it as `unrecognised`
// rather than `not covered: ruby (683)` — precisely the confidently-wrong answer
// this feature exists to remove, only relabelled. Bumping the version drops the
// tables so every row is written afresh.
//
// History:
//
//	0 — pre-versioned (every release up to 0.9.21)
//	1 — added byte/column declaration spans + doc-comment spans to topology_nodes
//	2 — uncovered-language stamping: rows indexed before it carry language='' and
//	    content_hash='', which is indistinguishable from an unrecognised file and
//	    cannot heal on its own (see below)
//	3 — topology_call_sites: raw, pre-resolution call sites. A row written before
//	    this version has no sites at all, and nothing about it says so — the
//	    absence of a call site is indistinguishable from a file with no calls — so
//	    the table cannot backfill itself either. Same reasoning as 2.
//	4 — derived edge target identity: the to_identity column lets scoped lifecycle
//	    passes repoint edges after the target file's node rowids are replaced.
//	5 — route recovery inputs: Python decorator sites (site_kind 'decorator') and
//	    an arg_idents cap raised from 8 to 32. An unchanged file is never
//	    re-extracted, so without the bump its rows would keep the truncated
//	    argument list and no decorator sites — indistinguishable from a file
//	    that has none. Same reasoning as 2.
//	6 — Go call-site qualifiers for receivers with no name (topology.QualifierOpaque,
//	    the indexed suffix) and bare calls of a name the function declares itself
//	    (topology.QualifierLocal). A site written before it stored those with an
//	    empty qualifier, which the same-package resolver reads as a bare call, so
//	    an unchanged file would keep producing false edges. Same reasoning as 2.
//	7 — topology_call_sites.receiver_type: the type a Go call's local receiver was
//	    declared with, or that its qualifier is declared more than once. A site
//	    written before it has none, and an unchanged file is never re-extracted.
//	8 — topology_call_sites.outcome, the resolver's per-site outcome, and an index
//	    on (language, callee). CREATE IF NOT EXISTS cannot add a column to an
//	    existing table, so the table is recreated.
//	9 — Python, TypeScript and JavaScript call and import-binding sites (site_kind
//	    'call' and 'binding') for the module resolver, and their members qualified
//	    by container (Class.method). An unchanged file is never re-extracted, so
//	    without the bump its rows would keep no sites and unqualified names, whose
//	    shared identities the cross-file edge restore cannot tell apart. Same
//	    reasoning as 2.
//	10 — a `.h` that declares Objective-C is read by the Objective-C extractor
//	    (refineExtractor), where C's had read it as functions and variables with
//	    no classes or methods. An unchanged file is never re-extracted, so
//	    without the bump its rows would keep language 'c' and the misread
//	    symbols. Same reasoning as 2.
//	11 — Swift is read by the pure-Go extractor, where a bundled WASM grammar
//	    had read it. An unchanged file is never re-extracted, so without the bump
//	    an index would mix the two engines' symbols for good. Same reasoning as 2.
const SchemaVersion = 11

// topologyTables are the topology tables/virtual tables, listed so the version
// gate can DROP them in dependency order (children before parents). The
// embeddings cache is rebuildable too but is keyed by content hash, not node id,
// so it is intentionally preserved across a schema recreate.
//
// topology_call_sites leads the list because it references BOTH topology_nodes
// and topology_files: a child listed after either parent would survive the
// parent's DROP on the next version bump and orphan its rows.
var topologyTables = []string{
	"topology_call_sites",
	"topology_edges",
	"topology_fts",
	"topology_nodes",
	"topology_files",
	"topology_meta",
}

// DBPath returns the canonical path to the topology database for the given workspace.
func DBPath(workspace string) string {
	return filepath.Join(workspace, ".plumb", "topology.db")
}

// openDB opens or creates the topology SQLite database at path and applies the
// schema. Returns a ready-to-use *sql.DB.
//
// The index is left multi-connection: it is read far more than written, and
// with the pragmas carried in the DSN by sqlitex every pooled connection is
// configured identically. foreign_keys in particular must reach all of them —
// topology_edges declares ON DELETE CASCADE, which silently no-ops on any
// connection where the pragma is off, orphaning rows on every re-index.
func openDB(path string) (*sql.DB, error) {
	// Open first: sqlitex creates the .plumb/ directory, which ensureGitignore
	// then writes into.
	db, err := sqlitex.Open(path, sqlitex.Options{})
	if err != nil {
		return nil, fmt.Errorf("topology: open db: %w", err)
	}
	if err := ensureGitignore(filepath.Dir(path)); err != nil {
		slog.Warn("topology: ensure .gitignore", "dir", filepath.Dir(path), "err", err)
	}
	if err := initDB(db); err != nil {
		db.Close()
		return nil, err
	}
	return db, nil
}

// ensureGitignore makes sure dir/.gitignore excludes the topology database and
// its SQLite sidecar files. The index is a rebuildable, high-churn binary that
// must never be committed, even in workspaces that deliberately track .plumb/.
// Idempotent: it appends only the entries that are missing and is a no-op once
// they are all present. Best-effort — the caller logs and continues on error.
func ensureGitignore(dir string) error {
	return paths.EnsureGitignoreEntries(dir,
		"# plumb topology index (rebuildable; do not commit)",
		[]string{"topology.db", "topology.db-wal", "topology.db-shm"})
}

func initDB(db *sql.DB) error {
	if err := ensureSchemaVersion(db); err != nil {
		return err
	}
	if _, err := db.Exec(schema); err != nil {
		return fmt.Errorf("topology: apply schema: %w", err)
	}
	return nil
}

// ensureSchemaVersion gates the rebuildable topology schema on PRAGMA
// user_version. A fresh database (version 0 with no node table) is simply
// stamped at the current version; an existing database stamped below the current
// version has its topology tables dropped and recreated (the indexer repopulates
// them on the next resync). The DROP must precede the CREATE-IF-NOT-EXISTS
// schema, because CREATE TABLE IF NOT EXISTS never alters a table that already
// has the old column set — an INSERT naming the new columns would then fail.
func ensureSchemaVersion(db *sql.DB) error {
	version, err := sqlitex.Version(db)
	if err != nil {
		return err
	}
	if version >= SchemaVersion {
		return nil
	}
	if version > 0 || hasNodesTable(db) {
		for _, t := range topologyTables {
			if _, err := db.Exec(`DROP TABLE IF EXISTS ` + t); err != nil { //nolint:gosec // G202: t is a fixed package constant, never user data
				return fmt.Errorf("topology: dropping %s for schema upgrade: %w", t, err)
			}
		}
		// The dropped tables are now free pages, and all that is left to copy is
		// the embeddings cache: this is the cheapest moment to hand them back.
		compactIfSparse(context.Background(), db, slog.With("cause", "schema upgrade"), compactMinFreeBytes)
	}
	return sqlitex.StampVersion(db, SchemaVersion)
}

// hasNodesTable reports whether a topology_nodes table already exists, used to
// distinguish a brand-new database (no tables, version 0) from a pre-versioned
// one carrying the old column set.
func hasNodesTable(db *sql.DB) bool {
	var name string
	err := db.QueryRow(
		`SELECT name FROM sqlite_master WHERE type='table' AND name='topology_nodes'`).Scan(&name)
	return err == nil
}
