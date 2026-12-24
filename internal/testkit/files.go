package testkit

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/plumbkit/plumb/internal/paths"
)

// TempDir creates a temp directory under the OS-level $TMPDIR rather
// than via t.TempDir(). Reason: pool.Detect walks up to the filesystem root
// looking for ancestral markers. The plumb repo uses GOTMPDIR=.testcache to
// keep test binaries inside the project (Airlock Digital workaround), and
// go test's t.TempDir() honours GOTMPDIR — so a t.TempDir() lands inside the
// plumb source tree, and Detect finds plumb's own go.mod as an ancestor
// marker. Going via os.MkdirTemp("", …) bypasses GOTMPDIR and lands under
// /var/folders (macOS) / /tmp (Linux) where no Go module exists above.
//
// The result is canonicalised, because a workspace root is (issue #263). On
// macOS os.MkdirTemp lands under /var/folders, and /var is a symlink to
// /private/var — so an uncanonicalised fixture hands the test one spelling while
// the pin holds the other, and every assertion comparing them fails for a reason
// that has nothing to do with what is under test. Canonicalising here keeps the
// fixture honest about what plumb actually stores; it is not a way to make the
// assertions agree, which is why the deliberate two-spellings tests build their
// alias explicitly rather than relying on the platform's.
func TempDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "plumb-detect-*") //nolint:usetesting // t.TempDir is inside this repository; see above
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return paths.Canonical(dir)
}

// WriteFile writes data to path, creating parent dirs as needed.
func WriteFile(t *testing.T, path, data string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
}

// Mkdir creates path and its parents.
func Mkdir(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(path, 0o755); err != nil {
		t.Fatal(err)
	}
}

// GitDir makes dir a git-rooted project so lsppool.Pool.Detect resolves it
// with LanguageNone — no real LSP binary is needed for the re-pin tests.
func GitDir(t *testing.T, dir string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(dir, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
}

// WriteN writes n files named <stem><i><ext> under dir/sub.
func WriteN(t *testing.T, dir, sub, stem, ext string, n int) {
	t.Helper()
	for i := range n {
		WriteFile(t, filepath.Join(dir, sub, fmt.Sprintf("%s%d%s", stem, i, ext)), "x\n")
	}
}

// WriteProjectConfig writes body as workspace's .plumb/config.toml.
func WriteProjectConfig(t *testing.T, workspace, body string) {
	t.Helper()
	dir := filepath.Join(workspace, ".plumb")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "config.toml"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

// MarkedRoot is a TempDir holding one root-marker file, such as go.mod.
func MarkedRoot(t *testing.T, marker string) string {
	t.Helper()
	dir := TempDir(t)
	if err := os.WriteFile(filepath.Join(dir, marker), []byte("x\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return dir
}

// AliasedWorkspace builds one project directory reachable by two spellings and
// returns them: the resolved path, and an equivalent path that traverses a symlink.
// The project carries a .git marker so Detect resolves it as a root with no
// language server.
func AliasedWorkspace(t *testing.T) (realRoot, alias string) {
	t.Helper()
	base := TempDir(t)
	realRoot = filepath.Join(base, "real", "proj")
	Mkdir(t, realRoot)
	GitDir(t, realRoot)
	if err := os.Symlink(filepath.Join(base, "real"), filepath.Join(base, "alias")); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	alias = filepath.Join(base, "alias", "proj")

	// The fixture is only meaningful if the two spellings really are the textual
	// mismatch the bug needs. A lexical clean — what sameWorkspace, NotifyKey and
	// the peer caches all use — must consider them different places.
	if filepath.Clean(realRoot) == filepath.Clean(alias) {
		t.Fatalf("fixture is not aliased: both spellings clean to %q", realRoot)
	}
	return realRoot, alias
}

// FileExists reports whether path exists.
func FileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}
