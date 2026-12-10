package arch

import (
	"bufio"
	"bytes"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// trackerID matches a card ID from the maintainers' private tracker. This is a
// public repository: no reader can open that board, so an ID in a comment, a
// test message, a doc or a changelog entry points at nothing and costs the
// sentence its meaning. The fix is to say what the change was, or to cite a
// public #PR or #issue.
var trackerID = regexp.MustCompile(`PLAN-[0-9]+`)

// trackerIDSkipDirs are directory base names never scanned. They hold other
// people's text (node_modules), generated output, VCS data, or local state that
// is not part of the repository.
var trackerIDSkipDirs = map[string]bool{
	".git":         true,
	".plumb":       true,
	".testcache":   true,
	"node_modules": true,
}

// trackerIDSkipPaths are slash-separated paths relative to the module root that
// are never scanned: the committed web bundle is generated (and minified), the
// release output is build residue, and agent worktrees under .claude/worktrees
// are other checkouts that merely happen to live inside this one.
var trackerIDSkipPaths = map[string]bool{
	"dist":                 true,
	"internal/web/ui/dist": true,
	".claude/worktrees":    true,
}

const (
	// trackerIDMaxFileBytes bounds what is read; a larger file is not source or
	// prose a person wrote.
	trackerIDMaxFileBytes = 8 << 20
	// trackerIDMaxLineBytes is the longest single line the scan accepts. The
	// changelog has entries of several kilobytes on one line.
	trackerIDMaxLineBytes = 4 << 20
)

// findTrackerIDs returns "name:line" for every line of r that carries a tracker
// ID. It is the matcher the repository scan and its controls share.
func findTrackerIDs(name string, r io.Reader) ([]string, error) {
	var hits []string
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64*1024), trackerIDMaxLineBytes)
	for line := 1; sc.Scan(); line++ {
		if trackerID.Match(sc.Bytes()) {
			hits = append(hits, fmt.Sprintf("%s:%d", name, line))
		}
	}
	return hits, sc.Err()
}

// looksBinary reports whether the head of a file contains a NUL byte, the usual
// tell for a non-text file.
func looksBinary(head []byte) bool {
	return bytes.IndexByte(head, 0) >= 0
}

// scanFileForTrackerIDs scans one file, skipping anything that is not text.
func scanFileForTrackerIDs(path, rel string) ([]string, error) {
	f, err := os.Open(path) //nolint:gosec // G304: path comes from walking the module root
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()

	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if info.Size() > trackerIDMaxFileBytes {
		return nil, nil
	}
	br := bufio.NewReader(f)
	head, _ := br.Peek(8 << 10)
	if looksBinary(head) {
		return nil, nil
	}
	return findTrackerIDs(rel, br)
}

// trackerIDsInTree walks the module root and returns every "file:line" that
// carries a tracker ID, in walk order.
func trackerIDsInTree(t *testing.T, root string) []string {
	t.Helper()
	var hits []string
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, rerr := filepath.Rel(root, path)
		if rerr != nil {
			return rerr
		}
		rel = filepath.ToSlash(rel)
		if d.IsDir() {
			if trackerIDSkipDirs[d.Name()] || trackerIDSkipPaths[rel] {
				return filepath.SkipDir
			}
			return nil
		}
		// A symlink (CLAUDE.md and GEMINI.md point at AGENTS.md) is scanned once,
		// through its target.
		if !d.Type().IsRegular() {
			return nil
		}
		found, serr := scanFileForTrackerIDs(path, rel)
		if serr != nil {
			return fmt.Errorf("scanning %s: %w", rel, serr)
		}
		hits = append(hits, found...)
		return nil
	})
	if err != nil {
		t.Fatalf("walking %s: %v", root, err)
	}
	return hits
}

// TestNoPrivateTrackerIDs keeps private tracker IDs out of the repository. The
// controls come first: the matcher over in-memory text, and the whole walk over
// a small temporary tree with an exact expected hit list. So a scan that
// quietly matched nothing (a changed pattern, a walk that skips every
// directory, drops its hits or treats every file as binary) cannot pass for a
// clean repository.
func TestNoPrivateTrackerIDs(t *testing.T) {
	// Built at runtime so this file does not itself contain a match.
	id := "PLAN" + "-123"

	t.Run("control: a line with an ID is caught", func(t *testing.T) {
		sample := "// an ordinary line\n// the " + id + " regression\n// another ordinary line\n"
		hits, err := findTrackerIDs("sample.go", strings.NewReader(sample))
		if err != nil {
			t.Fatalf("scanning the sample: %v", err)
		}
		if len(hits) != 1 || hits[0] != "sample.go:2" {
			t.Fatalf("hits = %v, want exactly [sample.go:2]: the matcher must flag the line carrying %q", hits, id)
		}
	})

	t.Run("control: text without an ID is not flagged", func(t *testing.T) {
		sample := "EXPLAIN QUERY PLAN SELECT 1\n// a plan-less comment, see #123\nPLAN- and PLAN-x are not IDs\n"
		hits, err := findTrackerIDs("sample.go", strings.NewReader(sample))
		if err != nil {
			t.Fatalf("scanning the sample: %v", err)
		}
		if len(hits) != 0 {
			t.Fatalf("hits = %v, want none: only PLAN- followed by digits is a tracker ID", hits)
		}
	})

	t.Run("control: a binary file is skipped", func(t *testing.T) {
		if !looksBinary([]byte("\x7fELF\x00\x01 " + id)) {
			t.Fatal("a NUL byte in the head must mark a file as binary")
		}
		if looksBinary([]byte("plain text " + id)) {
			t.Fatal("text without a NUL byte must not be treated as binary")
		}
	})

	t.Run("control: the tree walk finds IDs and honours its skips", func(t *testing.T) {
		root := t.TempDir()
		files := map[string]string{
			"a.go":                         "package a\n// the " + id + " fix\n",
			"clean.md":                     "# nothing to see\n",
			"sub/c.txt":                    id + " in a nested file\n",
			"node_modules/dep/x.js":        "// " + id + " in someone else's code\n",
			"internal/web/ui/dist/app.js":  "/* " + id + " in a generated bundle */\n",
			".claude/worktrees/w/other.go": "// " + id + " in another checkout\n",
			"bin.dat":                      "\x00\x01binary " + id + "\n",
		}
		for rel, body := range files {
			p := filepath.Join(root, filepath.FromSlash(rel))
			if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		got := trackerIDsInTree(t, root)
		want := []string{"a.go:2", "sub/c.txt:1"}
		if strings.Join(got, ",") != strings.Join(want, ",") {
			t.Fatalf("hits = %v, want exactly %v: the walk must report IDs in scanned files and skip"+
				" node_modules, the web bundle, agent worktrees and binary files", got, want)
		}
	})

	t.Run("repository carries none", func(t *testing.T) {
		hits := trackerIDsInTree(t, repoRoot(t))
		if len(hits) > 0 {
			t.Errorf("%d line(s) cite a private tracker ID (PLAN followed by a number).\n"+
				"That board is not readable by anyone who sees this repository. Describe the change\n"+
				"in words, or cite a public #PR or #issue instead:\n  %s",
				len(hits), strings.Join(hits, "\n  "))
		}
	})
}
