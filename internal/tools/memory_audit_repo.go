package tools

// memory_audit_repo.go — the repository half of `plumb memory audit`: what git
// says the workspace contains and what has changed in it, read once and then
// asked about by every memory.
//
// Three reads, none per memory: `git ls-files --recurse-submodules` for the files
// a path can resolve to, `git ls-files --stage` for the submodules that hide
// their history from the superproject's own log, and one `git log --name-only`
// pass per repository that an anchor lives in. Every one is a read-only plumbing
// command run through gitCommand with --no-optional-locks, so the audit cannot
// strand an index lock or change the repository.

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/plumbkit/plumb/internal/memory"
	"github.com/plumbkit/plumb/internal/paths"
)

// auditRunner runs one git command for the audit in dir and returns its stdout.
// It is a parameter, not a global, so a test can count the commands a run makes.
type auditRunner func(ctx context.Context, dir string, args ...string) ([]byte, error)

// runAuditGit is the auditRunner the CLI uses. core.quotePath=false keeps a
// non-ASCII file name from arriving quoted, and gitDirCommand makes the repository
// the one at dir even when the process was started with GIT_DIR set.
func runAuditGit(ctx context.Context, dir string, args ...string) ([]byte, error) {
	argv := gitReadArgv(append([]string{"-C", dir, "-c", "core.quotePath=false"}, args...))
	out, err := gitDirCommand(ctx, argv...).Output()
	if err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			return nil, fmt.Errorf("git %s: %w: %s", args[0], err, strings.TrimSpace(string(exit.Stderr)))
		}
		return nil, fmt.Errorf("git %s: %w", args[0], err)
	}
	return out, nil
}

// auditSubmodule is a submodule the workspace's files include, by path prefix.
type auditSubmodule struct {
	prefix  string
	present bool // checked out, so its history can be read
}

// auditRepo is the audit's view of the workspace repository.
type auditRepo struct {
	root string
	run  auditRunner

	fileSet    map[string]bool
	byBase     map[string][]string // base name -> files, in sorted order
	dirSet     map[string]bool
	dirsByBase map[string][]string
	files      []string
	subs       []auditSubmodule // longest prefix first
	goFiles    int
	// largeSkipped holds the tracked files too big for the name checks to read.
	largeSkipped map[string]bool

	since   time.Time
	history map[string]*auditHistory // by repository prefix; "" is the workspace's own
}

// openAuditRepo reads the workspace's file set. blind says why the audit cannot
// see history at all (empty when it can): outside a repository, in a shallow
// clone whose history is cut, or in a repository with no commit. In each case
// "no change found" would mean nothing, so every memory is undetermined.
func openAuditRepo(ctx context.Context, run auditRunner, root string) (*auditRepo, string) {
	out, err := run(ctx, root, "rev-parse", "--is-inside-work-tree", "--is-shallow-repository")
	if err != nil {
		return nil, "not inside a git repository, so no history to compare with"
	}
	lines := strings.Fields(string(out))
	if len(lines) < 1 || lines[0] != "true" {
		return nil, "not inside a git work tree, so no history to compare with"
	}
	if len(lines) > 1 && lines[1] == "true" {
		return nil, "shallow clone: its history is cut, so \"no change\" proves nothing"
	}
	if _, err := run(ctx, root, "rev-parse", "--verify", "--quiet", "HEAD"); err != nil {
		return nil, "repository has no commits, so no history to compare with"
	}
	listed, err := run(ctx, root, "ls-files", "--recurse-submodules", "-z")
	if err != nil {
		return nil, "git ls-files failed: " + err.Error()
	}
	r := &auditRepo{root: root, run: run, history: map[string]*auditHistory{}, largeSkipped: map[string]bool{}}
	r.index(splitNUL(listed))
	r.subs = r.discoverSubmodules(ctx, root, "", 0)
	sort.SliceStable(r.subs, func(i, j int) bool { return len(r.subs[i].prefix) > len(r.subs[j].prefix) })
	return r, ""
}

func splitNUL(b []byte) []string {
	var out []string
	for s := range strings.SplitSeq(string(b), "\x00") {
		if s != "" {
			out = append(out, s)
		}
	}
	return out
}

// index builds the lookup tables a path anchor resolves against.
func (r *auditRepo) index(files []string) {
	sort.Strings(files)
	r.files = files
	r.fileSet = make(map[string]bool, len(files))
	r.byBase = map[string][]string{}
	r.dirSet = map[string]bool{}
	r.dirsByBase = map[string][]string{}
	for _, f := range files {
		r.fileSet[f] = true
		base := path.Base(f)
		r.byBase[base] = append(r.byBase[base], f)
		if strings.HasSuffix(f, ".go") {
			r.goFiles++
		}
		for d := path.Dir(f); d != "." && d != "/" && !r.dirSet[d]; d = path.Dir(d) {
			r.dirSet[d] = true
			r.dirsByBase[path.Base(d)] = append(r.dirsByBase[path.Base(d)], d)
		}
	}
	for _, dirs := range r.dirsByBase {
		sort.Strings(dirs)
	}
}

// discoverSubmodules lists the gitlinks under dir (whose own path inside the
// workspace is prefix), and those of each submodule that is checked out.
func (r *auditRepo) discoverSubmodules(ctx context.Context, dir, prefix string, depth int) []auditSubmodule {
	out, err := r.run(ctx, dir, "ls-files", "--stage", "-z")
	if err != nil {
		return nil
	}
	var subs []auditSubmodule
	for _, entry := range splitNUL(out) {
		meta, p, ok := strings.Cut(entry, "\t")
		if !ok || !strings.HasPrefix(meta, "160000 ") {
			continue
		}
		full := path.Join(prefix, p)
		_, statErr := os.Stat(filepath.Join(dir, filepath.FromSlash(p), ".git"))
		sub := auditSubmodule{prefix: full, present: statErr == nil}
		subs = append(subs, sub)
		if sub.present && depth < maxSubmoduleDepth {
			subs = append(subs, r.discoverSubmodules(ctx, filepath.Join(dir, filepath.FromSlash(p)), full, depth+1)...)
		}
	}
	return subs
}

// pathMatch is what a path anchor resolved to.
type pathMatch struct {
	kind       memory.AnchorKind
	path       string
	candidates []string // two or more paths the anchor could mean
	note       string
	// absentSub names the submodule the anchor lies under when it is not checked
	// out: its files are not listed, so the anchor can be neither found nor missing.
	absentSub string
}

// resolveWritten resolves a path the way the memory wrote it. A bare name with
// a leading `./` (c.Rooted) is the workspace root's own, so the root's file or
// directory is the match even when others share the name; a trailing slash
// (c.Dir) means a directory, so a file of that name is not a candidate. When the
// root has no such entry the explicit form says nothing more and the name is
// resolved as written without it (a memory written inside a submodule names its
// own root). Anything else is resolvePath.
func (r *auditRepo) resolveWritten(c memory.Candidate) pathMatch {
	if c.Rooted {
		switch {
		case r.fileSet[c.Ref] && !c.Dir:
			return pathMatch{kind: memory.AnchorFile, path: c.Ref}
		case r.dirSet[c.Ref]:
			return pathMatch{kind: memory.AnchorDir, path: c.Ref}
		}
	}
	return r.resolve(c.Ref, c.Dir)
}

// resolvePath finds ref among the workspace's files and directories.
func (r *auditRepo) resolvePath(ref string) pathMatch { return r.resolve(ref, false) }

// resolve finds ref among the workspace's files and directories (only the
// directories when dirOnly): an exact path first, then a path that ends with ref
// (a memory written inside a submodule names `internal/mcp/server.go` where the
// workspace sees `plumb/internal/mcp/server.go`). Two or more equal-footing
// matches are ambiguous, never picked.
//
// A bare name (no slash) is held to a stricter rule: it is ambiguous whenever
// two or more files, or with no file two or more directories, carry that name
// anywhere in the repository, the one at the root included. `config.go` in a
// memory does not say which of them it means, and reading it as the root one
// would pin the memory to a file it may not mean.
func (r *auditRepo) resolve(ref string, dirOnly bool) pathMatch {
	if m, ok := r.sharedBareName(ref, dirOnly); ok {
		return m
	}
	switch {
	case !dirOnly && r.fileSet[ref]:
		return pathMatch{kind: memory.AnchorFile, path: ref}
	case r.dirSet[ref]:
		return pathMatch{kind: memory.AnchorDir, path: ref}
	}
	if m, ok := r.trailingMatch(ref, dirOnly); ok {
		return m
	}
	for _, s := range r.subs {
		if !s.present && (ref == s.prefix || strings.HasPrefix(ref, s.prefix+"/")) {
			return pathMatch{absentSub: s.prefix}
		}
	}
	return pathMatch{}
}

// sharedBareName is the ambiguous match for a bare name (no slash) that two or
// more files carry, or with no file two or more directories. A directory-only
// lookup has no files to count.
func (r *auditRepo) sharedBareName(ref string, dirOnly bool) (pathMatch, bool) {
	if strings.Contains(ref, "/") {
		return pathMatch{}, false
	}
	var files []string
	if !dirOnly {
		files = r.byBase[ref]
	}
	if len(files) > 1 {
		return pathMatch{kind: memory.AnchorFile, candidates: files}, true
	}
	if dirs := r.dirsByBase[ref]; len(files) == 0 && len(dirs) > 1 {
		return pathMatch{kind: memory.AnchorDir, candidates: dirs}, true
	}
	return pathMatch{}, false
}

// trailingMatch finds the files, then the directories, whose path ends with ref
// (the directories only when dirOnly): one is a match, two or more are ambiguous.
func (r *auditRepo) trailingMatch(ref string, dirOnly bool) (pathMatch, bool) {
	base := path.Base(ref)
	tiers := []struct {
		kind memory.AnchorKind
		pool []string
	}{{memory.AnchorFile, r.byBase[base]}, {memory.AnchorDir, r.dirsByBase[base]}}
	if dirOnly {
		tiers = tiers[1:]
	}
	for _, tier := range tiers {
		var hits []string
		for _, p := range tier.pool {
			if strings.HasSuffix(p, "/"+ref) {
				hits = append(hits, p)
			}
		}
		switch len(hits) {
		case 0:
		case 1:
			return pathMatch{kind: tier.kind, path: hits[0], note: "matched by its trailing path"}, true
		default:
			return pathMatch{kind: tier.kind, candidates: hits}, true
		}
	}
	return pathMatch{}, false
}

// existsOnDisk reports whether ref names something in the work tree that git
// does not list: an untracked or ignored file or directory. ref has no `..`
// segment, so it cannot leave the workspace.
func (r *auditRepo) existsOnDisk(ref string) bool {
	_, err := os.Lstat(filepath.Join(r.root, filepath.FromSlash(ref)))
	return err == nil
}

// matchesAny reports whether a `paths:` glob attaches to at least one file.
func (r *auditRepo) matchesAny(glob string) bool {
	for _, f := range r.files {
		if memory.GlobMatches(glob, f) {
			return true
		}
	}
	return false
}

// routingIssues checks a memory's `paths:` globs against the workspace's files.
// A glob that matches nothing is wrong-root when the same glob behind a checked-out
// submodule's prefix matches: the memory was written inside the submodule and
// the workspace sees its files one directory deeper.
func (r *auditRepo) routingIssues(globs []string) []memory.RoutingIssue {
	var issues []memory.RoutingIssue
	for _, g := range globs {
		if r.matchesAny(g) {
			continue
		}
		issue := memory.RoutingIssue{Glob: g, Cause: memory.CauseMatchesNothing}
		for _, s := range r.subs {
			if prefixed := s.prefix + "/" + g; s.present && r.matchesAny(prefixed) {
				issue.Cause, issue.Suggest = memory.CauseWrongRoot, prefixed
				break
			}
		}
		issues = append(issues, issue)
	}
	return issues
}

// ownerOf names the repository that holds path and the path inside it: the
// checked-out submodule with the longest matching prefix, or the workspace's own.
func (r *auditRepo) ownerOf(p string) (prefix, rel string) {
	for _, s := range r.subs {
		if !s.present {
			continue
		}
		if p == s.prefix {
			return s.prefix, ""
		}
		if rest, ok := strings.CutPrefix(p, s.prefix+"/"); ok {
			return s.prefix, rest
		}
	}
	return "", p
}

// auditCommit is one commit of a history pass.
type auditCommit struct {
	when    time.Time
	hash    string
	subject string
}

// auditHistory is one repository's commits since the audit's earliest baseline
// and which of them touched each path and directory.
type auditHistory struct {
	commits []auditCommit
	touched map[string][]int // path or directory -> commit indexes; "" is any path
}

// logFormat prints one record per commit: a separator, the hash, the committer
// date and the subject; --name-only follows with the files, one per line.
const logFormat = "--format=%x1e%H%x1f%cI%x1f%s"

// logRecord is one parsed commit with its files.
type logRecord struct {
	commit auditCommit
	files  []string
}

// parseGitLog reads the output of `git log --name-only` in logFormat.
func parseGitLog(out []byte) []logRecord {
	var recs []logRecord
	for rec := range strings.SplitSeq(string(out), "\x1e") {
		head, files, _ := strings.Cut(rec, "\n")
		parts := strings.SplitN(head, "\x1f", 3)
		if len(parts) < 3 {
			continue
		}
		when, err := time.Parse(time.RFC3339, parts[1])
		if err != nil {
			continue
		}
		r := logRecord{commit: auditCommit{when: when, hash: parts[0], subject: parts[2]}}
		for f := range strings.SplitSeq(files, "\n") {
			if f = strings.TrimSpace(f); f != "" {
				r.files = append(r.files, f)
			}
		}
		recs = append(recs, r)
	}
	return recs
}

// historyOf reads the one `git log --name-only` pass for the repository at
// prefix, the first time something in it is asked about.
func (r *auditRepo) historyOf(ctx context.Context, prefix string) (*auditHistory, error) {
	if h, ok := r.history[prefix]; ok {
		return h, nil
	}
	dir := filepath.Join(r.root, filepath.FromSlash(prefix))
	out, err := r.run(ctx, dir, "log", "--no-renames", "--name-only", "--relative", logFormat, "--since="+r.since.UTC().Format(time.RFC3339))
	if err != nil {
		return nil, err
	}
	h := &auditHistory{touched: map[string][]int{}}
	for i, rec := range parseGitLog(out) {
		h.commits = append(h.commits, rec.commit)
		h.mark(i, rec.files)
	}
	r.history[prefix] = h
	return h, nil
}

// mark records that commit i touched files and every directory above them.
func (h *auditHistory) mark(i int, files []string) {
	add := func(key string) {
		if l := h.touched[key]; len(l) == 0 || l[len(l)-1] != i {
			h.touched[key] = append(l, i)
		}
	}
	if len(files) > 0 {
		add("")
	}
	for _, f := range files {
		add(f)
		for d := path.Dir(f); d != "." && d != "/"; d = path.Dir(d) {
			add(d)
		}
	}
}

// since counts the commits touching key after baseline and names the newest.
func (h *auditHistory) since(key string, baseline time.Time) (int, memory.CommitRef) {
	var n int
	var newest auditCommit
	for _, i := range h.touched[key] {
		c := h.commits[i]
		if !c.when.After(baseline) {
			continue
		}
		if n == 0 || c.when.After(newest.when) {
			newest = c
		}
		n++
	}
	if n == 0 {
		return 0, memory.CommitRef{}
	}
	hash := newest.hash
	if len(hash) > 10 {
		hash = hash[:10]
	}
	return n, memory.CommitRef{Hash: hash, Date: newest.when.UTC().Format("2006-01-02"), Subject: newest.subject}
}

// firstAdds finds, in one pass, the earliest commit that added each file under
// dirRel (a path inside the workspace), keyed by workspace-relative path.
func (r *auditRepo) firstAdds(ctx context.Context, dirRel string) (map[string]time.Time, error) {
	out, err := r.run(ctx, r.root, "log", "--no-renames", "--diff-filter=A", "--name-only", "--relative", logFormat, "--", dirRel)
	if err != nil {
		return nil, err
	}
	first := map[string]time.Time{}
	for _, rec := range parseGitLog(out) {
		for _, f := range rec.files {
			if t, ok := first[f]; !ok || rec.commit.when.Before(t) {
				first[f] = rec.commit.when
			}
		}
	}
	return first, nil
}

// repoRelative returns dir as a slash path inside root, and false when dir lies
// outside it. Symlinks are resolved on both sides, since a temporary directory
// is often reached through one.
func repoRelative(root, dir string) (string, bool) {
	rel, err := filepath.Rel(paths.Canonical(root), paths.Canonical(dir))
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", false
	}
	return filepath.ToSlash(rel), true
}

// readAuditFile reads a tracked file under the workspace, bounded by
// maxScreenBytes so a stray large file cannot turn the audit into a memory
// problem. rel comes from git ls-files under the workspace, not from a memory's
// text. A tracked path that is a FIFO or a device in the work tree is not read
// (readRegularFile does not open it), and one over the cap is counted.
func (r *auditRepo) readAuditFile(rel string) ([]byte, bool) {
	data, err := readRegularFile(filepath.Join(r.root, filepath.FromSlash(rel)), maxScreenBytes)
	var big tooLargeError
	if errors.As(err, &big) {
		r.largeSkipped[rel] = true
	}
	return data, err == nil
}
