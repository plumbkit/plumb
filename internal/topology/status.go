package topology

import (
	"database/sql"
	"fmt"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/plumbkit/plumb/internal/sqlitex"
	"github.com/plumbkit/plumb/internal/textfmt"
)

// statusReadTimeout keeps an inspector from hanging behind the daemon's writer:
// `plumb doctor` and the TUI would rather report contention than block.
const statusReadTimeout = 2 * time.Second

// Health is the indexer's liveness without the census Status computes — cheap
// enough to read on every topology-backed tool call.
type Health struct {
	// State is idle, running or error; "stopped" when no indexer is attached.
	State string
	// LastSync is when a cycle last completed cleanly; zero if none has since
	// the indexer started.
	LastSync time.Time
	// LastError is the most recent indexing error, kept after recovery.
	LastError string
	// Failing reports that a cycle failed and no full resync has succeeded
	// since. It stays set while retry cycles run, and through a later cycle
	// that succeeds without a full resync, which queues one instead.
	Failing bool
	// Built reports that a full pass over the tree has completed, in this process
	// or an earlier one (it is persisted). False while a first build runs, when
	// the index holds only the part of the tree it has reached.
	Built bool
}

// healthOf reads idx's liveness, reporting a nil indexer as stopped.
func healthOf(idx *Indexer) Health {
	if idx == nil {
		return Health{State: "stopped"}
	}
	return idx.Health()
}

// Report builds a Status snapshot of the topology index.
func Report(db *sql.DB, workspace string, idx *Indexer) Status {
	h := healthOf(idx)
	s := Status{
		IndexerState: h.State,
		LastSync:     h.LastSync,
		LastError:    h.LastError,
		Failing:      h.Failing,
	}
	countFiles(db, &s)
	countEntities(db, &s)
	s.CallGraph = callGraphCensus(db)
	s.DBSizeBytes = dbSize(workspace)
	s.Languages = indexedLanguages(db)
	return s
}

// StatusForWorkspace opens the topology index for ws strictly read-only and
// returns a Status snapshot without starting an indexer. It is intended for
// out-of-daemon inspectors such as `plumb doctor` and the TUI. A missing
// database is reported as an error satisfying os.IsNotExist, and one whose
// header or schema SQLite cannot read as a read error (sqlitex.IsCorrupt tells
// corruption from a busy or unopenable file). The IndexerState in the returned
// Status is "stopped" because no live indexer is attached.
//
// The connection is opened read-only, so the inspection never writes the main
// database. It may create transient -wal/-shm sidecars: reading a WAL database
// requires a WAL index, and those files are already gitignored. An earlier
// version of this comment promised no sidecars at all, which happened to be
// true only because `mode=ro` appended to a bare path is silently ignored — the
// handle was read-write, and so had no WAL index to build. This mirrors
// stats.OpenReadOnly.
func StatusForWorkspace(ws string) (Status, error) {
	dbPath := DBPath(ws)
	if _, err := os.Stat(dbPath); err != nil {
		return Status{}, err
	}
	db, err := sqlitex.OpenReadOnly(dbPath, sqlitex.ReadOnlyOptions{BusyTimeout: statusReadTimeout})
	if err != nil {
		return Status{}, fmt.Errorf("topology: open db read-only: %w", err)
	}
	defer db.Close()
	// Opening is lazy and Report swallows per-query errors on purpose (a partial
	// census beats none), so a file SQLite cannot read would otherwise come back
	// as an empty index, which `plumb doctor` reads as "still indexing" rather
	// than "rebuild it". One schema read catches a bad header or schema. It
	// reads only those pages, so damage confined to a data page still slips
	// through as a partial census.
	var tables int
	if err := db.QueryRow(`SELECT count(*) FROM sqlite_master`).Scan(&tables); err != nil {
		return Status{}, fmt.Errorf("topology: read index: %w", err)
	}
	return Report(db, ws, nil), nil
}

// maxStatusFileErrors bounds the sample of skipped-file reasons a Status
// carries: enough to diagnose a pattern, small enough that Report stays cheap on
// the TUI's poll and the web API's responses stay bounded.
const maxStatusFileErrors = 20

// countFiles splits the file census by what actually happened to each row.
//
// A non-empty content_hash is the marker that a file was genuinely parsed:
// readAndStamp computes one only when an extractor matched, so a recognised but
// uncovered file (and an unrecognised one) carries the empty hash that also
// makes it permanently non-stale. Counting those under "indexed" — as this did
// until the coverage work — reported a Rails app as fully indexed while its Map
// held nothing, which is the confident-wrong answer an agent cannot route
// around.
func countFiles(db *sql.DB, s *Status) {
	_ = db.QueryRow(`SELECT COUNT(*) FROM topology_files WHERE error_msg = '' AND content_hash != ''`).Scan(&s.IndexedFiles)
	_ = db.QueryRow(`SELECT COUNT(*) FROM topology_files WHERE error_msg != ''`).Scan(&s.SkippedFiles)
	_ = db.QueryRow(`
        SELECT COUNT(*) FROM topology_files
        WHERE error_msg = '' AND content_hash != '' AND (
            SELECT COUNT(*) FROM topology_nodes WHERE file_id = topology_files.id
        ) = 0`).Scan(&s.EmptyFiles)
	_ = db.QueryRow(`
        SELECT COUNT(*) FROM topology_files
        WHERE error_msg = '' AND content_hash = '' AND language = ''`).Scan(&s.UnrecognisedFiles)
	s.UncoveredFiles = uncoveredCensus(db)
	s.FileErrors = skippedFileErrors(db)
}

// skippedFileErrors returns the recorded reasons for skipped files, most
// recently touched first, capped at maxStatusFileErrors. Until now error_msg
// was write-only — recorded by recordFileError and read back only as a COUNT,
// so a parse timeout, a malformed file and a panicking grammar were
// indistinguishable at every surface.
func skippedFileErrors(db *sql.DB) []FileError {
	rows, err := db.Query(
		`SELECT path, error_msg FROM topology_files WHERE error_msg != ''
		 ORDER BY mtime_ns DESC, path LIMIT ?`, maxStatusFileErrors)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []FileError
	for rows.Next() {
		var fe FileError
		if rows.Scan(&fe.Path, &fe.Message) == nil {
			// Panic messages are arbitrary %v text; flatten newlines so the
			// line-oriented surfaces (FormatStatus, doctor, the web API)
			// render one recorded reason per line.
			fe.Message = strings.ReplaceAll(fe.Message, "\n", " ")
			out = append(out, fe)
		}
	}
	if rows.Err() != nil {
		return nil
	}
	return out
}

// uncoveredCensus counts, per language, the files plumb recognised but has no
// extractor for. The indexer stamps the language on those rows precisely so this
// is one aggregate query rather than a scan that resolves every path through the
// registry — Report runs on the TUI's poll, so the cost has to sit alongside the
// other COUNTs.
func uncoveredCensus(db *sql.DB) map[string]int {
	rows, err := db.Query(`
        SELECT language, COUNT(*) FROM topology_files
        WHERE error_msg = '' AND content_hash = '' AND language != ''
        GROUP BY language`)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out map[string]int
	for rows.Next() {
		var lang string
		var n int
		if rows.Scan(&lang, &n) != nil || lang == "" {
			continue
		}
		if out == nil {
			out = make(map[string]int)
		}
		out[lang] = n
	}
	if rows.Err() != nil {
		return nil
	}
	return out
}

// formatUncovered renders the uncovered census busiest-first, so the language
// worth wiring next leads the line. Ties break by name to keep the output
// deterministic across runs.
func formatUncovered(m map[string]int) string {
	langs := make([]string, 0, len(m))
	for l := range m {
		langs = append(langs, l)
	}
	sort.Slice(langs, func(i, j int) bool {
		if m[langs[i]] != m[langs[j]] {
			return m[langs[i]] > m[langs[j]]
		}
		return langs[i] < langs[j]
	})
	parts := make([]string, 0, len(langs))
	for _, l := range langs {
		parts = append(parts, fmt.Sprintf("%s (%d)", l, m[l]))
	}
	return strings.Join(parts, ", ")
}

func countEntities(db *sql.DB, s *Status) {
	_ = db.QueryRow(`SELECT COUNT(*) FROM topology_nodes`).Scan(&s.TotalNodes)
	_ = db.QueryRow(`SELECT COUNT(*) FROM topology_edges`).Scan(&s.TotalEdges)
}

// callGraphCensus reads back the tallies the call resolver published on its last
// pass. They come from topology_meta rather than being recounted here: three of
// the four outcome buckets are decisions the resolver made (an import that left
// the tree, a qualifier that was not an import at all), and re-deriving them
// with a different query would eventually report a number the resolver never
// produced.
func callGraphCensus(db *sql.DB) CallGraphStatus {
	var c CallGraphStatus
	into := map[string]*int{
		metaCallSites:           &c.CallSites,
		metaCallQualifiedSites:  &c.QualifiedSites,
		metaCallResolved:        &c.Resolved,
		metaCallResolvedNonTest: &c.ResolvedNonTest,
		metaCallUnresolvedRecv:  &c.UnresolvedReceiver,
		metaCallExternal:        &c.ExternalPackage,
		metaCallUnmatched:       &c.UnmatchedTarget,
		metaCallRepeatOfEdge:    &c.RepeatOfEdge,
		metaCallNoCallerNode:    &c.NoCallerNode,

		metaCallResolvedSamePkg:  &c.ResolvedSamePackage,
		metaCallResolvedRecvSelf: &c.ResolvedReceiverSelf,
		metaCallResolvedParam:    &c.ResolvedParamTyped,
		metaCallResolvedLocal:    &c.ResolvedLocalTyped,
		metaCallSameFile:         &c.SameFile,
		metaCallBareUnmatched:    &c.BareUnmatched,
	}
	for key, dst := range into {
		var v string
		if err := db.QueryRow(`SELECT value FROM topology_meta WHERE key = ?`, key).Scan(&v); err != nil {
			continue
		}
		if n, err := strconv.Atoi(v); err == nil {
			*dst = n
		}
	}
	return c
}

// formatCallGraph is where a user is told what the cross-file call graph does
// and does not cover. The reach percentage leads because it is the fact most
// likely to be assumed away: method calls on an arbitrary receiver are never
// resolved, and a caller list read as complete is worse than no caller list.
func formatCallGraph(c CallGraphStatus) string {
	if c.CallSites == 0 {
		return ""
	}
	pct := float64(c.Resolved) / float64(c.CallSites) * 100
	samePct := float64(c.SameFile) / float64(c.CallSites) * 100
	var sb strings.Builder
	fmt.Fprintf(&sb, "  call graph:    %d call sites resolved across files — %.1f%% of this workspace's %d\n",
		c.Resolved, pct, c.CallSites)
	fmt.Fprintf(&sb, "                 recorded call sites (%d from non-test callers). Go only.\n",
		c.ResolvedNonTest)
	fmt.Fprintf(&sb, "                 By kind: %d package-qualified, %d same-package bare calls,\n"+
		"                  %d calls on the method's own receiver, %d on a typed parameter,\n"+
		"                  %d on a local variable of evident type; %d more (%.1f%%) are\n"+
		"                  same-file calls the extractor links directly.\n",
		c.Resolved-c.ResolvedSamePackage-c.ResolvedReceiverSelf-c.ResolvedParamTyped-c.ResolvedLocalTyped,
		c.ResolvedSamePackage, c.ResolvedReceiverSelf, c.ResolvedParamTyped, c.ResolvedLocalTyped,
		c.SameFile, samePct)
	fmt.Fprintf(&sb, "                 NOT resolved: %d method calls on another receiver (syntactic\n"+
		"                  parsing carries no type information), %d bare calls naming no\n"+
		"                  function of the package (builtins, local values, conversions),\n"+
		"                  %d leave the indexed tree, %d name no top-level function,\n"+
		"                  %d repeat a call already counted, %d sit outside any function.\n"+
		"                  Those are absent, not caller-free — do not read this graph as\n"+
		"                  complete.\n",
		c.UnresolvedReceiver, c.BareUnmatched, c.ExternalPackage, c.UnmatchedTarget,
		c.RepeatOfEdge, c.NoCallerNode)
	return sb.String()
}

func dbSize(workspace string) int64 {
	info, err := os.Stat(DBPath(workspace))
	if err != nil {
		return 0
	}
	return info.Size()
}

// indexedLanguages lists the languages actually extracted. The content_hash
// guard keeps a recognised-but-uncovered language (whose rows carry a name but
// were never parsed) from appearing here as though its symbols were searchable.
func indexedLanguages(db *sql.DB) []string {
	rows, err := db.Query(`SELECT DISTINCT language FROM topology_files WHERE language != '' AND error_msg = '' AND content_hash != ''`)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var langs []string
	for rows.Next() {
		var l string
		if rows.Scan(&l) == nil && l != "" {
			langs = append(langs, l)
		}
	}
	if rows.Err() != nil {
		return nil
	}
	return langs
}

// FormatStatus renders a Status as a human-readable string for the topology_status tool.
func FormatStatus(s Status, workspace string) string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "topology index: %s\n", s.IndexerState)
	if s.Failing {
		sb.WriteString("  FAILING:       the last indexing cycle ended in error (last error below), so\n" +
			"                 the index may be missing recent changes. It retries with\n" +
			"                 backoff; topology-backed answers carry a stale-index notice\n" +
			"                 until a cycle succeeds.\n")
	}
	fmt.Fprintf(&sb, "  workspace:     %s\n", workspace)
	fmt.Fprintf(&sb, "  indexed files: %d\n", s.IndexedFiles)
	fmt.Fprintf(&sb, "  skipped files: %d\n", s.SkippedFiles)
	for _, fe := range s.FileErrors {
		fmt.Fprintf(&sb, "    %s: %s\n", fe.Path, fe.Message)
	}
	// The note only makes sense alongside a non-empty sample: with no
	// FileErrors at all, skipped files have no recorded reason to truncate.
	if rest := s.SkippedFiles - len(s.FileErrors); rest > 0 && len(s.FileErrors) > 0 {
		fmt.Fprintf(&sb, "    (and %d more)\n", rest)
	}
	fmt.Fprintf(&sb, "  total nodes:   %d\n", s.TotalNodes)
	fmt.Fprintf(&sb, "  total edges:   %d\n", s.TotalEdges)
	fmt.Fprintf(&sb, "  db size:       %s\n", textfmt.HumanBytes(s.DBSizeBytes))
	if !s.LastSync.IsZero() {
		fmt.Fprintf(&sb, "  last sync:     %s\n", s.LastSync.Format(time.RFC3339))
	}
	if len(s.Languages) > 0 {
		fmt.Fprintf(&sb, "  languages:     %s\n", strings.Join(s.Languages, ", "))
	}
	if len(s.UncoveredFiles) > 0 {
		fmt.Fprintf(&sb, "  not covered:   %s\n", formatUncovered(s.UncoveredFiles))
		sb.WriteString("                 (recognised languages with no extractor — these files are\n" +
			"                  listed in the index but contribute no symbols, so an empty\n" +
			"                  Map result for them is a coverage gap, not an absence)\n")
	}
	if s.UnrecognisedFiles > 0 {
		fmt.Fprintf(&sb, "  unrecognised:  %d\n", s.UnrecognisedFiles)
	}
	sb.WriteString(formatCallGraph(s.CallGraph))
	if s.LastError != "" {
		fmt.Fprintf(&sb, "  last error:    %s\n", s.LastError)
	}
	return sb.String()
}
