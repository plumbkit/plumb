package tools

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/plumbkit/plumb/internal/textfmt"
)

// git_own_index.go is the git side of a commit of one agent's changes: reading the
// committed state, building the commit in a private index, and settling the shared index.
//
// The shared index gets the committed content of the same paths BEFORE the commit, and
// gets its old entries back when the commit fails. The other order has a window in which
// a crash leaves the old content staged, and the next plain commit, anybody's, would
// silently revert what was just committed; this order leaves at worst the caller's own
// changes staged.

// gitEntry is a path in a tree or an index; the zero value is a path it does not have.
type gitEntry struct{ mode, blob string }

func (e gitEntry) regular() bool { return e.mode == "" || strings.HasPrefix(e.mode, "100") }

// ownRepo is the repository as it was when the lock was taken.
type ownRepo struct {
	root      string
	head      string
	committed map[string]gitEntry // HEAD's tree
	staged    map[string]gitEntry // the shared index
}

func (r ownRepo) abs(rel string) string { return filepath.Join(r.root, filepath.FromSlash(rel)) }

// git runs one plumbing command and returns its output. env is added to the usual one.
func (r ownRepo) git(ctx context.Context, env []string, args ...string) (string, error) {
	return r.gitIn(ctx, env, nil, args...)
}

func (r ownRepo) gitIn(ctx context.Context, env []string, in io.Reader, args ...string) (string, error) {
	cmd := gitCommand(ctx, args...)
	cmd.Dir, cmd.Stdin = r.root, in
	cmd.Env = append(cmd.Env, env...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("git %s: %w: %s", args[0], err, strings.TrimSpace(stderr.String()))
	}
	return string(out), nil
}

// ownStates are the operations a commit would conclude. git itself refuses a commit of
// single paths in the middle of a merge for the same reason.
var ownStates = []string{"MERGE_HEAD", "CHERRY_PICK_HEAD", "REVERT_HEAD", "rebase-merge", "rebase-apply"}

func openOwnRepo(ctx context.Context, root string) (ownRepo, error) {
	r := ownRepo{root: root}
	run := func(args ...string) ([]byte, error) {
		out, err := r.git(ctx, nil, args...)
		return []byte(out), err
	}
	for _, name := range ownStates {
		info, err := gitStatePath(run, root, name)
		if err != nil {
			return r, err
		}
		if info != nil {
			return r, badArgument(fmt.Errorf("git commit: own_changes cannot be used while a merge, rebase, cherry-pick or revert is in progress (%s): the commit would conclude it", name))
		}
	}
	out, err := r.git(ctx, nil, "rev-parse", "--verify", "-q", "HEAD^{commit}")
	if err != nil {
		return r, badArgument(errors.New("git commit: own_changes needs a first commit to compare with"))
	}
	r.head = strings.TrimSpace(out)
	if out, err = r.git(ctx, nil, "ls-tree", "-r", "-z", r.head); err != nil {
		return r, err
	}
	r.committed = parseEntries(out, func(f []string) gitEntry { return gitEntry{mode: f[0], blob: f[2]} })
	if out, err = r.git(ctx, nil, gitNoOptionalLocks, "ls-files", "-s", "-z"); err != nil {
		return r, err
	}
	r.staged = parseEntries(out, func(f []string) gitEntry { return gitEntry{mode: f[0], blob: f[1]} })
	return r, nil
}

// parseEntries reads NUL-separated "<three fields>\t<path>" records.
func parseEntries(out string, entry func(fields []string) gitEntry) map[string]gitEntry {
	m := map[string]gitEntry{}
	for rec := range strings.SplitSeq(out, "\x00") {
		meta, path, ok := strings.Cut(rec, "\t")
		if f := strings.Fields(meta); ok && len(f) == 3 {
			m[path] = entry(f)
		}
	}
	return m
}

// changedPath is a path that differs between HEAD, the index and the disk.
type changedPath struct {
	rel       string
	committed gitEntry
}

// changed lists the changed paths, only those in files when it names any.
func (r ownRepo) changed(ctx context.Context, files []string) ([]changedPath, error) {
	out, err := r.git(ctx, nil, gitNoOptionalLocks, "status", "--porcelain=v1", "-z", "--untracked-files=all", "--no-renames")
	if err != nil {
		return nil, err
	}
	base, wanted, _ := canonicalAddPaths(r.root, files)
	hit := make([]bool, len(files))
	var all []changedPath
	for _, e := range parsePorcelainZ([]byte(out)) {
		named := len(files) == 0
		for i, w := range wanted {
			if dirWithinRoot(filepath.Join(base, filepath.FromSlash(e.path)), w) {
				hit[i], named = true, true
			}
		}
		if named {
			all = append(all, changedPath{rel: e.path, committed: r.committed[e.path]})
		}
	}
	for i, ok := range hit {
		if !ok {
			return nil, badArgument(fmt.Errorf("git commit: %s has no uncommitted change", files[i]))
		}
	}
	return all, nil
}

// content is a committed entry as a checkout would write it, so that it compares with the
// file on disk whatever line-ending or filter settings the repository has.
func (r ownRepo) content(ctx context.Context, e gitEntry, rel string) (version, error) {
	if e.blob == "" {
		return version{}, nil
	}
	out, err := r.git(ctx, nil, "cat-file", "--filters", "--path="+rel, e.blob)
	return version{exists: true, content: out}, err
}

// earlierCommits is how many commits of a file are looked through for a version the
// write history knows.
const earlierCommits = 20

func (r ownRepo) earlierVersions(ctx context.Context, rel string) []string {
	out, err := r.git(ctx, nil, "log", "-n", strconv.Itoa(earlierCommits), "--format=", "--raw", "--no-abbrev", "--no-renames", r.head, "--", ":(literal)"+rel)
	if err != nil {
		return nil
	}
	var shas []string
	for line := range strings.Lines(out) {
		f := strings.Fields(line) // :<old mode> <new mode> <old blob> <new blob> <status> <path>
		if len(f) < 6 || strings.Trim(f[3], "0") == "" {
			continue
		}
		if v, err := r.content(ctx, gitEntry{mode: f[1], blob: f[3]}, rel); err == nil {
			shas = append(shas, v.sha())
		}
	}
	return shas
}

// diskFile is a path in the working tree. regular is true for one that is absent.
type diskFile struct {
	version
	perm    os.FileMode
	regular bool
}

func (d diskFile) mode() string {
	if d.perm&0o100 != 0 {
		return "100755"
	}
	return "100644"
}

func readDisk(path string) diskFile {
	info, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return diskFile{regular: true}
	}
	if err != nil || !info.Mode().IsRegular() {
		return diskFile{}
	}
	b, err := os.ReadFile(path)
	return diskFile{version: version{exists: true, content: string(b)}, perm: info.Mode(), regular: err == nil}
}

// goFiles are the Go files the commit holds in another form than the disk, for the
// compiler. differs is false when nothing stays behind that could matter to it.
func (c *ownCommit) goFiles(ctx context.Context) (files []overlayFile, differs bool, err error) {
	taken := map[string]bool{}
	add := func(rel string, v version) {
		files = append(files, overlayFile{path: c.repo.abs(rel), content: []byte(v.content), absent: !v.exists})
	}
	for _, f := range c.files {
		if taken[f.rel] = true; filepath.Ext(f.rel) == ".go" {
			add(f.rel, f.content)
			differs = differs || f.shared
		}
	}
	if len(files) == 0 {
		return nil, false, nil
	}
	changed, err := c.repo.changed(ctx, nil)
	if err != nil {
		return nil, false, err
	}
	for _, p := range changed {
		if taken[p.rel] || filepath.Ext(p.rel) != ".go" || !p.committed.regular() {
			continue
		}
		v, err := c.repo.content(ctx, p.committed, p.rel)
		if err != nil {
			return nil, false, err
		}
		add(p.rel, v)
		differs = true
	}
	return files, differs, nil
}

// preparedChild is what a git child needs that is set up under the repository's lock.
type preparedChild struct {
	env []string
	// settle runs once the child has exited, still under the lock, with the child's
	// error. note goes with the result. A non-nil error turns a success into a failure.
	settle func(ctx context.Context, childErr error) (note string, err error)
}

// stagedOwn is the commit with its indexes in place.
type stagedOwn struct {
	*ownCommit
	dir    string
	tree   string
	before map[string]gitEntry // the shared index's entries that were replaced
	now    map[string]gitEntry // and what replaced them
}

// stage writes the content, builds the private index and updates the shared one.
func (c *ownCommit) stage(ctx context.Context) (*preparedChild, error) {
	s := &stagedOwn{ownCommit: c, before: map[string]gitEntry{}, now: map[string]gitEntry{}}
	var err error
	if s.dir, err = os.MkdirTemp("", "plumb-commit-*"); err != nil {
		return nil, fmt.Errorf("git commit: %w", err)
	}
	env := []string{"GIT_INDEX_FILE=" + s.index()}
	if err := s.build(ctx, env); err != nil {
		os.RemoveAll(s.dir)
		return nil, fmt.Errorf("git commit: nothing was committed: %w", err)
	}
	return &preparedChild{env: env, settle: s.settle}, nil
}

func (s *stagedOwn) build(ctx context.Context, env []string) error {
	entries := map[string]gitEntry{}
	for _, f := range s.files {
		e, err := s.repo.store(ctx, f.rel, f.mode, f.content)
		if err != nil {
			return err
		}
		entries[f.rel] = e
		staged := s.repo.staged[f.rel]
		if f.shared && staged != f.committed && staged != e {
			// Somebody staged the whole file as it is, a peer's changes included: it stays
			// staged, and what remains of it against the new commit is the peer's part.
			whole, err := s.repo.store(ctx, f.rel, f.mode, f.disk)
			if err != nil {
				return err
			}
			if staged == whole {
				continue
			}
		}
		if staged != e {
			s.before[f.rel], s.now[f.rel] = staged, e
		}
	}
	// Starting from a copy of the shared index keeps what it knows of each file's times,
	// without which git would read every file of the repository again.
	if err := s.copyIndex(ctx); err != nil {
		return err
	}
	if _, err := s.repo.git(ctx, env, "read-tree", "--reset", s.repo.head); err != nil {
		return err
	}
	if err := s.repo.setEntries(ctx, env, entries); err != nil {
		return err
	}
	tree, err := s.repo.git(ctx, env, "write-tree")
	if err != nil {
		return err
	}
	s.tree = strings.TrimSpace(tree)
	return s.repo.setEntries(ctx, nil, s.now)
}

func (s *stagedOwn) index() string { return filepath.Join(s.dir, "index") }

func (s *stagedOwn) copyIndex(ctx context.Context) error {
	path, err := s.repo.git(ctx, nil, "rev-parse", "--git-path", "index")
	if err != nil {
		return err
	}
	from := strings.TrimSpace(path)
	if !filepath.IsAbs(from) {
		from = filepath.Join(s.repo.root, from)
	}
	b, err := os.ReadFile(from)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	return os.WriteFile(s.index(), b, 0o600) //nolint:gosec // G703: the target is a fixed name in a directory os.MkdirTemp just made
}

// store writes v as an object, through the filters git add would apply.
func (r ownRepo) store(ctx context.Context, rel, mode string, v version) (gitEntry, error) {
	if !v.exists {
		return gitEntry{}, nil
	}
	out, err := r.gitIn(ctx, nil, strings.NewReader(v.content), "hash-object", "-w", "--stdin", "--path="+rel)
	return gitEntry{mode: mode, blob: strings.TrimSpace(out)}, err
}

func (r ownRepo) setEntries(ctx context.Context, env []string, entries map[string]gitEntry) error {
	if len(entries) == 0 {
		return nil
	}
	var in strings.Builder
	for rel, e := range entries {
		if e.blob == "" {
			e = gitEntry{mode: "0", blob: strings.Repeat("0", len(r.head))}
		}
		fmt.Fprintf(&in, "%s %s\t%s\x00", e.mode, e.blob, rel)
	}
	_, err := r.gitIn(ctx, env, strings.NewReader(in.String()), "update-index", "-z", "--index-info")
	return err
}

// ownSettleTimeout bounds the git commands that follow the commit. They run after a
// timeout or a cancellation too, so they do not inherit the call's context.
const ownSettleTimeout = 15 * time.Second

func (s *stagedOwn) settle(ctx context.Context, childErr error) (string, error) {
	defer os.RemoveAll(s.dir)
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), ownSettleTimeout)
	defer cancel()
	out, err := s.repo.git(ctx, nil, "log", "-1", "--format=%H %T %P", "HEAD")
	f := strings.Fields(out)
	if err != nil || len(f) < 2 {
		return "\nplumb could not check the result; look at `git log -1` and `git status` before you go on", nil
	}
	landed := f[0] != s.repo.head
	if landed && f[1] == s.tree {
		if childErr != nil {
			return "\nthe commit itself landed before git failed" + s.report(), nil
		}
		return s.report(), nil
	}
	if !landed {
		return s.unstage(ctx), nil
	}
	// A hook staged something of its own, which can be a peer's change as well as the
	// caller's: `git add` in a hook takes the whole file.
	if childErr != nil || len(f) != 3 || f[2] != s.repo.head {
		return "\nwhat was committed is not what plumb prepared; look at `git show --stat HEAD`", nil
	}
	if _, err := s.repo.git(ctx, nil, "update-ref", "-m", "plumb: own_changes undone", "HEAD", s.repo.head, f[0]); err != nil {
		return "", fmt.Errorf("git commit: a hook changed what was committed, and the commit %.12s could not be taken back (%w). Check it with `git show --stat HEAD`", f[0], err)
	}
	return "", fmt.Errorf("git commit: nothing was committed. A hook staged changes of its own, so the commit would have held more than your changes; it was taken back.%s\n"+
		"If the hook reformats files, run the formatter first and commit the files whole with files and without own_changes", s.unstage(ctx))
}

// unstage gives the shared index its old entries back, where nobody has replaced them.
func (s *stagedOwn) unstage(ctx context.Context) string {
	after, err := s.repo.git(ctx, nil, gitNoOptionalLocks, "ls-files", "-s", "-z")
	if err == nil {
		now := parseEntries(after, func(f []string) gitEntry { return gitEntry{mode: f[0], blob: f[1]} })
		for rel := range s.before {
			if now[rel] != s.now[rel] {
				delete(s.before, rel)
			}
		}
		err = s.repo.setEntries(ctx, nil, s.before)
	}
	if err != nil {
		return "\nyour changes are still staged (" + err.Error() + "); retry the commit, or unstage them with `git restore --staged`"
	}
	return ""
}

// report says what the commit took and what it left.
func (s *stagedOwn) report() string {
	names := make([]string, len(s.files))
	for i, f := range s.files {
		if names[i] = f.rel; f.shared {
			names[i] += " (your part)"
		}
	}
	slices.Sort(names)
	var sb strings.Builder
	fmt.Fprintf(&sb, "\nyour changes in %d %s:\n%s", len(names), textfmt.Plural(len(names), "file", "files"), bulletList(names))
	if len(s.left) > 0 {
		fmt.Fprintf(&sb, "left uncommitted, and seen by any hook that ran:\n%s", bulletList(s.left))
	}
	return strings.TrimRight(sb.String()+s.note, "\n")
}
