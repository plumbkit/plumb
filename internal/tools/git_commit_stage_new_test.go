package tools

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A path-limited commit (`commit -- <files>`) cannot match a file git has never
// seen, so naming a freshly created file used to be refused with a hint to run
// `add` first: two calls to commit one new file, on the commonest agent workflow
// there is. The commit now stages the named new files itself, and says so.

func commitTool() *Git {
	return NewGit(WriteDeps{}, func() GitPolicy { return GitPolicy{AllowWrites: true} })
}

// gitOut runs git in dir for test setup and assertions, returning its output
// without the trailing newline (leading spaces in porcelain status are kept).
func gitOut(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimRight(string(out), "\n")
}

func writeFile(t *testing.T, path, body string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestGit_CommitStagesNamedNewFile(t *testing.T) {
	requireGit(t)
	for _, form := range []string{"relative", "absolute"} {
		t.Run(form, func(t *testing.T) {
			dir := initTestRepo(t)
			writeFile(t, filepath.Join(dir, "new_file.go"), "package x\n")
			named := "new_file.go"
			if form == "absolute" {
				named = filepath.Join(dir, "new_file.go")
			}
			out, err := callGit(t, commitTool(), map[string]any{
				"subcommand": "commit", "message": "add new file", "files": []string{named}, "repo": dir,
			})
			if err != nil {
				t.Fatalf("commit of a new file was refused: %v", err)
			}
			if !strings.Contains(out, "staged 1 new file before committing: new_file.go") {
				t.Errorf("the result must say what was staged; got:\n%s", out)
			}
			if got := gitOut(t, dir, "show", "--name-only", "--format=", "HEAD"); got != "new_file.go" {
				t.Errorf("HEAD should contain exactly new_file.go, got %q", got)
			}
			if got := gitOut(t, dir, "status", "--porcelain"); got != "" {
				t.Errorf("the tree should be clean afterwards, got %q", got)
			}
		})
	}
}

func TestGit_CommitStagesOnlyTheNamedNewFiles(t *testing.T) {
	requireGit(t)
	dir := initTestRepo(t)
	writeFile(t, filepath.Join(dir, "mine.txt"), "mine\n")
	writeFile(t, filepath.Join(dir, "bystander.txt"), "not named\n")
	writeFile(t, filepath.Join(dir, "peer.txt"), "peer's staged work\n")
	gitOut(t, dir, "add", "peer.txt")
	writeFile(t, filepath.Join(dir, "init.txt"), "tracked, modified, not named\n")
	if err := os.MkdirAll(filepath.Join(dir, "pkg"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(dir, "pkg", "inside.txt"), "inside a directory\n")

	out, err := callGit(t, commitTool(), map[string]any{
		"subcommand": "commit", "message": "mine only", "files": []string{"mine.txt"}, "repo": dir,
	})
	if err != nil {
		t.Fatalf("commit: %v", err)
	}
	if !strings.Contains(out, "staged 1 new file before committing: mine.txt") {
		t.Errorf("want the staged note naming only mine.txt; got:\n%s", out)
	}
	if got := gitOut(t, dir, "show", "--name-only", "--format=", "HEAD"); got != "mine.txt" {
		t.Errorf("HEAD must hold only mine.txt, got %q", got)
	}
	status := gitOut(t, dir, "status", "--porcelain")
	for _, want := range []string{"?? bystander.txt", "A  peer.txt", " M init.txt", "?? pkg/"} {
		if !strings.Contains(status, want) {
			t.Errorf("status should still show %q (nothing else may be staged or committed); got:\n%s", want, status)
		}
	}
}

func TestGit_CommitMixedTrackedAndNewNamesOnlyTheNewOnes(t *testing.T) {
	requireGit(t)
	dir := initTestRepo(t)
	writeFile(t, filepath.Join(dir, "init.txt"), "changed\n")
	writeFile(t, filepath.Join(dir, "a.txt"), "a\n")
	writeFile(t, filepath.Join(dir, "b.txt"), "b\n")
	out, err := callGit(t, commitTool(), map[string]any{
		"subcommand": "commit", "message": "mixed", "files": []string{"init.txt", "a.txt", "b.txt"}, "repo": dir,
	})
	if err != nil {
		t.Fatalf("commit: %v", err)
	}
	if !strings.Contains(out, "staged 2 new files before committing: a.txt, b.txt") {
		t.Errorf("want the plural note naming a.txt and b.txt (not the tracked init.txt); got:\n%s", out)
	}
	if got := gitOut(t, dir, "show", "--name-only", "--format=", "HEAD"); got != "a.txt\nb.txt\ninit.txt" {
		t.Errorf("HEAD should hold all three files, got %q", got)
	}
}

func TestGit_CommitOfTrackedFilesSaysNothingAboutStaging(t *testing.T) {
	requireGit(t)
	dir := initTestRepo(t)
	writeFile(t, filepath.Join(dir, "init.txt"), "changed\n")
	out, err := callGit(t, commitTool(), map[string]any{
		"subcommand": "commit", "message": "tracked", "files": []string{"init.txt"}, "repo": dir,
	})
	if err != nil {
		t.Fatalf("commit: %v", err)
	}
	if strings.Contains(out, "before committing") {
		t.Errorf("a commit of tracked paths staged nothing and must not claim to; got:\n%s", out)
	}
}

func TestGit_CommitStillRefusesAPathThatDoesNotExist(t *testing.T) {
	requireGit(t)
	dir := initTestRepo(t)
	writeFile(t, filepath.Join(dir, "real.txt"), "real\n")
	before := gitOut(t, dir, "rev-parse", "HEAD")
	_, err := callGit(t, commitTool(), map[string]any{
		"subcommand": "commit", "message": "typo", "files": []string{"real.txt", "raelly_missing.txt"}, "repo": dir,
	})
	if err == nil {
		t.Fatal("a named path that does not exist must still be refused")
	}
	if !strings.Contains(err.Error(), "raelly_missing.txt") {
		t.Errorf("the refusal should name the missing path; got: %v", err)
	}
	if after := gitOut(t, dir, "rev-parse", "HEAD"); after != before {
		t.Errorf("a refused commit must not move HEAD: %s -> %s", before, after)
	}
	// real.txt was the only existing new file, but the call is refused as a whole:
	// it stays exactly as the caller left it (untracked), not half-staged.
	if got := gitOut(t, dir, "status", "--porcelain"); got != "?? real.txt" {
		t.Errorf("a refused commit must leave real.txt untracked, got %q", got)
	}
}

func TestGit_CommitDoesNotStageAGitIgnoredFile(t *testing.T) {
	requireGit(t)
	dir := initTestRepo(t)
	writeFile(t, filepath.Join(dir, ".gitignore"), "secret.env\n")
	gitOut(t, dir, "add", ".gitignore")
	gitOut(t, dir, "commit", "-m", "ignore")
	writeFile(t, filepath.Join(dir, "secret.env"), "TOKEN=1\n")
	_, err := callGit(t, commitTool(), map[string]any{
		"subcommand": "commit", "message": "ignored", "files": []string{"secret.env"}, "repo": dir,
	})
	if err == nil {
		t.Fatal("committing a git-ignored file by name must still be refused")
	}
	if strings.Contains(err.Error(), "staging the new file") {
		t.Errorf("an ignored file is not a candidate for staging, so git's own refusal must stand; got: %v", err)
	}
	if got := gitOut(t, dir, "diff", "--cached", "--name-only"); got != "" {
		t.Errorf("an ignored file must never be staged, index holds %q", got)
	}
}

func TestGit_CommitDoesNotStageAWholeDirectory(t *testing.T) {
	requireGit(t)
	dir := initTestRepo(t)
	if err := os.MkdirAll(filepath.Join(dir, "pkg"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(dir, "pkg", "one.txt"), "1\n")
	writeFile(t, filepath.Join(dir, "pkg", "two.txt"), "2\n")
	_, err := callGit(t, commitTool(), map[string]any{
		"subcommand": "commit", "message": "dir", "files": []string{"pkg"}, "repo": dir,
	})
	if err == nil {
		t.Fatal("naming an untracked directory is not naming its files: the commit must be refused")
	}
	if got := gitOut(t, dir, "diff", "--cached", "--name-only"); got != "" {
		t.Errorf("a directory must not be staged on the strength of its name, index holds %q", got)
	}
}

// A failed commit leaves the index as the caller had it: the new files were
// staged only to be committed, and left staged a peer's plain commit in the
// same checkout would sweep them in. Three ways to fail after staging: a hook,
// the ref guard, and a sibling path git refuses (a directory).
func TestGit_FailedCommitUnstagesWhatItStagedAndSaysSo(t *testing.T) {
	requireGit(t)
	cases := []struct {
		name  string
		setup func(t *testing.T, dir string) map[string]any
		want  string
	}{
		{"hook", func(t *testing.T, dir string) map[string]any {
			t.Helper()
			hook := filepath.Join(dir, ".git", "hooks", "pre-commit")
			writeFile(t, hook, "#!/bin/sh\necho 'hook says no' >&2\nexit 1\n")
			if err := os.Chmod(hook, 0o755); err != nil {
				t.Fatal(err)
			}
			return map[string]any{"files": []string{"new_file.go"}}
		}, "hook says no"},
		{"autofix hook", func(t *testing.T, dir string) map[string]any {
			t.Helper()
			// A formatter hook rewrites the staged file, then fails: index, file
			// and HEAD then all differ, which plain `rm --cached` refuses.
			hook := filepath.Join(dir, ".git", "hooks", "pre-commit")
			writeFile(t, hook, "#!/bin/sh\necho '// formatted' >> new_file.go\necho 'reformatted' >&2\nexit 1\n")
			if err := os.Chmod(hook, 0o755); err != nil {
				t.Fatal(err)
			}
			return map[string]any{"files": []string{"new_file.go"}}
		}, "reformatted"},
		{"ref guard", func(*testing.T, string) map[string]any {
			return map[string]any{"files": []string{"new_file.go"}, "expected_head": "no-such-revision"}
		}, "no-such-revision"},
		{"unstageable sibling", func(t *testing.T, dir string) map[string]any {
			t.Helper()
			if err := os.MkdirAll(filepath.Join(dir, "pkg"), 0o755); err != nil {
				t.Fatal(err)
			}
			writeFile(t, filepath.Join(dir, "pkg", "one.txt"), "1\n")
			return map[string]any{"files": []string{"new_file.go", "pkg"}}
		}, "new_file.go"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := initTestRepo(t)
			writeFile(t, filepath.Join(dir, "new_file.go"), "package x\n")
			before := gitOut(t, dir, "rev-parse", "HEAD")
			args := tc.setup(t, dir)
			args["subcommand"], args["message"], args["repo"] = "commit", "refused", dir
			_, err := callGit(t, commitTool(), args)
			if err == nil {
				t.Fatal("the commit should have failed")
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("the refusal must keep its cause (missing %q): %v", tc.want, err)
			}
			if after := gitOut(t, dir, "rev-parse", "HEAD"); after != before {
				t.Errorf("a refused commit must not move HEAD")
			}
			if got := gitOut(t, dir, "diff", "--cached", "--name-only"); got != "" {
				t.Errorf("a failed commit must leave nothing staged, index holds %q", got)
			}
			if _, statErr := os.Stat(filepath.Join(dir, "new_file.go")); statErr != nil {
				t.Errorf("unstaging must keep the working-tree file: %v", statErr)
			}
			if strings.HasSuffix(tc.name, "hook") && !strings.Contains(err.Error(), "unstaged again") {
				t.Errorf("the error must say the staged file was unstaged: %v", err)
			}
		})
	}
}

// A name is a name, not a pattern: staging `a[1].txt` as a pathspec would also
// match the unnamed a1.txt beside it, and the commit after it would then sweep it in.
func TestGit_CommitStagesAGlobCharacterNameLiterally(t *testing.T) {
	requireGit(t)
	dir := initTestRepo(t)
	writeFile(t, filepath.Join(dir, "a[1].txt"), "named\n")
	writeFile(t, filepath.Join(dir, "a1.txt"), "bystander\n")
	out, err := callGit(t, commitTool(), map[string]any{
		"subcommand": "commit", "message": "literal", "files": []string{"a[1].txt"}, "repo": dir,
	})
	if err != nil {
		t.Fatalf("commit: %v", err)
	}
	if !strings.Contains(out, "staged 1 new file before committing: a[1].txt") {
		t.Errorf("want the note to name a[1].txt alone; got:\n%s", out)
	}
	if got := gitOut(t, dir, "show", "--name-only", "--format=", "HEAD"); got != "a[1].txt" {
		t.Errorf("HEAD must hold only a[1].txt, got %q", got)
	}
	if got := gitOut(t, dir, "status", "--porcelain"); got != "?? a1.txt" {
		t.Errorf("a1.txt was not named and must stay untracked, got %q", got)
	}
}

// When staging itself fails (here a held index.lock), the commit stops there,
// names the files it was staging, and moves nothing: it must not go on to a
// commit that would then report git's "did not match" for a file it never staged.
func TestGit_CommitStopsWhenStagingTheNewFileFails(t *testing.T) {
	requireGit(t)
	dir := initTestRepo(t)
	writeFile(t, filepath.Join(dir, "new_file.go"), "package x\n")
	writeFile(t, filepath.Join(dir, ".git", "index.lock"), "")
	before := gitOut(t, dir, "rev-parse", "HEAD")
	_, err := callGit(t, commitTool(), map[string]any{
		"subcommand": "commit", "message": "locked", "files": []string{"new_file.go"}, "repo": dir,
	})
	if err == nil || !strings.Contains(err.Error(), "staging the new file(s) new_file.go first failed") {
		t.Fatalf("want the staging failure named, got %v", err)
	}
	if after := gitOut(t, dir, "rev-parse", "HEAD"); after != before {
		t.Errorf("a failed staging must not move HEAD")
	}
}

// A directory holding its own .git is listed by ls-files as `embedded/`; staging
// it would commit a gitlink, and a directory is never staged.
func TestGit_CommitDoesNotStageAnEmbeddedRepository(t *testing.T) {
	requireGit(t)
	dir := initTestRepo(t)
	inner := filepath.Join(dir, "embedded")
	if err := os.MkdirAll(inner, 0o755); err != nil {
		t.Fatal(err)
	}
	gitOut(t, inner, "init", "-q")
	writeFile(t, filepath.Join(inner, "f.txt"), "1\n")
	gitOut(t, inner, "add", "f.txt")
	gitOut(t, inner, "-c", "user.email=t@example.com", "-c", "user.name=t", "commit", "-q", "-m", "inner")
	before := gitOut(t, dir, "rev-parse", "HEAD")
	out, err := callGit(t, commitTool(), map[string]any{
		"subcommand": "commit", "message": "gitlink", "files": []string{"embedded"}, "repo": dir,
	})
	if strings.Contains(out, "staged 1 new file") {
		t.Errorf("an embedded repository was staged: %s", out)
	}
	if after := gitOut(t, dir, "rev-parse", "HEAD"); after != before {
		t.Errorf("HEAD moved: the embedded repository was committed (err %v)", err)
	}
	if got := gitOut(t, dir, "diff", "--cached", "--name-only"); got != "" {
		t.Errorf("index holds %q", got)
	}
}

// When git fails after the commit landed (killed in a slow post-commit hook),
// HEAD has moved: unstaging the files would record them as deleted, so the
// index is left alone and the error says the commit landed.
func TestGit_StagedNewFailureLeavesALandedCommitAlone(t *testing.T) {
	requireGit(t)
	dir := initTestRepo(t)
	before := headRevision(context.Background(), dir)
	writeFile(t, filepath.Join(dir, "new_file.go"), "package x\n")
	gitOut(t, dir, "add", "new_file.go")
	gitOut(t, dir, "-c", "user.email=t@example.com", "-c", "user.name=t", "commit", "-q", "-m", "landed")
	g := commitTool()
	// A cancelled call (the kill) must not stop the check or the cleanup.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err := g.stagedNewFailure(ctx, gitToolArgs{Repo: dir}, gitChildSpec{}, errors.New("signal: killed"), []string{"new_file.go"}, before)
	if err == nil || !strings.Contains(err.Error(), "The commit itself landed (HEAD moved to") {
		t.Fatalf("want the landed note, got %v", err)
	}
	if got := gitOut(t, dir, "status", "--porcelain"); got != "" {
		t.Errorf("the index must be left as the commit made it, status %q", got)
	}
}

// A path HEAD already holds is no sign the commit landed: after `git rm
// --cached k.go` the file is on disk and untracked, so the commit stages it,
// finds nothing to commit and fails. HEAD did not move, so the file is
// unstaged again and the caller's staged deletion survives (review of #768).
func TestGit_StagedNewFailureKeepsAStagedDeletion(t *testing.T) {
	requireGit(t)
	dir := initTestRepo(t)
	writeFile(t, filepath.Join(dir, "k.go"), "package x\n")
	gitOut(t, dir, "add", "k.go")
	gitOut(t, dir, "-c", "user.email=t@example.com", "-c", "user.name=t", "commit", "-q", "-m", "k")
	gitOut(t, dir, "rm", "-q", "--cached", "k.go")
	before := gitOut(t, dir, "rev-parse", "HEAD")
	_, err := callGit(t, commitTool(), map[string]any{
		"subcommand": "commit", "message": "again", "files": []string{"k.go"}, "repo": dir,
	})
	if err == nil {
		t.Fatal("the commit has nothing to commit and must fail")
	}
	if strings.Contains(err.Error(), "landed") {
		t.Errorf("HEAD did not move, yet the error says the commit landed: %v", err)
	}
	if after := gitOut(t, dir, "rev-parse", "HEAD"); after != before {
		t.Errorf("HEAD moved")
	}
	if got := gitOut(t, dir, "status", "--porcelain", "--", "k.go"); !strings.HasPrefix(got, "D ") {
		t.Errorf("the staged deletion is gone: status %q", got)
	}
}

// The cleanup's own git child is bounded by stagedNewCleanupTimeout, not by
// [git] write_timeout: runGit drops the caller's deadline for a write, so the
// bound must travel on the child spec (review of #768: a hung `git rm` ran 20 s
// past a 15 s bound). A shim makes `git rm` hang; the cleanup must give up
// near the bound and say the files could not be unstaged.
func TestGit_StagedNewFailureCleanupIsBounded(t *testing.T) {
	if testing.Short() {
		t.Skip("waits out the 15 s cleanup bound")
	}
	requireGit(t)
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	dir := initTestRepo(t)
	before := headRevision(context.Background(), dir)
	writeFile(t, filepath.Join(dir, "new_file.go"), "package x\n")
	gitOut(t, dir, "add", "new_file.go")

	shim := t.TempDir()
	script := "#!/bin/sh\nfor a in \"$@\"; do [ \"$a\" = rm ] && exec sleep 120; done\nexec " + realGit + " \"$@\"\n"
	if err := os.WriteFile(filepath.Join(shim, "git"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", shim+string(os.PathListSeparator)+os.Getenv("PATH"))

	start := time.Now()
	err = commitTool().stagedNewFailure(context.Background(), gitToolArgs{Repo: dir}, gitChildSpec{WriteTimeout: 10 * time.Minute},
		errors.New("hook refused"), []string{"new_file.go"}, before)
	if took := time.Since(start); took > stagedNewCleanupTimeout+10*time.Second {
		t.Errorf("the cleanup took %v, past its %v bound", took, stagedNewCleanupTimeout)
	}
	if err == nil || !strings.Contains(err.Error(), "could not be unstaged") {
		t.Errorf("want the could-not-unstage note, got %v", err)
	}
}

// A detach_after below the cleanup's bound must not hand back "unstaged"
// while `git rm --cached` is still running: the cleanup waits for it.
func TestGit_StagedNewFailureCleanupWaitsPastDetachAfter(t *testing.T) {
	if testing.Short() {
		t.Skip("waits out a slow git rm")
	}
	requireGit(t)
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	dir := initTestRepo(t)
	before := headRevision(context.Background(), dir)
	writeFile(t, filepath.Join(dir, "new_file.go"), "package x\n")
	gitOut(t, dir, "add", "new_file.go")

	shim := t.TempDir()
	script := "#!/bin/sh\nfor a in \"$@\"; do [ \"$a\" = rm ] && sleep 4; done\nexec " + realGit + " \"$@\"\n"
	if err := os.WriteFile(filepath.Join(shim, "git"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", shim+string(os.PathListSeparator)+os.Getenv("PATH"))

	err = commitTool().stagedNewFailure(context.Background(), gitToolArgs{Repo: dir},
		gitChildSpec{WriteTimeout: 10 * time.Minute, DetachAfter: time.Second},
		errors.New("hook refused"), []string{"new_file.go"}, before)
	if err == nil || !strings.Contains(err.Error(), "unstaged again") {
		t.Fatalf("want the unstaged note, got %v", err)
	}
	if staged := gitOut(t, dir, "diff", "--cached", "--name-only"); strings.Contains(staged, "new_file.go") {
		t.Errorf("the result says unstaged, but the index still holds new_file.go")
	}
}

// Only a HEAD that took the staged files counts as the commit having landed:
// a peer's unrelated commit moves HEAD too.
func TestStagedLandedIn(t *testing.T) {
	requireGit(t)
	dir := initTestRepo(t)
	ctx := context.Background()
	base := headRevision(ctx, dir)
	writeFile(t, filepath.Join(dir, "other.go"), "package x\n")
	gitOut(t, dir, "add", "other.go")
	gitOut(t, dir, "commit", "-q", "-m", "peer")
	peer := headRevision(ctx, dir)
	writeFile(t, filepath.Join(dir, "new_file.go"), "package x\n")
	gitOut(t, dir, "add", "new_file.go")
	gitOut(t, dir, "commit", "-q", "-m", "ours")
	ours := headRevision(ctx, dir)

	staged := []string{"new_file.go"}
	for _, tc := range []struct {
		name, before, after string
		want                bool
	}{
		{"a peer's unrelated commit", base, peer, false},
		{"the commit that added the file", peer, ours, true},
		{"both", base, ours, true},
		{"unborn before, file absent", "", peer, false},
		{"unborn before, file present", "", ours, true},
	} {
		if got := stagedLandedIn(ctx, dir, tc.before, tc.after, staged); got != tc.want {
			t.Errorf("%s: stagedLandedIn = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// A peer's unrelated commit moving HEAD while ours waited is not ours landing:
// the file this call staged is unstaged again.
func TestGit_StagedNewFailureAfterAPeersCommitUnstages(t *testing.T) {
	requireGit(t)
	dir := initTestRepo(t)
	before := headRevision(context.Background(), dir)
	writeFile(t, filepath.Join(dir, "other.go"), "package x\n")
	gitOut(t, dir, "add", "other.go")
	gitOut(t, dir, "commit", "-q", "-m", "peer")
	writeFile(t, filepath.Join(dir, "new_file.go"), "package x\n")
	gitOut(t, dir, "add", "new_file.go")

	err := commitTool().stagedNewFailure(context.Background(), gitToolArgs{Repo: dir}, gitChildSpec{},
		errors.New("hook refused"), []string{"new_file.go"}, before)
	if err == nil || !strings.Contains(err.Error(), "unstaged again") || strings.Contains(err.Error(), "landed") {
		t.Fatalf("want the unstaged note, not landed; got %v", err)
	}
	if staged := gitOut(t, dir, "diff", "--cached", "--name-only"); strings.Contains(staged, "new_file.go") {
		t.Errorf("new_file.go is still staged")
	}
}
