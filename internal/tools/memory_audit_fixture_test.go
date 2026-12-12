package tools

// memory_audit_fixture_test.go — a throwaway repository for the memory audit's
// tests: its own `git init` inside t.TempDir(), commits at dates the test names,
// and a git environment that a developer's own configuration cannot reach.

import (
	"context"
	"crypto/sha256"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/plumbkit/plumb/internal/memory"
)

// isolateGitEnv clears every inherited GIT_* variable (a hook's GIT_DIR would
// point the fixture's git at the real repository), then pins the identity and
// configuration the fixture's commits and the audit's reads run under.
func isolateGitEnv(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not on PATH")
	}
	for _, kv := range os.Environ() {
		if name, _, ok := strings.Cut(kv, "="); ok && strings.HasPrefix(name, "GIT_") {
			t.Setenv(name, "") // registers the restore ...
			if err := os.Unsetenv(name); err != nil {
				t.Fatal(err)
			}
		}
	}
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_AUTHOR_NAME", "Fixture")
	t.Setenv("GIT_AUTHOR_EMAIL", "fixture@example.com")
	t.Setenv("GIT_COMMITTER_NAME", "Fixture")
	t.Setenv("GIT_COMMITTER_EMAIL", "fixture@example.com")
}

// auditFixture is one workspace directory under test.
type auditFixture struct {
	t    *testing.T
	root string
}

// newAuditFixture makes an empty workspace directory, not yet a repository.
func newAuditFixture(t *testing.T) *auditFixture {
	t.Helper()
	isolateGitEnv(t)
	// A subdirectory, so GIT_CEILING_DIRECTORIES can stop git at its parent: the
	// test tree sits inside the real repository's checkout.
	root := filepath.Join(t.TempDir(), "ws")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	return &auditFixture{t: t, root: root}
}

// newGitFixture is newAuditFixture with `git init` run in it.
func newGitFixture(t *testing.T) *auditFixture {
	t.Helper()
	f := newAuditFixture(t)
	f.git("init", "-q", "-b", "main")
	f.git("config", "commit.gpgsign", "false")
	return f
}

// siblingRepo makes another repository next to the workspace, for use as a
// submodule's source.
func (f *auditFixture) siblingRepo(name string) *auditFixture {
	f.t.Helper()
	root := filepath.Join(filepath.Dir(f.root), name)
	if err := os.MkdirAll(root, 0o755); err != nil {
		f.t.Fatal(err)
	}
	sib := &auditFixture{t: f.t, root: root}
	sib.git("init", "-q", "-b", "main")
	sib.git("config", "commit.gpgsign", "false")
	return sib
}

// addSubmodule adds src as a submodule at path and commits the pointer.
func (f *auditFixture) addSubmodule(date, path string, src *auditFixture) {
	f.t.Helper()
	f.gitAt(f.root, date, "submodule", "add", "-q", src.root, path)
	f.commit(date, "add submodule "+path)
}

// git runs a git command in the workspace and fails the test on error.
func (f *auditFixture) git(args ...string) string {
	f.t.Helper()
	return f.gitAt(f.root, "", args...)
}

func (f *auditFixture) gitAt(dir, date string, args ...string) string {
	f.t.Helper()
	argv := append([]string{"-c", "protocol.file.allow=always", "-c", "commit.gpgsign=false"}, args...)
	cmd := exec.Command("git", argv...)
	cmd.Dir = dir
	cmd.Env = os.Environ()
	if date != "" {
		cmd.Env = append(cmd.Env, "GIT_AUTHOR_DATE="+date, "GIT_COMMITTER_DATE="+date)
	}
	out, err := cmd.CombinedOutput()
	if err != nil {
		f.t.Fatalf("git %v in %s: %v\n%s", args, dir, err, out)
	}
	return string(out)
}

// write puts a file under the workspace, making its directories.
func (f *auditFixture) write(rel, content string) {
	f.t.Helper()
	full := filepath.Join(f.root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		f.t.Fatal(err)
	}
	if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
		f.t.Fatal(err)
	}
}

// commit stages everything under the workspace except the memories and commits
// it with both dates set to date (RFC 3339).
func (f *auditFixture) commit(date, msg string) {
	f.t.Helper()
	f.gitAt(f.root, date, "add", "-A", "--", ".", ":(exclude).plumb")
	f.gitAt(f.root, date, "commit", "-q", "--allow-empty", "-m", msg)
}

// commitMemories commits the memory files themselves, so their first commit is
// the baseline of a memory with no date of its own.
func (f *auditFixture) commitMemories(date, msg string) {
	f.t.Helper()
	f.gitAt(f.root, date, "add", "-A", "--", ".plumb")
	f.gitAt(f.root, date, "commit", "-q", "-m", msg)
}

// memoryDir is where the workspace's memories live.
func (f *auditFixture) memoryDir() string { return memory.Dir(f.root) }

// memory writes <memoryDir>/<name>.md in Claude Code's header shape, with
// `metadata.modified` set to modified (RFC 3339; "" leaves it out).
func (f *auditFixture) memory(name, typ, modified, body string) {
	f.t.Helper()
	var hdr strings.Builder
	hdr.WriteString("---\nname: " + name + "\ndescription: fixture\nmetadata:\n  node_type: memory\n")
	if typ != "" {
		hdr.WriteString("  type: " + typ + "\n")
	}
	if modified != "" {
		hdr.WriteString("  modified: " + modified + "\n")
	}
	hdr.WriteString("---\n\n" + body + "\n")
	f.rawMemory(name, hdr.String())
}

// rawMemory writes <memoryDir>/<name>.md exactly as given.
func (f *auditFixture) rawMemory(name, content string) {
	f.t.Helper()
	if err := os.MkdirAll(f.memoryDir(), 0o755); err != nil {
		f.t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(f.memoryDir(), name+".md"), []byte(content), 0o644); err != nil {
		f.t.Fatal(err)
	}
}

// request is an audit of the workspace's own memory directory.
func (f *auditFixture) request() MemoryAuditRequest {
	return MemoryAuditRequest{Workspace: f.root, Sources: []MemoryAuditSource{{Label: "workspace", Dir: f.memoryDir()}}}
}

// audit runs the audit and fails the test on error.
func (f *auditFixture) audit() memory.AuditReport {
	f.t.Helper()
	return f.auditWith(f.request())
}

func (f *auditFixture) auditWith(req MemoryAuditRequest) memory.AuditReport {
	f.t.Helper()
	rep, err := RunMemoryAudit(context.Background(), req)
	if err != nil {
		f.t.Fatalf("RunMemoryAudit: %v", err)
	}
	return rep
}

// entry returns the report's entry for a memory name.
func entryOf(t *testing.T, rep memory.AuditReport, name string) memory.AuditEntry {
	t.Helper()
	for _, e := range rep.Entries {
		if e.Name == name {
			return e
		}
	}
	t.Fatalf("no entry for memory %q in %d entries", name, len(rep.Entries))
	return memory.AuditEntry{}
}

// anchorOf returns the first anchor of an entry with the given kind and ref.
func anchorOf(t *testing.T, e memory.AuditEntry, kind memory.AnchorKind, ref string) memory.AnchorResult {
	t.Helper()
	for _, a := range e.Anchors {
		if a.Kind == kind && a.Ref == ref {
			return a
		}
	}
	t.Fatalf("memory %q has no %s anchor %q: %+v", e.Name, kind, ref, e.Anchors)
	return memory.AnchorResult{}
}

// treeDigest lists every file under root with its content hash and modification
// time, with the git directory reduced to its index file, which is the one a
// careless read-only command would touch. Two equal digests mean nothing moved.
func treeDigest(t *testing.T, root string) string {
	t.Helper()
	var lines []string
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, p)
		if rel == ".git" {
			return nil
		}
		if strings.HasPrefix(rel, ".git"+string(filepath.Separator)) && rel != filepath.Join(".git", "index") {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if d.IsDir() {
			return nil
		}
		data, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		lines = append(lines, fmt.Sprintf("%s %x %d", filepath.ToSlash(rel), sha256.Sum256(data), info.ModTime().UnixNano()))
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return strings.Join(lines, "\n")
}
