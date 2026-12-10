package topology

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"

	"github.com/plumbkit/plumb/internal/config"
	"github.com/plumbkit/plumb/internal/fswatch"
	"github.com/plumbkit/plumb/internal/paths"
)

// Store is the public API for topology. It owns a database connection and
// an Indexer. Obtain one via Open; release resources with Close.
//
// Concurrency: Store is safe for concurrent use after Open returns.
type Store struct {
	workspace string
	db        *sql.DB
	idx       *Indexer
	watcher   *fsWatcher // nil when [topology] watch is off or the OS watcher could not start
	// closed is set by Close, so a holder of a stale handle can tell it must
	// re-acquire rather than query a closed database.
	closed atomic.Bool
}

// Open opens or creates the topology index for workspace. It starts the
// background indexer automatically. The caller must call Close when done.
func Open(workspace string, cfg config.TopologyConfig, exts []Extractor) (*Store, error) {
	return OpenWith(workspace, cfg, exts, nil)
}

// OpenWith is Open with the daemon's shared file-watcher hub: the store's
// watcher subscribes to the root's one OS watcher instead of opening its own.
// A nil hub opens a private watcher, as Open does.
func OpenWith(workspace string, cfg config.TopologyConfig, exts []Extractor, hub *fswatch.Hub) (*Store, error) {
	if workspace == "" {
		return nil, errors.New("topology: workspace path is empty")
	}
	dbPath := DBPath(workspace)
	db, err := openDB(dbPath)
	if err != nil {
		return nil, err
	}
	excludes := sanitizeExcludePatterns(workspace, cfg.ExcludePatterns)
	idx := newIndexer(workspace, db, exts, cfg.MaxFileSizeBytes, cfg.ResyncIntervalMinutes)
	idx.resyncBatch = cfg.ResyncBatch
	idx.resyncPause = time.Duration(cfg.ResyncPauseMs) * time.Millisecond
	idx.extractTimeout = time.Duration(cfg.ExtractTimeoutSeconds) * time.Second
	idx.excludePatterns = excludes
	idx.indexWorktrees = cfg.IndexWorktrees
	idx.built = loadBuilt(context.Background(), db)
	s := &Store{workspace: workspace, db: db, idx: idx}

	var watcher *fsWatcher
	if cfg.Watch {
		w, werr := newFSWatcher(workspace, s, excludes, cfg.IndexWorktrees, hub)
		switch {
		case werr != nil && cfg.ResyncIntervalMinutes == 0:
			// Both freshness paths are off: the index refreshes only at startup
			// and on plumb's own writes. Respected, because 0 is an explicit
			// setting, but said loudly.
			slog.Warn("topology: file watcher unavailable and resync_interval_minutes is 0; the index will not see external changes until the next start",
				"workspace", workspace, "err", werr)
		case werr != nil:
			slog.Warn("topology: file watcher unavailable; falling back to periodic resync",
				"workspace", workspace, "err", werr, "interval_minutes", cfg.ResyncIntervalMinutes)
		default:
			// Event-driven freshness replaces time-based polling: suppress the
			// periodic resync. A full resync still runs once at startup (Indexer.Start)
			// and whenever the OS reports dropped/overflowed events. Should the
			// watcher fail for good, it falls back to the configured interval.
			idx.resyncMins = 0
			w.fallbackEvery = time.Duration(cfg.ResyncIntervalMinutes) * time.Minute
			s.watcher = w
			watcher = w
		}
	}

	idx.Start() // starts the consumer and enqueues the initial full resync
	if watcher != nil {
		watcher.Start() // begin watching once the consumer is ready
	}
	return s, nil
}

// Close stops the indexer and closes the database. Safe to call from any
// goroutine; subsequent calls are no-ops.
func (s *Store) Close() error {
	s.closed.Store(true)
	if s.watcher != nil {
		s.watcher.Stop() // stop enqueuing before the indexer drains and the db closes
	}
	s.idx.Stop()
	return s.db.Close()
}

// Closed reports whether Close has been called. A store the daemon pool drained
// or re-opened is closed; its holder re-acquires.
func (s *Store) Closed() bool { return s.closed.Load() }

// Enqueue schedules a file for re-indexing. path may be absolute or workspace-relative.
// Non-blocking; drops silently if the queue is full.
// When the file no longer exists on disk, processUpsert detects the ENOENT and
// automatically routes to processDelete — callers do not need a separate delete call.
func (s *Store) Enqueue(path string) {
	rel := s.toRelative(path)
	s.idx.Enqueue(rel, opUpsert)
}

// Resync triggers a full workspace resync in the background.
func (s *Store) Resync() {
	s.idx.Enqueue("", opResync)
}

// nodeColumns is the SELECT projection shared by every Node-returning query in
// this package. It must stay in sync with scanNode's Scan order.
const nodeColumns = `n.id, n.kind, n.name, n.qualified, n.signature, n.docstring,
	       n.start_line, n.end_line, n.language, f.path,
	       n.has_bytes, n.start_byte, n.end_byte, n.start_col, n.end_col, n.doc_start_byte, n.doc_end_byte`

// scanNode reads one topology_nodes row (projected via nodeColumns) into a Node.
func scanNode(rows *sql.Rows) (Node, error) {
	var n Node
	var kind string
	var hasBytes int
	if err := rows.Scan(&n.ID, &kind, &n.Name, &n.Qualified, &n.Signature, &n.Docstring,
		&n.StartLine, &n.EndLine, &n.Language, &n.Path,
		&hasBytes, &n.StartByte, &n.EndByte, &n.StartCol, &n.EndCol, &n.DocStartByte, &n.DocEndByte); err != nil {
		return Node{}, err
	}
	n.Kind = NodeKind(kind)
	n.HasBytes = hasBytes != 0
	return n, nil
}

// SymbolsInFile returns the indexed symbols for a single file, ordered by start
// line. path may be absolute, a file:// URI, or workspace-relative. Returns an
// empty slice (no error) when the file is not in the index.
func (s *Store) SymbolsInFile(ctx context.Context, path string) ([]Node, error) {
	rel := s.toRelative(paths.URIToPath(path))
	rows, err := s.db.QueryContext(ctx, `
		SELECT `+nodeColumns+`
		FROM topology_nodes n
		JOIN topology_files f ON f.id = n.file_id
		WHERE f.path = ?
		ORDER BY n.start_line`, rel)
	if err != nil {
		return nil, fmt.Errorf("topology: symbols in file: %w", err)
	}
	defer rows.Close()
	var out []Node
	for rows.Next() {
		n, scanErr := scanNode(rows)
		if scanErr != nil {
			continue
		}
		out = append(out, n)
	}
	return out, rows.Err()
}

// Search performs a ranked FTS5 search over the topology index.
func (s *Store) Search(ctx context.Context, query string, opts SearchOpts) ([]SearchResult, error) {
	return Search(ctx, s.db, query, opts)
}

// TestsInDirs returns the indexed test nodes (KindTest) whose file sits directly
// in one of the given workspace-relative directories. It is the recall booster
// for topology_affected: an extractor only emits intra-file call edges, so a
// test in a sibling file (Go `foo_test.go`, Python `test_foo.py`) that exercises
// a changed symbol is not graph-connected — but it is co-located, which is a
// strong (if heuristic) signal it should be run. Directories are compared by
// exact parent match, so subdirectory tests are not pulled in.
func (s *Store) TestsInDirs(ctx context.Context, dirs []string) ([]Node, error) {
	if len(dirs) == 0 {
		return nil, nil
	}
	want := make(map[string]bool, len(dirs))
	for _, d := range dirs {
		want[d] = true
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT `+nodeColumns+`
		FROM topology_nodes n
		JOIN topology_files f ON f.id = n.file_id
		WHERE n.kind = ?`, string(KindTest))
	if err != nil {
		return nil, fmt.Errorf("topology: tests in dirs: %w", err)
	}
	defer rows.Close()
	var out []Node
	for rows.Next() {
		n, scanErr := scanNode(rows)
		if scanErr != nil {
			continue
		}
		if !want[filepath.Dir(n.Path)] {
			continue
		}
		out = append(out, n)
	}
	return out, rows.Err()
}

// NodesByKind returns every indexed node of the given kinds, with docstrings
// populated, ordered by path then start line. It is the enumeration primitive
// behind the curated structural_query checks (undocumented exports, long
// functions, …) that scan the index by symbol category rather than by name.
// Returns an empty slice when no kinds are supplied or none match.
func (s *Store) NodesByKind(ctx context.Context, kinds ...NodeKind) ([]Node, error) {
	if len(kinds) == 0 {
		return nil, nil
	}
	placeholders := make([]string, len(kinds))
	args := make([]any, len(kinds))
	for i, k := range kinds {
		placeholders[i] = "?"
		args[i] = string(k)
	}
	// G202 is a false positive here: the only thing concatenated into the SQL is
	// the "?,?,…" placeholder list; the kind values are bound parameters (args),
	// never interpolated.
	//nolint:gosec // G202: placeholders are bound-parameter markers, not user data.
	query := `
		SELECT ` + nodeColumns + `
		FROM topology_nodes n
		JOIN topology_files f ON f.id = n.file_id
		WHERE n.kind IN (` + strings.Join(placeholders, ",") + `)
		ORDER BY f.path, n.start_line`
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("topology: nodes by kind: %w", err)
	}
	defer rows.Close()
	var out []Node
	for rows.Next() {
		n, scanErr := scanNode(rows)
		if scanErr != nil {
			continue
		}
		out = append(out, n)
	}
	return out, rows.Err()
}

// ExtractFile re-parses the CURRENT content of path with the matching
// structural extractor and returns its nodes, WITHOUT touching the persisted
// index. Unlike SymbolsInFile (which reads the possibly-stale index), this
// reflects the file exactly as it is on disk right now — the property a
// symbol-edit fallback needs when the language server cannot parse the file.
// Returns (nil, nil) when no extractor handles the path.
func (s *Store) ExtractFile(ctx context.Context, path string) ([]Node, error) {
	nodes, _, err := s.ExtractFileGraph(ctx, path)
	return nodes, err
}

// ExtractFileGraph is ExtractFile that also returns the edges the extractor drew
// between the nodes. Nothing is persisted, so no ID has been assigned: an edge's
// FromID and ToID are 0-based indices into the returned nodes slice, as every
// extractor emits them. The symbol-edit fallback reads the containment edges for
// the links no span carries — a Rust method is linked to its type through an
// `impl` block that is not a node of its own.
func (s *Store) ExtractFileGraph(ctx context.Context, path string) ([]Node, []Edge, error) {
	rel := s.toRelative(paths.URIToPath(path))
	abs := rel
	if !filepath.IsAbs(abs) {
		abs = filepath.Join(s.workspace, rel)
	}
	src, ex, _, _, err := s.idx.readAndHash(abs, rel)
	if err != nil {
		return nil, nil, err
	}
	out, err := s.idx.extractFile(ctx, ex, rel, src)
	return out.nodes, out.edges, err
}

// ExtractSource parses src as the content of relPath with the matching
// structural extractor and returns its nodes, WITHOUT reading the file or
// touching the persisted index. It is ExtractFile for a caller that already holds
// the bytes it must stay consistent with (a snapshot it is about to slice), so the
// spans it returns describe exactly those bytes and not a later version of the
// file. Returns (nil, nil) when no extractor handles relPath.
func (s *Store) ExtractSource(ctx context.Context, relPath string, src []byte) ([]Node, error) {
	rel := s.toRelative(paths.URIToPath(relPath))
	ex := findExtractor(rel, s.idx.extractors)
	if ex == nil {
		return nil, nil
	}
	ex = refineExtractor(ex, rel, src, s.idx.extractors)
	out, err := s.idx.extractFile(ctx, ex, rel, src)
	return out.nodes, err
}

// IndexedContentHash returns the SHA-256 (hex) of the content the index last
// parsed for relPath: the hash its recorded nodes and line spans describe. ok is
// false when the file is not indexed or was recorded without a parse (an
// extraction error, or no extractor), in which case its spans describe nothing.
// A caller compares it with the hash of bytes it holds to learn whether the
// index's spans are still true of them.
func (s *Store) IndexedContentHash(ctx context.Context, relPath string) (hash string, ok bool, err error) {
	rel := s.toRelative(paths.URIToPath(relPath))
	err = s.db.QueryRowContext(ctx, `SELECT content_hash FROM topology_files WHERE path = ?`, rel).Scan(&hash)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("topology: indexed content hash: %w", err)
	}
	return hash, hash != "", nil
}

// Root returns the canonical workspace root this store indexes. A caller that
// answers for one agent compares it with that agent's own root before trusting
// the index: a store opened for one root says nothing true about another.
func (s *Store) Root() string { return s.workspace }

// Explore performs a bounded BFS neighbourhood from the named symbol.
func (s *Store) Explore(ctx context.Context, name string, opts ExploreOpts) (*Neighbourhood, error) {
	return Explore(ctx, s.db, name, opts)
}

// Impact performs a bidirectional BFS around the named symbol.
func (s *Store) Impact(ctx context.Context, name string, opts ImpactOpts) (*ImpactResult, error) {
	return Impact(ctx, s.db, name, opts)
}

// ResolveNodes returns the indexed nodes matching name (optionally narrowed by
// hint), ordered deterministically. The tools use it to disambiguate a symbol
// name to a specific node before starting an ID-correct traversal.
func (s *Store) ResolveNodes(ctx context.Context, name string, hint NodeHint) ([]Node, error) {
	return ResolveNodes(ctx, s.db, name, hint)
}

// ResolveSelector is ResolveNodes classified as none, one or ambiguous. See
// selector_resolution.go.
func (s *Store) ResolveSelector(ctx context.Context, name string, hint NodeHint) (SelectorResolution, error) {
	return ResolveSelector(ctx, s.db, name, hint)
}

// ExploreFrom performs a bounded BFS from an already-resolved centre node.
func (s *Store) ExploreFrom(ctx context.Context, centre Node, opts ExploreOpts) (*Neighbourhood, error) {
	return ExploreFrom(ctx, s.db, centre, opts)
}

// TypeMembers returns the indexed member symbols (methods, fields) belonging to
// a type node.
func (s *Store) TypeMembers(ctx context.Context, centre Node, limit int) ([]Node, error) {
	return TypeMembers(ctx, s.db, centre, limit)
}

// ImpactFrom performs a bidirectional BFS from an already-resolved centre node.
func (s *Store) ImpactFrom(ctx context.Context, centre Node, opts ImpactOpts) (*ImpactResult, error) {
	return ImpactFrom(ctx, s.db, centre, opts)
}

// PackageGraph builds the directory-granularity import graph backing
// package-level reachability (topology_impact mode="reachability").
func (s *Store) PackageGraph(ctx context.Context) (*PackageGraph, error) {
	return LoadPackageGraph(ctx, s.db)
}

// Status returns a snapshot of the index health.
func (s *Store) Status() Status {
	return Report(s.db, s.workspace, s.idx)
}

// Health returns the indexer's liveness without Status's database census, so a
// tool can check it on every call.
func (s *Store) Health() Health {
	return healthOf(s.idx)
}

// AdmitCallGraph reports whether function-level, cross-file call answers are
// available for a subject in this workspace, and carries the wording to show
// when they are not. See callgraph.go for the rule.
//
// Derived call edges are opt-in per traversal: ExploreOpts.IncludeDerivedCalls
// and ImpactOpts.IncludeDerivedCalls default to false, and a consumer sets them
// only from an admission on the traversal's own subject — DerivedCallsAdmittedFor
// for a node-centred traversal, AdmitLanguage for a workspace-wide one.
func (s *Store) AdmitCallGraph(ctx context.Context, subject CallGraphSubject) (CallGraphAdmission, error) {
	return AdmitCallGraph(ctx, s.db, subject)
}

// DerivedCallsAdmittedFor reports whether a traversal centred on nodeID may
// include derived call edges: the admission rule on the node's own subject,
// failing closed on any error. See DerivedCallsAdmitted.
func (s *Store) DerivedCallsAdmittedFor(ctx context.Context, nodeID int64) bool {
	return DerivedCallsAdmitted(ctx, s.db, nodeID)
}

// ResolvesSamePackageCalls reports whether the index's last full call-resolution
// pass ran the same-package tiers, so a bare call from a sibling file of the same
// package is a derived edge rather than an absence. An index built before them
// publishes no tier census, and a consumer that works around the old gap keeps
// doing so on it. An error reads as false: the workaround stays on.
func (s *Store) ResolvesSamePackageCalls(ctx context.Context) bool {
	_, ok, err := readMeta(ctx, s.db, metaCallResolvedSamePkg)
	return err == nil && ok
}

// AdmitLanguage applies the admission rule to the workspace's indexed package
// nodes of one language, in index order, and answers with the first admitted
// package's decision. ok is false when no package of that language is admitted,
// including when none is indexed. An error from the index or the rule is
// returned, not swallowed: a workspace-wide answer must not silently degrade.
func (s *Store) AdmitLanguage(ctx context.Context, language string) (decision CallGraphAdmission, ok bool, err error) {
	pkgs, err := s.NodesByKind(ctx, KindPackage)
	if err != nil {
		return CallGraphAdmission{}, false, err
	}
	for _, p := range pkgs {
		if p.Language != language {
			continue
		}
		d, err := s.AdmitCallGraph(ctx, CallGraphSubject{Language: p.Language, Path: p.Path})
		if err != nil {
			return CallGraphAdmission{}, false, err
		}
		if d.Admitted {
			return d, true, nil
		}
	}
	return CallGraphAdmission{}, false, nil
}

// CallGraphSubjectForPath derives a file subject's language from the index. It
// is the supported way to build a CallGraphSubject: a caller that supplies the
// language itself can substitute a workspace-wide answer for a per-subject one.
func (s *Store) CallGraphSubjectForPath(ctx context.Context, path string) (CallGraphSubject, error) {
	return CallGraphSubjectForPath(ctx, s.db, s.toRelative(path))
}

// CallGraphSubjectForNode derives a symbol subject's language from the index,
// from the node's own recorded language.
func (s *Store) CallGraphSubjectForNode(ctx context.Context, nodeID int64) (CallGraphSubject, error) {
	return CallGraphSubjectForNode(ctx, s.db, nodeID)
}

// FunctionGraph builds the full callable graph used by function-level
// reachability. productionOnly excludes callers in Go test files.
func (s *Store) FunctionGraph(ctx context.Context, language string, productionOnly bool) (*FunctionGraph, error) {
	return LoadFunctionGraph(ctx, s.db, language, productionOnly)
}

// toRelative expresses an absolute path the way the index stores it: relative to
// the workspace root. A path that does not resolve inside the workspace is
// returned unchanged, which the query then simply fails to match.
//
// Via paths.WorkspaceRel rather than filepath.Rel: s.workspace is the canonical
// root the pool resolved, while path comes from the AGENT (file_outline,
// workspace_symbols, topology_affected, the peer-activity annotation — all pass a
// caller-supplied path straight through). A lexical compare of those two reports
// a file sitting in the project as outside it whenever the project is reachable
// two ways, and the failure is invisible: the absolute path is handed to
// `WHERE f.path = ?`, which matches nothing and returns an empty result with no
// error (issue #263).
func (s *Store) toRelative(path string) string {
	// A relative path is already index-shaped, and WorkspaceRel can never answer
	// for one: filepath.Rel errors when the base is absolute and the target is not,
	// so BOTH its passes fail and it returns the input unchanged — after resolving
	// the workspace root with EvalSymlinks. That is an lstat chain per call for a
	// guaranteed no-op, and the fswatcher hands Enqueue a relative path for every
	// filesystem event (watcher.go relativises before calling the sink), so a
	// checkout or an npm install pays it thousands of times on one goroutine.
	//
	// This guard is a cost guard, not a behaviour one: with or without it a
	// relative path comes back unchanged, so no unit test can distinguish the two
	// — BenchmarkToRelative_RelativeInput is what holds the line.
	if !filepath.IsAbs(path) {
		return path
	}
	if rel, inside := paths.WorkspaceRel(s.workspace, path); inside {
		return rel
	}
	return path
}
