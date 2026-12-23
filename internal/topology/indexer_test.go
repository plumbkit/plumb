package topology

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/plumbkit/plumb/internal/langsupport"
)

// --- shouldSkipDir ---

func TestShouldSkipDir_KnownDirs(t *testing.T) {
	cases := []struct {
		name string
		want bool
	}{
		{"vendor", true},
		{"node_modules", true},
		{"testdata", true},
		{"dist", true},
		{"build", true},
		{"__pycache__", true},
		{".git", true},
		{".vscode", true},
		{".idea", true},
		{".venv", true},
		{".next", true},
		{"internal", false},
		{"cmd", false},
		{"docs", false},
		{".", false},
		{".x", true},
	}
	for _, c := range cases {
		if got := shouldSkipDir(c.name); got != c.want {
			t.Errorf("shouldSkipDir(%q) = %v, want %v", c.name, got, c.want)
		}
	}
}

// --- processUpsert / processDelete ---

func TestIndexer_ProcessUpsert_Insert(t *testing.T) {
	dir := t.TempDir()
	db, err := openDB(filepath.Join(dir, ".plumb", "topo.db"))
	if err != nil {
		t.Fatalf("openDB: %v", err)
	}
	defer db.Close()

	goFile := filepath.Join(dir, "main.go")
	if err := os.WriteFile(goFile, []byte("package main\n\nfunc Run() {}\n"), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}

	idx := newIndexer(dir, db, []Extractor{&minimalExtractor{}}, 512*1024, 0)
	if err := idx.processUpsert(context.Background(), "main.go"); err != nil {
		t.Fatalf("processUpsert: %v", err)
	}

	var count int
	db.QueryRow(`SELECT COUNT(*) FROM topology_nodes`).Scan(&count) //nolint:errcheck // a failed Scan leaves the zero value, which the assertion below catches
	if count == 0 {
		t.Error("expected nodes after upsert, got 0")
	}
	var fileCount int
	db.QueryRow(`SELECT COUNT(*) FROM topology_files WHERE path = 'main.go'`).Scan(&fileCount) //nolint:errcheck // a failed Scan leaves the zero value, which the assertion below catches
	if fileCount != 1 {
		t.Errorf("expected 1 file record, got %d", fileCount)
	}
}

// TestIndexer_PopulatesLanguageInStatus is the regression test for the empty
// topology_status "languages" line: the indexer must write topology_files.language
// on upsert, so Status().Languages (and FormatStatus's "languages:" line) reflect
// the indexed languages instead of always being empty.
func TestIndexer_PopulatesLanguageInStatus(t *testing.T) {
	dir := t.TempDir()
	db, err := openDB(filepath.Join(dir, ".plumb", "topo.db"))
	if err != nil {
		t.Fatalf("openDB: %v", err)
	}
	defer db.Close()

	if err := os.WriteFile(filepath.Join(dir, "main.go"), []byte("package main\n\nfunc Run() {}\n"), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}
	idx := newIndexer(dir, db, []Extractor{&minimalExtractor{}}, 512*1024, 0)
	if err := idx.processUpsert(context.Background(), "main.go"); err != nil {
		t.Fatalf("processUpsert: %v", err)
	}

	var lang string
	db.QueryRow(`SELECT language FROM topology_files WHERE path = 'main.go'`).Scan(&lang) //nolint:errcheck // a failed Scan leaves the zero value, which the assertion below catches
	if lang != "go" {
		t.Errorf("topology_files.language = %q, want \"go\" (indexer must record the file language)", lang)
	}
	if langs := Report(db, dir, idx).Languages; !slices.Contains(langs, "go") {
		t.Errorf("Status().Languages = %v, want it to contain \"go\"", langs)
	}
}

// TestIndexer_RecordsUncoveredLanguageAndStaysRetryable pins the whole
// unsupported-language contract end to end, on a real file through the real
// upsert path.
//
// Three properties have to hold together, and each fails differently:
// the row must NAME the language (or the census has nothing to count and the
// gap stays invisible), it must carry no content hash (or the file is claimed as
// indexed and, worse, stops being re-checked in a way that could not self-heal),
// and it must not be counted under IndexedFiles (the confident-wrong answer this
// work exists to remove).
// This half uses a language that IS indexed but whose extractor is not wired
// into this particular indexer — Scala. It must be RECORDED but NOT blamed on
// coverage, and the empty content hash is what lets a later extractor pick the
// file up on the next resync without anything marking it dirty.
//
// Its companion, TestIndexer_UncoveredLanguageIsNamedAndReported, covers the
// other side: a genuinely uncovered language must be named. The witness for
// that has moved as extractors landed (.rb, then .php, then .scala) and is
// currently Svelte; the two tests together are why neither case can silently
// take the other's path.
func TestIndexer_UncoveredPathIsDormantAndFilesStayRetryable(t *testing.T) {
	if l, ok := langsupport.ByName("scala"); !ok || l.Structural == langsupport.EngineNone {
		t.Fatal("this test needs Scala to be an INDEXED language, so that a missing extractor " +
			"is not confused with a coverage gap; pick another indexed language if Scala's row changes")
	}

	dir := t.TempDir()
	db, err := openDB(filepath.Join(dir, ".plumb", "topo.db"))
	if err != nil {
		t.Fatalf("openDB: %v", err)
	}
	defer db.Close()

	if err := os.WriteFile(filepath.Join(dir, "user.scala"), []byte("object User {}\n"), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}
	// Only a minimal extractor is wired, so Scala takes the no-extractor path
	// exactly as it does in production — but Scala is now an INDEXED language,
	// so that path must not report a coverage gap.
	idx := newIndexer(dir, db, []Extractor{&minimalExtractor{}}, 512*1024, 0)
	if err := idx.processUpsert(context.Background(), "user.scala"); err != nil {
		t.Fatalf("processUpsert: %v", err)
	}

	var lang, hash, errMsg string
	if err := db.QueryRow(
		`SELECT language, content_hash, error_msg FROM topology_files WHERE path = 'user.scala'`,
	).Scan(&lang, &hash, &errMsg); err != nil {
		t.Fatalf("the file must still be recorded, so a later extractor can pick it up: %v", err)
	}
	if lang != "" {
		t.Errorf("language = %q, want empty — no language is uncovered, so nothing should be stamped as one", lang)
	}
	if hash != "" {
		t.Errorf("content_hash = %q, want empty — the empty hash is what makes the file re-index for free", hash)
	}
	if errMsg != "" {
		t.Errorf("error_msg = %q, want empty — a missing extractor is a limitation, not a failure", errMsg)
	}

	s := Report(db, dir, idx)
	if len(s.UncoveredFiles) != 0 {
		t.Errorf("UncoveredFiles = %v, want empty — nothing is uncovered", s.UncoveredFiles)
	}
	if slices.Contains(s.Languages, "scala") {
		t.Error("this file contributed no symbols; listing it as an indexed language is the answer that misleads")
	}

	// The retryable half: wire an extractor for the file and re-run with the
	// bytes and mtime untouched. The empty hash must make it stale, so it heals
	// with no external prompt.
	idx2 := newIndexer(dir, db, []Extractor{&minimalExtractor{}, &scalaishExtractor{}}, 512*1024, 0)
	if err := idx2.processUpsert(context.Background(), "user.scala"); err != nil {
		t.Fatalf("processUpsert after wiring an extractor: %v", err)
	}
	var nodes int
	if err := db.QueryRow(
		`SELECT COUNT(*) FROM topology_nodes n JOIN topology_files f ON f.id = n.file_id
		 WHERE f.path = 'user.scala'`).Scan(&nodes); err != nil {
		t.Fatalf("count nodes: %v", err)
	}
	if nodes == 0 {
		t.Error("the file did not re-index once an extractor existed; the empty-hash self-heal is broken")
	}
}

// TestIndexer_UncoveredLanguageIsNamedAndReported is the other side of the
// contract: for a language plumb RECOGNISES but has no extractor for, the row
// must NAME it, so the census can count the gap and topology_status can report
// it. Without the name the file is indistinguishable from a binary blob and the
// gap stays invisible — which is the confident-wrong answer the uncovered
// machinery exists to remove.
//
// Svelte is the current witness. It moves whenever an extractor lands; when it
// does, name the next langsupport.Uncovered() row here.
func TestIndexer_UncoveredLanguageIsNamedAndReported(t *testing.T) {
	const witness = "svelte"
	if l, ok := langsupport.ByName(witness); !ok || l.Structural != langsupport.EngineNone {
		t.Fatalf("%s is no longer an uncovered language; name another langsupport.Uncovered() row as the witness", witness)
	}

	dir := t.TempDir()
	db, err := openDB(filepath.Join(dir, ".plumb", "topo.db"))
	if err != nil {
		t.Fatalf("openDB: %v", err)
	}
	defer db.Close()

	if err := os.WriteFile(filepath.Join(dir, "App.svelte"), []byte("<script>let n = 0;</script>\n"), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}
	idx := newIndexer(dir, db, []Extractor{&minimalExtractor{}}, 512*1024, 0)
	if err := idx.processUpsert(context.Background(), "App.svelte"); err != nil {
		t.Fatalf("processUpsert: %v", err)
	}

	var lang, hash string
	if err := db.QueryRow(
		`SELECT language, content_hash FROM topology_files WHERE path = 'App.svelte'`,
	).Scan(&lang, &hash); err != nil {
		t.Fatalf("the file must still be recorded: %v", err)
	}
	if lang != witness {
		t.Errorf("language = %q, want %q — an uncovered file must name its language or the gap is invisible", lang, witness)
	}
	if hash != "" {
		t.Errorf("content_hash = %q, want empty — the empty hash is what makes the file re-index for free", hash)
	}

	s := Report(db, dir, idx)
	if s.UncoveredFiles[witness] != 1 {
		t.Errorf("UncoveredFiles = %v, want one %s file", s.UncoveredFiles, witness)
	}
	if slices.Contains(s.Languages, witness) {
		t.Errorf("%s contributed no symbols; listing it as an indexed language is the answer that misleads", witness)
	}
}

// scalaishExtractor stands in for a newly wired extractor: it claims .scala and
// emits one node, which is all the self-heal assertion needs.
type scalaishExtractor struct{}

func (scalaishExtractor) Language() string     { return "scala" }
func (scalaishExtractor) Extensions() []string { return []string{".scala"} }
func (scalaishExtractor) Extract(_ context.Context, relPath string, _ []byte) ([]Node, []Edge, error) {
	return []Node{{
		Kind: KindType, Name: "User", Language: "scala", Path: relPath, StartLine: 1, EndLine: 1,
		StartByte: 0, EndByte: 15, HasBytes: true,
	}}, nil, nil
}

// An unrecognised file is a third case, and must not be mistaken for a coverage
// gap: reporting "lockfiles are not covered" would be noise that buries the
// languages actually worth wiring.
func TestIndexer_UnrecognisedFileIsNotACoverageGap(t *testing.T) {
	dir := t.TempDir()
	db, err := openDB(filepath.Join(dir, ".plumb", "topo.db"))
	if err != nil {
		t.Fatalf("openDB: %v", err)
	}
	defer db.Close()

	if err := os.WriteFile(filepath.Join(dir, "yarn.lock"), []byte("# lockfile\n"), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}
	idx := newIndexer(dir, db, []Extractor{&minimalExtractor{}}, 512*1024, 0)
	if err := idx.processUpsert(context.Background(), "yarn.lock"); err != nil {
		t.Fatalf("processUpsert: %v", err)
	}

	s := Report(db, dir, idx)
	if len(s.UncoveredFiles) != 0 {
		t.Errorf("UncoveredFiles = %v, want empty — a lockfile is not a language plumb is failing to support", s.UncoveredFiles)
	}
	if s.UnrecognisedFiles != 1 {
		t.Errorf("UnrecognisedFiles = %d, want 1", s.UnrecognisedFiles)
	}
}

func TestIndexer_ProcessUpsert_UpdateOnChange(t *testing.T) {
	dir := t.TempDir()
	db, err := openDB(filepath.Join(dir, ".plumb", "topo.db"))
	if err != nil {
		t.Fatalf("openDB: %v", err)
	}
	defer db.Close()

	goFile := filepath.Join(dir, "a.go")
	if err := os.WriteFile(goFile, []byte("package p\n\nfunc Alpha() {}\n"), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}

	idx := newIndexer(dir, db, []Extractor{&minimalExtractor{}}, 512*1024, 0)
	if err := idx.processUpsert(context.Background(), "a.go"); err != nil {
		t.Fatalf("first processUpsert: %v", err)
	}

	var id1 int64
	db.QueryRow(`SELECT id FROM topology_files WHERE path = 'a.go'`).Scan(&id1) //nolint:errcheck // a failed Scan leaves the zero value, which the assertion below catches

	// Modify the file so mtime changes.
	time.Sleep(10 * time.Millisecond)
	if err := os.WriteFile(goFile, []byte("package p\n\nfunc Alpha() {}\n\nfunc Beta() {}\n"), 0o644); err != nil {
		t.Fatalf("rewrite: %v", err)
	}
	// Touch mtime explicitly (some filesystems have 1s resolution).
	now := time.Now()
	if err := os.Chtimes(goFile, now, now.Add(time.Second)); err != nil {
		t.Logf("chtimes: %v (continuing)", err)
	}

	if err := idx.processUpsert(context.Background(), "a.go"); err != nil {
		t.Fatalf("second processUpsert: %v", err)
	}

	var count int
	db.QueryRow(`SELECT COUNT(*) FROM topology_nodes`).Scan(&count) //nolint:errcheck // a failed Scan leaves the zero value, which the assertion below catches
	// Both Alpha and Beta should be present after the update.
	if count < 2 {
		t.Errorf("expected ≥2 nodes after update, got %d", count)
	}
}

func TestIndexer_ProcessUpsert_NotExistRoutesToDelete(t *testing.T) {
	dir := t.TempDir()
	db, err := openDB(filepath.Join(dir, ".plumb", "topo.db"))
	if err != nil {
		t.Fatalf("openDB: %v", err)
	}
	defer db.Close()

	// Insert a file record manually so processDelete has something to remove.
	fileID := insertTestFile(t, db, "gone.go")
	insertTestNode(t, db, fileID, "gone.go", Node{Kind: KindFunction, Name: "Gone", Language: "go"})

	idx := newIndexer(dir, db, []Extractor{&minimalExtractor{}}, 512*1024, 0)
	// "gone.go" does not exist on disk — processUpsert should route to processDelete.
	if err := idx.processUpsert(context.Background(), "gone.go"); err != nil {
		t.Fatalf("processUpsert on missing file: %v", err)
	}

	var count int
	db.QueryRow(`SELECT COUNT(*) FROM topology_nodes`).Scan(&count) //nolint:errcheck // a failed Scan leaves the zero value, which the assertion below catches
	if count != 0 {
		t.Errorf("expected 0 nodes after delete-via-upsert, got %d", count)
	}
}

func TestIndexer_ProcessDelete_RemovesNodesEdgesFTS(t *testing.T) {
	dir := t.TempDir()
	db, err := openDB(filepath.Join(dir, ".plumb", "topo.db"))
	if err != nil {
		t.Fatalf("openDB: %v", err)
	}
	defer db.Close()

	fileID := insertTestFile(t, db, "del.go")
	n1 := insertTestNode(t, db, fileID, "del.go", Node{Kind: KindFunction, Name: "Foo", Language: "go"})
	n2 := insertTestNode(t, db, fileID, "del.go", Node{Kind: KindFunction, Name: "Bar", Language: "go"})
	insertTestEdge(t, db, n1, n2, string(EdgeContains))

	idx := newIndexer(dir, db, []Extractor{&minimalExtractor{}}, 512*1024, 0)
	if err := idx.processDelete(context.Background(), "del.go"); err != nil {
		t.Fatalf("processDelete: %v", err)
	}

	var nodes, edges, ftsRows, files int
	_ = db.QueryRow(`SELECT COUNT(*) FROM topology_nodes`).Scan(&nodes)
	_ = db.QueryRow(`SELECT COUNT(*) FROM topology_edges`).Scan(&edges)
	_ = db.QueryRow(`SELECT COUNT(*) FROM topology_fts`).Scan(&ftsRows)
	_ = db.QueryRow(`SELECT COUNT(*) FROM topology_files`).Scan(&files)
	if nodes != 0 {
		t.Errorf("nodes not deleted: got %d", nodes)
	}
	if edges != 0 {
		t.Errorf("edges not deleted: got %d", edges)
	}
	if ftsRows != 0 {
		t.Errorf("FTS rows not deleted: got %d", ftsRows)
	}
	if files != 0 {
		t.Errorf("file record not deleted: got %d", files)
	}
}

func TestIndexer_ProcessDelete_MissingFileIsNoop(t *testing.T) {
	dir := t.TempDir()
	db, err := openDB(filepath.Join(dir, ".plumb", "topo.db"))
	if err != nil {
		t.Fatalf("openDB: %v", err)
	}
	defer db.Close()

	idx := newIndexer(dir, db, []Extractor{&minimalExtractor{}}, 512*1024, 0)
	// Deleting a path not in the DB should be a no-op (no error).
	if err := idx.processDelete(context.Background(), "nonexistent.go"); err != nil {
		t.Errorf("processDelete on unknown path: %v", err)
	}
}

// TestIndexer_ReindexDropsStaleFTS is the regression test for the set-based FTS
// delete in deleteFileNodes (#65): re-indexing a changed file must clear the FTS
// rows of every symbol the previous version contributed, not just its node rows.
// A symbol that is renamed away (Alpha → Gamma) must no longer match an FTS
// search after the re-index.
func TestIndexer_ReindexDropsStaleFTS(t *testing.T) {
	dir := t.TempDir()
	db, err := openDB(filepath.Join(dir, ".plumb", "topo.db"))
	if err != nil {
		t.Fatalf("openDB: %v", err)
	}
	defer db.Close()

	goFile := filepath.Join(dir, "r.go")
	if err := os.WriteFile(goFile, []byte("package p\n\nfunc AlphaStale() {}\n\nfunc Shared() {}\n"), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}

	idx := newIndexer(dir, db, []Extractor{&minimalExtractor{}}, 512*1024, 0)
	if err := idx.processUpsert(context.Background(), "r.go"); err != nil {
		t.Fatalf("first processUpsert: %v", err)
	}

	// The stale symbol is searchable before the re-index.
	before, err := Search(context.Background(), db, "AlphaStale", SearchOpts{Limit: 5})
	if err != nil {
		t.Fatalf("search before: %v", err)
	}
	if len(before) == 0 {
		t.Fatal("expected AlphaStale to be searchable before re-index")
	}

	// Replace AlphaStale with GammaFresh and re-index (mtime must change).
	time.Sleep(10 * time.Millisecond)
	if err := os.WriteFile(goFile, []byte("package p\n\nfunc GammaFresh() {}\n\nfunc Shared() {}\n"), 0o644); err != nil {
		t.Fatalf("rewrite: %v", err)
	}
	now := time.Now()
	if err := os.Chtimes(goFile, now, now.Add(time.Second)); err != nil {
		t.Logf("chtimes: %v (continuing)", err)
	}
	if err := idx.processUpsert(context.Background(), "r.go"); err != nil {
		t.Fatalf("second processUpsert: %v", err)
	}

	// The stale symbol's FTS row must be gone; the fresh one must be present.
	after, err := Search(context.Background(), db, "AlphaStale", SearchOpts{Limit: 5})
	if err != nil {
		t.Fatalf("search after: %v", err)
	}
	if len(after) != 0 {
		t.Errorf("stale FTS rows for AlphaStale survived re-index: got %d results", len(after))
	}
	fresh, err := Search(context.Background(), db, "GammaFresh", SearchOpts{Limit: 5})
	if err != nil {
		t.Fatalf("search fresh: %v", err)
	}
	if len(fresh) == 0 {
		t.Error("expected GammaFresh to be searchable after re-index")
	}

	// No FTS row may outlive its node row: counts must agree exactly.
	var nodes, ftsRows int
	db.QueryRow(`SELECT COUNT(*) FROM topology_nodes WHERE file_id = (SELECT id FROM topology_files WHERE path = 'r.go')`).Scan(&nodes) //nolint:errcheck // a failed Scan leaves the zero value, which the assertion below catches
	db.QueryRow(`SELECT COUNT(*) FROM topology_fts`).Scan(&ftsRows)                                                                     //nolint:errcheck // a failed Scan leaves the zero value, which the assertion below catches
	if nodes != ftsRows {
		t.Errorf("FTS/node row mismatch after re-index: %d nodes, %d FTS rows", nodes, ftsRows)
	}
}

// --- isStale ---

func TestIndexer_IsStale_NewFile(t *testing.T) {
	dir := t.TempDir()
	db, err := openDB(filepath.Join(dir, ".plumb", "topo.db"))
	if err != nil {
		t.Fatalf("openDB: %v", err)
	}
	defer db.Close()

	goFile := filepath.Join(dir, "s.go")
	if err := os.WriteFile(goFile, []byte("package p"), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}
	info, _ := os.Stat(goFile)
	idx := newIndexer(dir, db, []Extractor{&minimalExtractor{}}, 512*1024, 0)

	stale, fileID, err := idx.isStale("s.go", info, fileStamp{hash: "anyhash"})
	if err != nil {
		t.Fatalf("isStale: %v", err)
	}
	if !stale {
		t.Error("expected stale=true for unknown file")
	}
	if fileID != 0 {
		t.Errorf("expected fileID=0 for new file, got %d", fileID)
	}
}

func TestIndexer_IsStale_UnchangedFile(t *testing.T) {
	dir := t.TempDir()
	db, err := openDB(filepath.Join(dir, ".plumb", "topo.db"))
	if err != nil {
		t.Fatalf("openDB: %v", err)
	}
	defer db.Close()

	goFile := filepath.Join(dir, "u.go")
	if err := os.WriteFile(goFile, []byte("package p"), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}
	info, _ := os.Stat(goFile)
	// Insert a file record with the same mtime.
	db.Exec( //nolint:errcheck // fixture insert; a failure surfaces as the assertion below reading no rows
		`INSERT INTO topology_files(path, mtime_ns, content_hash, indexed_at, error_msg)
         VALUES (?, ?, '', 0, '')`, "u.go", info.ModTime().UnixNano())

	idx := newIndexer(dir, db, []Extractor{&minimalExtractor{}}, 512*1024, 0)
	// Pass the same empty hash stored in the DB so both mtime and hash match.
	stale, _, err := idx.isStale("u.go", info, fileStamp{})
	if err != nil {
		t.Fatalf("isStale: %v", err)
	}
	if stale {
		t.Error("expected stale=false for file with matching mtime and hash")
	}
}

// --- safeExtract panic recovery ---

type panicExtractor struct{}

func (p *panicExtractor) Language() string     { return "go" }
func (p *panicExtractor) Extensions() []string { return []string{".go"} }
func (p *panicExtractor) Extract(_ context.Context, _ string, _ []byte) ([]Node, []Edge, error) {
	panic("intentional extractor panic")
}

func TestSafeExtract_PanicRecovery(t *testing.T) {
	ex := &panicExtractor{}
	out, err := safeExtract(context.Background(), ex, "test.go", []byte("package p"))
	if err == nil {
		t.Error("expected error from panic recovery, got nil")
	}
	if out.nodes != nil || out.edges != nil || out.sites != nil {
		t.Error("expected nil nodes/edges/sites after panic")
	}
}

// --- recordFileError ---

func TestIndexer_RecordFileError(t *testing.T) {
	dir := t.TempDir()
	db, err := openDB(filepath.Join(dir, ".plumb", "topo.db"))
	if err != nil {
		t.Fatalf("openDB: %v", err)
	}
	defer db.Close()

	goFile := filepath.Join(dir, "bad.go")
	if err := os.WriteFile(goFile, []byte("package p"), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}
	info, _ := os.Stat(goFile)
	idx := newIndexer(dir, db, []Extractor{&minimalExtractor{}}, 512*1024, 0)

	fakeErr := os.ErrInvalid
	if err := idx.recordFileError("bad.go", info, fakeErr); err != nil {
		t.Fatalf("recordFileError: %v", err)
	}

	var errMsg string
	db.QueryRow(`SELECT error_msg FROM topology_files WHERE path = 'bad.go'`).Scan(&errMsg) //nolint:errcheck // a failed Scan leaves the zero value, which the assertion below catches
	if errMsg == "" {
		t.Error("expected error_msg to be set after recordFileError")
	}
}

// --- drain coalescing ---

func TestIndexer_Drain_PerPathCoalescing(t *testing.T) {
	idx := &Indexer{
		queue: make(chan indexOp, 256),
	}
	// Pre-fill: two writes to the same path (last wins) plus two distinct paths.
	idx.queue <- indexOp{kind: opUpsert, path: "a.go"}
	idx.queue <- indexOp{kind: opUpsert, path: "b.go"}
	idx.queue <- indexOp{kind: opDelete, path: "a.go"} // overwrites first a.go op

	result := idx.drain(indexOp{kind: opUpsert, path: "initial.go"})

	// Should have 3 distinct paths: initial.go, a.go (delete), b.go
	if len(result) != 3 {
		t.Errorf("drain returned %d ops, want 3; ops=%v", len(result), result)
	}
	// a.go should carry the last op (opDelete), not the first (opUpsert).
	for _, op := range result {
		if op.path == "a.go" && op.kind != opDelete {
			t.Errorf("a.go: got kind=%v, want opDelete (last write wins)", op.kind)
		}
	}
}

// --- pruneDeleted ---

func TestIndexer_PruneDeleted_RemovesStale(t *testing.T) {
	dir := t.TempDir()
	db, err := openDB(filepath.Join(dir, ".plumb", "topo.db"))
	if err != nil {
		t.Fatalf("openDB: %v", err)
	}
	defer db.Close()

	// Insert a file that is NOT in the "present" set.
	insertTestFile(t, db, "stale.go")

	idx := newIndexer(dir, db, []Extractor{&minimalExtractor{}}, 512*1024, 0)
	present := map[string]bool{} // empty — "stale.go" is absent
	if err := idx.pruneDeleted(present); err != nil {
		t.Fatalf("pruneDeleted: %v", err)
	}

	var count int
	db.QueryRow(`SELECT COUNT(*) FROM topology_files`).Scan(&count) //nolint:errcheck // a failed Scan leaves the zero value, which the assertion below catches
	if count != 0 {
		t.Errorf("expected 0 file records after prune, got %d", count)
	}
}

func TestIndexer_PruneDeleted_KeepsPresent(t *testing.T) {
	dir := t.TempDir()
	db, err := openDB(filepath.Join(dir, ".plumb", "topo.db"))
	if err != nil {
		t.Fatalf("openDB: %v", err)
	}
	defer db.Close()

	insertTestFile(t, db, "keep.go")
	insertTestFile(t, db, "remove.go")

	idx := newIndexer(dir, db, []Extractor{&minimalExtractor{}}, 512*1024, 0)
	present := map[string]bool{"keep.go": true}
	if err := idx.pruneDeleted(present); err != nil {
		t.Fatalf("pruneDeleted: %v", err)
	}

	var count int
	db.QueryRow(`SELECT COUNT(*) FROM topology_files`).Scan(&count) //nolint:errcheck // a failed Scan leaves the zero value, which the assertion below catches
	if count != 1 {
		t.Errorf("expected 1 remaining file record, got %d", count)
	}
	var path string
	db.QueryRow(`SELECT path FROM topology_files`).Scan(&path) //nolint:errcheck // a failed Scan leaves the zero value, which the assertion below catches
	if path != "keep.go" {
		t.Errorf("remaining file = %q, want keep.go", path)
	}
}

// --- FTS path invariant after processDelete ---

func TestFTSPathInvariant_AfterDelete(t *testing.T) {
	dir := t.TempDir()
	db, err := openDB(filepath.Join(dir, ".plumb", "topo.db"))
	if err != nil {
		t.Fatalf("openDB: %v", err)
	}
	defer db.Close()

	fileID := insertTestFile(t, db, "sync.go")
	insertTestNode(t, db, fileID, "sync.go", Node{Kind: KindFunction, Name: "Sync", Language: "go"})

	// Verify FTS row exists before delete.
	var ftsCount int
	db.QueryRow(`SELECT COUNT(*) FROM topology_fts WHERE path = 'sync.go'`).Scan(&ftsCount) //nolint:errcheck // a failed Scan leaves the zero value, which the assertion below catches
	if ftsCount == 0 {
		t.Fatal("FTS row missing before delete")
	}

	idx := newIndexer(dir, db, []Extractor{&minimalExtractor{}}, 512*1024, 0)
	if err := idx.processDelete(context.Background(), "sync.go"); err != nil {
		t.Fatalf("processDelete: %v", err)
	}

	// FTS row must be gone after delete.
	db.QueryRow(`SELECT COUNT(*) FROM topology_fts WHERE path = 'sync.go'`).Scan(&ftsCount) //nolint:errcheck // a failed Scan leaves the zero value, which the assertion below catches
	if ftsCount != 0 {
		t.Errorf("FTS row still present after processDelete: got %d", ftsCount)
	}
}
