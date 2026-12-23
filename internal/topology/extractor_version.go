package topology

// extractor_version.go — knowing when an unchanged file must be read again.
//
// A file's mtime and content hash say whether the FILE changed. They cannot say that
// the code reading it did, and an index that asks only the first question keeps the
// symbols of an old extractor for as long as nobody edits the file. So each file row
// also carries the version of the extractor that read it.
//
// The versions are not numbers someone bumps. extractorVersions is generated: each is a
// hash of every declaration its extractor can reach and of the version go.mod gives its
// parser: a module's, or the Go toolchain's for the Go extractor. A test in internal/cli recomputes them and fails when the table is behind
// the code, so an extractor cannot change without its files being re-read.

//go:generate go test ../cli -run TestExtractorVersions_MatchTheCode -update-extractor-versions

// ExtractorVersion returns the version of the extractor for language, or "" when plumb
// has none.
func ExtractorVersion(language string) string { return extractorVersions[language] }

// fileStamp is what a file's index row was derived from: its content, and the extractor
// that read it. A row whose stamp differs from the file's current one is stale.
type fileStamp struct {
	hash string // SHA-256 of the content; "" when no extractor covers the file
	lang string // the extractor's language, or the recognised but uncovered one
	ver  string // ExtractorVersion(lang) when the file was read; "" without an extractor
}
