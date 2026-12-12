package tools

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/plumbkit/plumb/internal/paths"
)

// mutationtest_root.go decides WHERE mutation_test's commands run.
//
// The stored compile and test commands are resolved for the connection's
// workspace, so they run from that workspace's directory. A mutant in a git
// WORKTREE lives somewhere else entirely — typically inside the workspace
// directory, but in a different work-tree with its own copy of every file — and
// running the workspace's tests against it tests the other copy. Every mutant then
// reads SURVIVED with `compile ok` and `tests ok`, which is indistinguishable from
// "your assertions are vacuous": a verdict nothing stands behind, the failure mode
// the tool exists to prevent, reached through the directory instead of the mutant.
//
// The hazard is specific: a LINKED worktree (git worktree add) always has another
// copy of its files — the main work-tree, and any other worktree — that commands
// run from elsewhere reach instead. A file in the main work-tree of some other
// repository (a submodule, a sibling module a go.work or `make -C` reaches) has no
// such twin: commands that reach it at all reach it, as they always did.
//
// The rule, applied after preflight (files known and snapshotted, nothing mutated,
// nothing charged against the write budget) and before the baseline (nothing run),
// per command, against the work-tree its directory is in (the run tree):
//
//   - every mutated file is in the run tree, or in no git work-tree, or in the main
//     work-tree of a different repository: unchanged — the behaviour before
//     re-rooting existed, including the "no git safety net" warning;
//   - every mutated file is in ONE other work-tree of the run tree's repository:
//     the command runs from the same relative directory under that work-tree, and
//     the report says so;
//   - otherwise it is REFUSED before anything runs: files spread over several
//     work-trees, a file in a linked worktree the command cannot be moved into (of
//     another repository, or when the run directory is in none), a relative
//     directory the destination lacks or reaches through a symlink to somewhere
//     else, or a command argument naming an absolute path into the tree it would
//     be moved away from.
//
// A file in a SUBMODULE is placed by its outermost superproject: the submodule
// checked out inside a linked worktree is that worktree's copy, and its twin is the
// same submodule in the main checkout, however unrelated the submodule's own git
// directory looks. So both the files and the commands' directory are seen from
// the outermost superproject's work-tree (gitProbes.placement), and a submodule in
// a worktree re-roots into that worktree like any other file in it. The climb stops
// early at the INNERMOST repository that holds the commands' directory and every
// file (gitProbes.sharedLevel): a submodule's checkout and a linked worktree of that
// same submodule are two work-trees of it, as are lib and lib's worktree x for a
// file in x's own nested submodule, and climbing further would compare trees that
// only one side has, making them look unrelated. When no repository is shared by
// all the files together but one of them alone would move the commands, the run is
// refused (gitProbes.splitLevels): the outermost placement would keep the commands
// where they are and test their own copy of that file.
//
// "Same repository" is git's own answer (the common git directory), and the paths
// compared are ones git printed, so a symlinked workspace, a case-insensitive
// volume or a relative common directory cannot make two spellings disagree. One
// refinement (gitTree.key): a submodule checked out inside a superproject's linked
// worktree has its git directory under that worktree's, yet holds a copy of the same
// files as the main checkout's submodule, so a submodule checkout is identified by
// its superproject's identity plus its name, both taken from git's own answers.
//
// When git cannot answer for a directory (a checkout owned by another user without
// a safe.directory entry, or no git on the daemon's PATH), the nearest .git is read
// directly instead (diskProbe) and the same rule applied to what it says. Such an
// answer is good enough to leave a command where it is — the behaviour before
// re-rooting existed — but never to MOVE one: a run that would need re-rooting on
// a guess is refused with git's own reason. (A mutated file that git cannot say is
// clean never gets this far: preflight refuses it, as the write tools' dirty guard
// does. This fallback is for the commands' directory, and for a placement git
// cannot answer for a file whose status it read.)

// mutationReroot records that one resolved command was moved to another
// work-tree, for the report and for a baseline refusal to say where it ran.
//
// Concurrency: an immutable value once built.
type mutationReroot struct {
	// from is the work-tree root the command would have run in; dir is the
	// directory it runs in instead (the destination work-tree plus the same
	// relative directory).
	from, dir string
}

// planDirNote is runDirNote for a plan. A command that was re-rooted must not be
// described by runDirNote, which would call its directory the workspace root or
// the configured working_dir — both false for a directory the command was moved
// to, and the wrong place to send a reader looking for why a baseline is red.
func (t *MutationTest) planDirNote(ctx context.Context, plan mutationPlan, cmd TaskCommand, step int) string {
	if len(cmd.Steps) == 0 {
		return ""
	}
	for _, r := range plan.reroots {
		if r.dir != cmd.WorkingDir {
			continue
		}
		if step < 0 || step >= len(cmd.Steps) {
			step = 0
		}
		return fmt.Sprintf(" It ran `%s` in %s — the work-tree that contains the mutated file, not the workspace's (%s): "+
			"the stored commands were re-rooted there.", strings.Join(cmd.Steps[step], " "), r.dir, r.from)
	}
	return t.runDirNote(ctx, cmd, step)
}

// gitTree identifies the git work-tree that contains a directory, in git's own
// spelling of every path.
//
// Concurrency: an immutable value once built.
type gitTree struct {
	// top is the work-tree root, as git prints it (symlinks resolved).
	top string
	// prefix is the directory's path relative to top, as git prints it: "" at the
	// root, otherwise slash-separated with a trailing slash.
	prefix string
	// common is the repository's common git directory. Every work-tree of one
	// repository reports the same value; two repositories never do.
	common string
	// linked is true for a work-tree made by `git worktree add` (its git directory
	// is not the common one), false for a repository's main work-tree.
	linked bool
	// super is the work-tree root of the superproject when this work-tree is a
	// submodule checkout, as git prints it; "" otherwise.
	super string
	// gitDir is this work-tree's own git directory (a linked worktree's, not the
	// common one); "" when read from disk rather than asked of git.
	gitDir string
	// key identifies the repository for re-rooting, set by gitProbes.chain: the
	// common git directory, except that a submodule checkout is keyed as its
	// superproject's key plus "modules/<name>", so every checkout of one submodule
	// of one superproject, main or inside a linked worktree, shares a key.
	key string
}

// gitPlace is git's answer for one directory.
type gitPlace int

const (
	// placeTree: the directory is in a git work-tree, described by gitProbe.tree.
	placeTree gitPlace = iota
	// placeNoRepo: git says the directory is in no repository at all.
	placeNoRepo
	// placeUnknown: git could not answer; gitProbe.reason says why.
	placeUnknown
)

// gitProbe is the result of asking git about one directory.
//
// Concurrency: an immutable value once built.
type gitProbe struct {
	place gitPlace
	tree  gitTree
	// reason is git's own words when it could not answer. With approx set, place
	// and tree are diskProbe's reading of the .git link rather than git's answer.
	reason string
	approx bool
}

// gitNotARepository is how git starts the message for a directory in no
// repository, with or without a mount-point ceiling. The probe runs git with
// LC_ALL=C so the words are these whatever the daemon's locale.
const gitNotARepository = "not a git repository (or any "

// probeGitDir asks git which work-tree contains dir, in ONE rev-parse call.
// Errors that are not "no repository" come back as placeUnknown with git's own
// words, never as "no repository": a checkout git refuses to read (dubious
// ownership) is not the same thing as a directory outside every checkout.
func probeGitDir(ctx context.Context, dir string) gitProbe {
	cmd := gitCommand(ctx, gitNoOptionalLocks, "-C", dir, "rev-parse", //nolint:gosec // G204: argv is package literals plus a directory plumb resolved itself, passed as -C's value
		"--show-toplevel", "--show-prefix", "--git-dir", "--git-common-dir", "--show-superproject-working-tree")
	cmd.Env = withEnvVar(cmd.Env, "LC_ALL", "C")
	out, err := cmd.Output()
	if err != nil {
		if ee, ok := errors.AsType[*exec.ExitError](err); ok {
			msg := strings.TrimSpace(string(ee.Stderr))
			if strings.Contains(msg, gitNotARepository) {
				return gitProbe{place: placeNoRepo}
			}
			return gitProbe{place: placeUnknown, reason: gitFirstLine(msg)}
		}
		return gitProbe{place: placeUnknown, reason: err.Error()}
	}
	// Four lines — the second empty at the work-tree root — plus a fifth naming the
	// superproject for a submodule (git prints nothing for that option otherwise):
	// split, do not trim.
	lines := strings.Split(strings.TrimSuffix(string(out), "\n"), "\n")
	if (len(lines) != 4 && len(lines) != 5) || !filepath.IsAbs(lines[0]) || lines[2] == "" || lines[3] == "" ||
		(len(lines) == 5 && !filepath.IsAbs(lines[4])) {
		return gitProbe{place: placeUnknown, reason: fmt.Sprintf("unexpected `git rev-parse` output %q", out)}
	}
	// A relative --git-dir or --git-common-dir is relative to dir with symlinks resolved,
	// so it is joined to git's spelling of that (top plus prefix), not dir as spelled:
	// through an in-repo symlink, or in another case on a case-folding volume, that
	// names another directory. Inside a git directory (prefix "", dir not top) only dir will do.
	physical := filepath.Join(lines[0], filepath.FromSlash(lines[1]))
	if lines[1] == "" && !sameGitPath(physical, paths.Canonical(dir)) {
		physical = paths.Canonical(dir)
	}
	abs := func(p string) string {
		if !filepath.IsAbs(p) {
			p = filepath.Join(physical, p)
		}
		return paths.Canonical(p)
	}
	gitDir, common := abs(lines[2]), abs(lines[3])
	tree := gitTree{top: filepath.Clean(lines[0]), prefix: lines[1], common: common, linked: gitDir != common, gitDir: gitDir}
	if len(lines) == 5 {
		tree.super = filepath.Clean(lines[4])
	}
	return gitProbe{place: placeTree, tree: tree}
}

// gitFirstLine returns s up to its first newline, uncut: git's first line names the
// path it is complaining about, and that is the part worth keeping.
func gitFirstLine(s string) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return s[:i]
	}
	return s
}

// gitProbes memoises probeGitDir for one rerootPlan call, so twenty mutants in one
// package cost one git process, not twenty, and the compile and test commands —
// which normally share a directory — cost one between them.
//
// Concurrency: not safe for concurrent use; one rerootPlan call owns it.
type gitProbes map[string]gitProbe

func (g gitProbes) of(ctx context.Context, dir string) gitProbe {
	if p, ok := g[dir]; ok {
		return p
	}
	p := probeGitDir(ctx, dir)
	if p.place == placeUnknown && ctx.Err() == nil {
		p = diskProbe(dir, p.reason)
	}
	g[dir] = p
	return p
}

// commandDir is the directory a resolved command runs in: its working_dir, else
// the workspace root. runStep, runDirNote and rerootPlan all use it, so the
// directory re-rooting reasons about is the one the command really runs in.
func (t *MutationTest) commandDir(ctx context.Context, cmd TaskCommand) string {
	if cmd.WorkingDir != "" {
		return cmd.WorkingDir
	}
	if t.deps.WorkspaceFn != nil {
		return t.deps.WorkspaceFn(ctx)
	}
	return ""
}

// rerootPlan applies the rule in the file comment to both commands of the plan.
// It returns the plan unchanged when every file is where the commands run.
func (t *MutationTest) rerootPlan(ctx context.Context, plan mutationPlan, targets []mutationTarget) (mutationPlan, error) {
	probes := gitProbes{}
	files := make([]gitProbe, len(targets))
	for i, tgt := range targets {
		files[i] = probes.placement(ctx, filepath.Dir(tgt.path))
	}
	if err := ctx.Err(); err != nil {
		return plan, fmt.Errorf("mutation_test: cancelled while finding the work-tree of each mutated file; nothing was run or mutated: %w", err)
	}
	for _, cmd := range []*TaskCommand{&plan.compile, &plan.test} {
		dir := t.commandDir(ctx, *cmd)
		if dir == "" {
			continue // no directory to reason about; runStep runs it as it always has
		}
		run, fileTrees, lookup := probes.placement(ctx, dir), files, probes.placement
		if shared, own, ok := probes.sharedLevel(ctx, dir, targets); ok {
			run, fileTrees, lookup = shared, own, probes.atLevel(shared.tree.key)
		} else if err := probes.splitLevels(ctx, dir, targets); err != nil {
			return plan, err
		}
		if err := ctx.Err(); err != nil {
			return plan, fmt.Errorf("mutation_test: cancelled while finding the work-tree of the commands' directory; nothing was run or mutated: %w", err)
		}
		dest, err := mutantsTree(targets, fileTrees, dir, run)
		if err != nil {
			return plan, err
		}
		if dest == nil {
			continue
		}
		moved, err := rerootCommand(ctx, lookup, *cmd, dir, run.tree, *dest, targets[0].display)
		if err != nil {
			return plan, err
		}
		*cmd = moved
		plan.reroots = append(plan.reroots, mutationReroot{from: run.tree.top, dir: moved.WorkingDir})
	}
	return plan, nil
}

// mutantsTree returns the work-tree the command running in dir (git's answer: run)
// must be moved to, nil when it stays where it is, or a refusal saying why neither
// is safe. files[i] is git's answer for targets[i]'s directory.
func mutantsTree(targets []mutationTarget, files []gitProbe, dir string, run gitProbe) (*gitTree, error) {
	var dest *gitTree
	destFile := ""
	stays := "" // a file that keeps the command where it is, for the span refusal
	for i, f := range files {
		display := targets[i].display
		move, err := placeFile(f, display, dir, run)
		if err != nil {
			return nil, err
		}
		switch {
		case !move:
			stays = display
		case dest != nil && !sameGitPath(dest.top, f.tree.top):
			return nil, spanError(destFile, dest.top, display, f.tree.top)
		default:
			tree := f.tree
			dest, destFile = &tree, display
		}
		if dest != nil && stays != "" {
			return nil, spanError(destFile, dest.top, stays, "the tree the commands already run in, or none")
		}
	}
	return dest, nil
}

// placeFile applies the rule in the file comment to one mutated file (git's
// answer: f): move is true when the command must be moved to f's work-tree, false
// when the file is fine where the command already runs; an error is a refusal.
func placeFile(f gitProbe, display, dir string, run gitProbe) (move bool, err error) {
	switch {
	case f.place == placeUnknown:
		return false, fmt.Errorf("mutation_test: git could not identify the work-tree of %s (%s), and its .git could not be read either, "+
			"so there is no telling whether the commands in %s would test this copy of the file or another. The run is refused. "+
			"Nothing was run. Fix what git reports (for a checkout owned by another user, `git config --global --add safe.directory <path>`) "+
			"and retry", display, f.reason, dir)
	case f.place == placeNoRepo:
		return false, nil
	case run.place == placeUnknown:
		return false, fmt.Errorf("mutation_test: git could not identify the work-tree of the commands' directory %s (%s), so there is no "+
			"telling whether they would test %s or another copy of it. The run is refused. Nothing was run. Fix what git reports and retry",
			dir, run.reason, display)
	case run.place == placeTree && sameGitPath(f.tree.top, run.tree.top):
		return false, nil
	case run.place == placeTree && sameGitPath(f.tree.key, run.tree.key):
		if f.approx || run.approx {
			return false, fmt.Errorf("mutation_test: %s is in work-tree %s, not the one the commands run in (%s), so they would have to be "+
				"moved there — but git could not confirm either tree (%s), and plumb does not move trusted commands on a guess. "+
				"Nothing was run. Fix what git reports and retry", display, f.tree.top, dir, firstNonEmpty(f.reason, run.reason))
		}
		return true, nil
	case f.tree.linked:
		return false, strandedError(display, f.tree, dir, run)
	default:
		// The main work-tree of another repository: a submodule, a sibling
		// module. Nothing else holds a copy of it, so commands that reach it
		// test it, exactly as before re-rooting existed.
		return false, nil
	}
}

// firstNonEmpty returns the first of its arguments that is not "".
func firstNonEmpty(ss ...string) string {
	for _, s := range ss {
		if s != "" {
			return s
		}
	}
	return ""
}

// sameGitPath reports whether two absolute paths git (or diskProbe) produced name
// the same place. They are compared exactly, except on macOS, whose default volume
// is case-insensitive while one spelling may carry the client's case and the
// other the disk's.
func sameGitPath(a, b string) bool {
	return a == b || (runtime.GOOS == "darwin" && strings.EqualFold(a, b))
}

// spanError refuses mutants that need the commands in two places at once.
func spanError(fileA, treeA, fileB, treeB string) error {
	return fmt.Errorf("mutation_test: the mutants span more than one git work-tree — %s is in %s but %s is in %s. "+
		"The stored commands run in one directory, so at least one of them would be tested against the wrong tree and read SURVIVED "+
		"whatever the tests assert. Nothing was run. Run one mutation_test call per work-tree", fileA, treeA, fileB, treeB)
}

// strandedError refuses a file in a linked worktree the commands cannot be moved
// into, because they do not run in that worktree's repository.
func strandedError(display string, tree gitTree, dir string, run gitProbe) error {
	where := "a directory in no git repository"
	switch run.place {
	case placeTree:
		where = "work-tree " + run.tree.top + ", which belongs to a different repository"
	case placeUnknown:
		where = "a directory git could not identify (" + run.reason + ")"
	case placeNoRepo:
	}
	return fmt.Errorf("mutation_test: %s is in the linked git worktree %s, but the commands run in %s (%s). "+
		"That worktree's files have another copy — its repository's main work-tree — which commands run from there would reach "+
		"instead, reading SURVIVED whatever the tests assert; and plumb moves the commands only between work-trees of the repository "+
		"they run in, never into a repository the workspace's trusted commands were not configured for. Nothing was run. "+
		"Open a session in %s (or point [tasks.<lang>] working_dir inside it)", display, tree.top, dir, where, tree.top)
}

// rerootCommand moves one resolved command from its directory in the from
// work-tree to the same relative directory in dest, refusing when that move is
// not safe. lookup is the view from and dest were taken in, so the destination is
// re-checked in that view. file names a mutated file for the messages.
func rerootCommand(ctx context.Context, lookup func(context.Context, string) gitProbe, cmd TaskCommand, dir string, from, dest gitTree, file string) (TaskCommand, error) {
	moved := filepath.Join(dest.top, filepath.FromSlash(from.prefix))
	rel := strings.TrimSuffix(from.prefix, "/")
	if rel == "" {
		rel = "."
	}
	if info, err := os.Stat(moved); err != nil || !info.IsDir() {
		return cmd, fmt.Errorf("mutation_test: %s is in work-tree %s, but the commands would have run in %s (relative directory %q under %s), "+
			"and that work-tree has no such directory. Running them elsewhere would not test this file. Nothing was run",
			file, dest.top, dir, rel, from.top)
	}
	// The same relative directory must BE that directory of the destination
	// work-tree once every symlink is followed: on another branch a component of it
	// can be a link leading back into the tree being left, or out of the
	// workspace altogether, and a command run there tests whatever it leads to.
	got := lookup(ctx, moved)
	if err := ctx.Err(); err != nil {
		return cmd, fmt.Errorf("mutation_test: cancelled while checking the directory the commands would move to; nothing was run or mutated: %w", err)
	}
	if got.place == placeUnknown || got.approx {
		return cmd, fmt.Errorf("mutation_test: %s is in work-tree %s, but git could not confirm that %s is that work-tree's %q (%s), "+
			"and plumb does not move trusted commands on a guess. Nothing was run. Fix what git reports and retry",
			file, dest.top, moved, rel, got.reason)
	}
	if got.place != placeTree || !sameGitPath(got.tree.top, dest.top) || !sameGitPath(got.tree.prefix, from.prefix) {
		return cmd, fmt.Errorf("mutation_test: %s is in work-tree %s, but the matching directory there, %s, resolves to %s — not "+
			"that work-tree's %q (a symlink on its branch?). Commands run there would test whatever it leads to. Nothing was run",
			file, dest.top, moved, paths.Canonical(moved), rel)
	}
	// The paths agree; the destination must also BE the file's repository. git
	// prints one work-tree root for two repositories when a core.worktree names
	// another repository's worktree, and the paths alone would then agree.
	if !sameGitPath(got.tree.key, dest.key) {
		return cmd, fmt.Errorf("mutation_test: %s is in work-tree %s, but git places the matching directory there, %s, in a different "+
			"repository (%s, not %s) — a core.worktree pointing at another repository's checkout? plumb never moves the commands "+
			"into another repository. Nothing was run", file, dest.top, moved, got.tree.key, dest.key)
	}
	if arg, ok := argNamingTree(cmd, from.top, dest.top); ok {
		return cmd, fmt.Errorf("mutation_test: %s is in work-tree %s, but a stored command argument names a path in the tree it would be moved away from "+
			"(%q, under %s). Moving the working directory would leave that argument pointing at the wrong tree, so the run is refused. "+
			"Use a path relative to the working directory in the command or in test_target", file, dest.top, arg, from.top)
	}
	cmd.WorkingDir = moved
	cmd.Root = rerootedRoot(cmd.Root, from.top, dest.top)
	return cmd, nil
}

// rerootedRoot moves the root a [tasks.<lang>] env's {workspace} expands to along
// with the command, so `GOTMPDIR = "{workspace}/.testcache"` lands in the
// work-tree the tests run in rather than the one they left. A root outside the
// tree being left (a workspace above a submodule the commands run in) is not the
// tree's to move, and stays.
func rerootedRoot(root, fromTop, destTop string) string {
	if rel, ok := paths.WorkspaceRel(fromTop, root); ok {
		return filepath.Join(destTop, filepath.FromSlash(rel))
	}
	return root
}

// argNamingTree finds an argv element holding an absolute path that lies in the
// work-tree being left (fromTop) rather than the one being entered (destTop).
// "Lies in" is asked of the filesystem (pathWithin), and when
// one work-tree is nested inside the other the more specific root decides: from a
// main checkout into its nested worktree, a path in the worktree is fine and any
// other path under the main checkout — a sibling worktree included — is not; the
// other way round, a path in the worktree being left is refused even though the
// main checkout contains it too. Relative arguments move with the directory, which
// is the point, and are never refused.
//
// Absolute paths are looked for in the whole argument, after a flag's `=`, and in
// each element of a list-separator-joined value. A path spelled through a symlink
// is resolved first. Best effort by construction: a path assembled at run time
// (inside a script, or from a relative escape) cannot be seen from the argv.
func argNamingTree(cmd TaskCommand, fromTop, destTop string) (string, bool) {
	from, dest := paths.Canonical(fromTop), paths.Canonical(destTop)
	for _, argv := range cmd.Steps {
		for _, arg := range argv {
			for _, p := range absolutePathsIn(arg) {
				c := paths.Canonical(p)
				inFrom, inDest := pathWithin(from, c), pathWithin(dest, c)
				if inFrom && (!inDest || pathWithin(dest, from)) {
					return arg, true
				}
			}
		}
	}
	return "", false
}

// absolutePathsIn returns every absolute path an argument spells: the argument
// itself, the value after a flag's first "=", and each element of either joined
// by the list separator.
func absolutePathsIn(arg string) []string {
	candidates := []string{arg}
	if _, v, ok := strings.Cut(arg, "="); ok {
		candidates = append(candidates, v)
	}
	var out []string
	for _, c := range candidates {
		for _, p := range filepath.SplitList(c) {
			if filepath.IsAbs(p) {
				out = append(out, p)
			}
		}
	}
	return out
}

// pathWithin reports whether p is root or lies under it, asked of the filesystem:
// p or one of its parents is the same directory as root. A volume that folds case
// or Unicode normalisation (macOS's default) gives one directory several spellings,
// and git prints the one on disk while an argument may carry another; comparing
// spellings, even lowercased, misses an NFC path under an NFD directory. A root
// that cannot be stat'ed falls back to comparing spellings, folding case on macOS.
func pathWithin(root, p string) bool {
	ri, err := os.Stat(root)
	if err != nil {
		if runtime.GOOS == "darwin" {
			root, p = strings.ToLower(root), strings.ToLower(p)
		}
		return withinRoot(root, p)
	}
	for d := filepath.Clean(p); ; {
		if di, err := os.Stat(d); err == nil && os.SameFile(ri, di) {
			return true
		}
		parent := filepath.Dir(d)
		if parent == d {
			return false
		}
		d = parent
	}
}
