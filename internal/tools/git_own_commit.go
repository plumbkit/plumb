package tools

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/plumbkit/plumb/internal/textfmt"
)

// git_own_commit.go is git commit with own_changes: true. Agents that share one working
// tree each commit what they wrote through plumb, also when two of them changed one file.
//
// The commit is built in an index of its own (git_own_index.go), so nothing of a peer's
// is staged, unstaged or moved, and it is planned while the repository's lock is held,
// so no other plumb commit comes between the plan and the result. What each file
// contributes is git_own_plan.go's to say.
//
// Hooks run as for every commit, in the shared working tree. They therefore check the
// peers' uncommitted changes together with the commit, and a pass says nothing about the
// commit alone. For Go the compiler is asked about exactly that before anything is
// committed (compileOwn).

// ownCommit is a planned commit of the caller's changes.
type ownCommit struct {
	repo  ownRepo
	files []ownEntry
	left  []string // what stays uncommitted: "path (whose)"
	note  string   // the compile check's line
}

// ownEntry is one path as the commit will hold it.
type ownEntry struct {
	rel       string
	content   version
	disk      version
	mode      string
	shared    bool // the file also holds changes that stay behind
	committed gitEntry
}

// ownCommitArgs refuses what does not go with own_changes.
func (a gitToolArgs) ownCommitArgs() error {
	switch {
	case !a.OwnChanges:
		return nil
	case a.Subcommand != "commit":
		return fmt.Errorf("git: own_changes says what a commit takes, so it applies to commit, not %q", a.Subcommand)
	case a.Amend:
		return errors.New("git commit: own_changes makes a new commit; it cannot be combined with amend")
	}
	return nil
}

// ownCommitChild returns child set up to commit only the caller's changes, limited to
// a.Files when there are any. The work is done once runGit holds the repository's lock.
func (t *Git) ownCommitChild(a gitToolArgs, child gitChildSpec) gitChildSpec {
	child.prepare = func(ctx context.Context, repoRoot string) (*preparedChild, error) {
		plan, err := t.planOwnCommit(ctx, repoRoot, a.Files)
		if err != nil {
			return nil, err
		}
		return plan.stage(ctx)
	}
	return child
}

func (t *Git) planOwnCommit(ctx context.Context, repoRoot string, files []string) (*ownCommit, error) {
	if t.deps.FileWrites == nil {
		return nil, badArgument(errors.New("git commit: own_changes needs the write history, which is not available here. Name the paths in files instead"))
	}
	repo, err := openOwnRepo(ctx, repoRoot)
	if err != nil {
		return nil, err
	}
	changed, err := repo.changed(ctx, files)
	if err != nil {
		return nil, err
	}
	plan, problems, err := t.judgeAll(ctx, repo, changed)
	if err != nil {
		return nil, err
	}
	if len(problems) > 0 {
		return nil, badArgument(fmt.Errorf("git commit: nothing was committed. plumb cannot tell your changes from the others' in %s:\n%s"+
			"Agree with the other agent on who commits the whole file (commit it with files and without own_changes), "+
			"or name the other paths in files to leave these out",
			textfmt.Plural(len(problems), "this file", "these files"), bulletList(problems)))
	}
	if len(plan.files) == 0 {
		msg := "git commit: there is no uncommitted change of yours"
		if len(files) > 0 {
			msg += " in the files named"
		}
		if len(plan.left) > 0 {
			msg += ". Uncommitted and not yours:\n" + bulletList(plan.left)
		}
		return nil, badArgument(errors.New(msg))
	}
	return plan, t.compileOwn(ctx, plan, len(files) > 0)
}

func staysBehind(left []string, limited bool) string {
	var out string
	if limited {
		out = "If it is yours, in a file you did not name, name that file too. "
	}
	if len(left) > 0 {
		out += "Others' changes that stay behind:\n" + bulletList(left)
	}
	return out
}

func bulletList(items []string) string {
	const shown = 20
	var sb strings.Builder
	for i, it := range items {
		if i == shown {
			fmt.Fprintf(&sb, "  …(+%d more)\n", len(items)-i)
			break
		}
		fmt.Fprintf(&sb, "  %s\n", it)
	}
	return sb.String()
}

// ownRetryDelay is how long a file is given whose content is newer than its history: a
// write renames the file into place just before it is recorded.
const ownRetryDelay = 50 * time.Millisecond

// judgeAll sorts the changed files into what to commit, what to leave, and what stands in
// the way.
func (t *Git) judgeAll(ctx context.Context, repo ownRepo, changed []changedPath) (*ownCommit, []string, error) {
	plan := &ownCommit{repo: repo}
	var problems []string
	paths := make([]string, len(changed))
	for i, c := range changed {
		paths[i] = repo.abs(c.rel)
	}
	for attempt := range 2 {
		disk := make([]diskFile, len(changed))
		for i := range changed {
			disk[i] = readDisk(paths[i]) // before the history, which then covers it
		}
		writes, err := t.deps.FileWrites(ctx, paths)
		if err != nil {
			return nil, nil, fmt.Errorf("git commit: nothing was committed, because plumb cannot tell which changes are yours: %w", err)
		}
		plan.files, plan.left, problems = nil, nil, nil
		for i, c := range changed {
			if err := t.judgeOne(ctx, plan, &problems, c, disk[i], writes[paths[i]]); err != nil {
				return nil, nil, err
			}
		}
		if len(problems) == 0 || attempt > 0 {
			break
		}
		time.Sleep(ownRetryDelay)
	}
	return plan, problems, nil
}

func (t *Git) judgeOne(ctx context.Context, plan *ownCommit, problems *[]string, c changedPath, disk diskFile, writes []RecordedWrite) error {
	if !disk.regular || !c.committed.regular() {
		plan.left = append(plan.left, c.rel+" (not a regular file)")
		return nil
	}
	if len(writes) == 0 { // most often, and git need not be asked for the content
		plan.left = append(plan.left, c.rel+" (no recorded writer)")
		return nil
	}
	head, err := plan.repo.content(ctx, c.committed, c.rel)
	if err != nil {
		return err
	}
	if head == disk.version {
		return nil // only its mode or its staged state differs
	}
	v := plan.repo.file(ctx, c.rel, disk.version, head, writes).judge(func(path string) (ownFile, error) {
		return t.ownSource(ctx, plan.repo, path)
	})
	switch {
	case v.problem != "":
		*problems = append(*problems, c.rel+": "+v.problem)
	case !v.take:
		plan.left = append(plan.left, c.rel+" ("+v.others+")")
	default:
		plan.files = append(plan.files, ownEntry{
			rel: c.rel, content: v.commit, disk: disk.version, mode: cmp.Or(c.committed.mode, disk.mode()),
			shared: v.commit != disk.version, committed: c.committed,
		})
		if v.others != "" {
			plan.left = append(plan.left, "part of "+c.rel+" ("+v.others+")")
		}
	}
	return nil
}

// ownSource is the file a rename or a copy took its content from, for judging where its content came from.
func (t *Git) ownSource(ctx context.Context, repo ownRepo, path string) (ownFile, error) {
	rel, err := filepath.Rel(repo.root, path)
	if err != nil || strings.HasPrefix(rel, "..") {
		return ownFile{}, errOutside
	}
	rel = filepath.ToSlash(rel)
	writes, err := t.deps.FileWrites(ctx, []string{path})
	if err != nil {
		return ownFile{}, err
	}
	head, err := repo.content(ctx, repo.committed[rel], rel)
	return repo.file(ctx, rel, version{}, head, writes[path]), err
}

// file is what judge needs to know of one path.
func (r ownRepo) file(ctx context.Context, rel string, disk, head version, writes []RecordedWrite) ownFile {
	return ownFile{
		rel: rel, disk: disk, head: head, writes: writes,
		committed: func() []string { return r.earlierVersions(ctx, rel) },
		lastCommit: func() int64 {
			out, err := r.git(ctx, nil, "log", "-1", "--format=%ct", r.head, "--", ":(literal)"+rel)
			n, perr := strconv.ParseInt(strings.TrimSpace(out), 10, 64)
			if err != nil || perr != nil {
				return 0 // never committed, or unknown: every write counts
			}
			return n
		},
	}
}

// compileOwn asks the Go compiler about the commit as it will be, without the changes that
// stay behind. The working tree compiles with both, which hides a commit that needs a
// peer's uncommitted function; the peer's checkout of it would be the first to notice.
//
// limited says that the caller named files, so that what is missing can be its own.
func (t *Git) compileOwn(ctx context.Context, plan *ownCommit, limited bool) error {
	if !t.deps.compileGateOn(ctx) || t.deps.WorkspaceFn == nil {
		return nil
	}
	files, differs, err := plan.goFiles(ctx)
	if err != nil {
		return err
	}
	if !differs {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, compileGateBudget)
	defer cancel()
	groups, _ := goModulesOf(t.deps.WorkspaceFn(ctx), files)
	var broken []string
	for _, g := range groups {
		errs, err := compileCommitted(ctx, g)
		if err != nil {
			plan.note = "compile check of the commit alone: not made (" + err.Error() + ")"
			return nil
		}
		broken = append(broken, errs...)
	}
	if len(broken) > 0 {
		return badArgument(fmt.Errorf("git commit: nothing was committed. Your changes alone do not compile: they need something that would stay uncommitted.\n%s"+
			"%sLet the agent whose it is commit first, or commit the files whole with files and without own_changes",
			listGoErrors(broken), staysBehind(plan.left, limited)))
	}
	if len(groups) > 0 {
		plan.note = "compile check of the commit alone: pass (go)"
	}
	return nil
}

// compileCommitted returns the errors g has as committed and not as it is on disk.
func compileCommitted(ctx context.Context, g goModuleFiles) ([]string, error) {
	runs, active := mutationRun.interferes(g.root)
	if active {
		return nil, errors.New("a mutation_test run is changing files here")
	}
	o, err := newGoOverlay(g.files)
	if err != nil {
		return nil, err
	}
	defer o.Close()
	dirs := g.survivingDirs()
	if len(dirs) == 0 {
		return nil, nil
	}
	after, err := compileGo(ctx, g.root, dirs, true, o, compileGateBudget)
	if err != nil || len(after.errs) == 0 {
		return nil, err
	}
	before, err := compileGo(ctx, g.root, existingGoDirs(g.files), true, nil, compileGateBudget)
	if err != nil {
		return nil, err
	}
	if now, _ := mutationRun.interferes(g.root); now != runs {
		return nil, errors.New("a mutation_test run changed files here meanwhile")
	}
	var out []string
	for _, e := range newGoErrors(before.errs, after.errs) {
		out = append(out, e.at(g.root))
	}
	return out, nil
}

// survivingDirs are the directories that still hold a Go file once g is in place.
func (g goModuleFiles) survivingDirs() []string {
	absent := map[string]bool{}
	for _, f := range g.files {
		absent[f.path] = f.absent
	}
	return slices.DeleteFunc(g.dirs(), func(dir string) bool {
		if slices.ContainsFunc(g.files, func(f overlayFile) bool { return !f.absent && filepath.Dir(f.path) == dir }) {
			return false
		}
		onDisk, _ := filepath.Glob(filepath.Join(dir, "*.go"))
		return !slices.ContainsFunc(onDisk, func(p string) bool { return !absent[p] })
	})
}
