package tools

// Tests of how the audit reads history: which commits count, what git lists for
// a commit, and which repository git is asked about.

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/plumbkit/plumb/internal/memory"
)

func TestMemoryAudit_ACommitAtTheBaselineInstantIsNotAChangeAfterIt(t *testing.T) {
	f := changedRepo(t) // app.go changed at 2026-03-01T12:00:00Z and 2026-03-05T12:00:00Z
	body := "`src/app.go` holds the app."
	f.datedMemory("at-last", "2026-03-05T12:00:00Z", "", body)
	f.datedMemory("one-second-before-last", "2026-03-05T11:59:59Z", "", body)
	f.datedMemory("at-first", "2026-03-01T12:00:00Z", "", body)
	rep := f.auditWith(f.atNow())

	// The memory written in the very second of a commit describes that commit, so
	// the commit is not news to it.
	if e := entryOf(t, rep, "at-last"); e.Verdict != memory.VerdictOK {
		t.Errorf("a commit at exactly the baseline is not after it: %s (%s)", e.Verdict, e.Reason)
	}
	// Controls on either side of the instant: one second earlier, that commit is news.
	e := entryOf(t, rep, "one-second-before-last")
	if a := anchorOf(t, e, memory.AnchorFile, "src/app.go"); e.Verdict != memory.VerdictSuspect || a.Commits != 1 {
		t.Errorf("a commit one second after the baseline is a change: %s, %d commit(s)", e.Verdict, a.Commits)
	}
	e = entryOf(t, rep, "at-first")
	if a := anchorOf(t, e, memory.AnchorFile, "src/app.go"); e.Verdict != memory.VerdictSuspect || a.Commits != 1 {
		t.Errorf("the first commit is at the baseline and not counted, the second is: %s, %d commit(s)", e.Verdict, a.Commits)
	}
}

func TestMemoryAudit_AFileMovedOutOfADirectoryChangesTheDirectory(t *testing.T) {
	f := newGitFixture(t)
	f.write("old/x.go", "package old\n\nfunc X() int { return 1 }\n")
	f.write("old/y.go", "package old\n\nfunc Y() int { return 2 }\n")
	f.write("keep/z.go", "package keep\n\nfunc Z() int { return 3 }\n")
	f.commit("2026-01-10T12:00:00Z", "add")
	if err := os.MkdirAll(filepath.Join(f.root, "new"), 0o755); err != nil {
		t.Fatal(err)
	}
	f.gitAt(f.root, "2026-03-01T12:00:00Z", "mv", "old/x.go", "new/x.go")
	f.gitAt(f.root, "2026-03-01T12:00:00Z", "commit", "-q", "-m", "move x out of old")
	f.datedMemory("moved", "2026-02-01T00:00:00Z", "", "`old/` and `old/y.go` and `keep/`")
	rep := f.auditWith(f.atNow())

	e := entryOf(t, rep, "moved")
	// With rename detection git lists only the destination, and old/ never hears
	// that something left it; --no-renames lists the removal as well.
	if a := anchorOf(t, e, memory.AnchorDir, "old"); a.State != memory.StateChanged || a.Commits != 1 {
		t.Errorf("a file moved out of old/ is a change to old/: %+v", a)
	}
	// Controls: the file that stayed and the directory nothing left are unchanged.
	if a := anchorOf(t, e, memory.AnchorFile, "old/y.go"); a.State != memory.StateUnchanged {
		t.Errorf("old/y.go did not move: %+v", a)
	}
	if a := anchorOf(t, e, memory.AnchorDir, "keep"); a.State != memory.StateUnchanged {
		t.Errorf("keep/ did not change: %+v", a)
	}
}

func TestMemoryAudit_APathThatClimbsOutOfTheWorkspaceIsNeverLookedAt(t *testing.T) {
	f := changedRepo(t)
	outside := filepath.Join(filepath.Dir(f.root), "outside.go")
	if err := os.WriteFile(outside, []byte("package outside\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	f.datedMemory("climbs", "2026-04-01T00:00:00Z", "", "see `../outside.go` and `src/../../outside.go`")
	f.datedMemory("stays", "2026-04-01T00:00:00Z", "", "see `src/app.go`")
	rep := f.auditWith(f.atNow())

	e := entryOf(t, rep, "climbs")
	if len(e.Anchors) != 0 || e.Verdict != memory.VerdictUndetermined || e.Reason != "no anchors found in the text" {
		t.Errorf("a path with a .. segment is not an anchor, even when the file exists: %+v", e)
	}
	// Control: the same sentence naming a path inside the workspace has an anchor.
	if c := entryOf(t, rep, "stays"); len(c.Anchors) != 1 || c.Verdict != memory.VerdictOK {
		t.Errorf("control: a path inside the workspace is an anchor: %+v", c)
	}
}

// otherRepoEnv points git's environment at repository b, as a process started
// from one of its hooks would have it.
func otherRepoEnv(t *testing.T, b *auditFixture) {
	t.Helper()
	t.Setenv("GIT_DIR", filepath.Join(b.root, ".git"))
	t.Setenv("GIT_WORK_TREE", b.root)
	t.Setenv("GIT_INDEX_FILE", filepath.Join(b.root, ".git", "index"))
	t.Setenv("GIT_OBJECT_DIRECTORY", filepath.Join(b.root, ".git", "objects"))
}

func TestMemoryAudit_InheritedGitDirDoesNotRedirectTheRead(t *testing.T) {
	a := changedRepo(t)
	a.datedMemory("stale", "2026-02-01T00:00:00Z", "", "`src/app.go` holds the app.")
	a.datedMemory("fresh", "2026-04-01T00:00:00Z", "", "`src/app.go` holds the app.")
	b := newGitFixture(t)
	b.write("unrelated/file.go", "package unrelated\n")
	b.commit("2026-01-10T12:00:00Z", "add")

	want := a.auditWith(a.atNow())
	if entryOf(t, want, "stale").Verdict != memory.VerdictSuspect || entryOf(t, want, "fresh").Verdict != memory.VerdictOK {
		t.Fatalf("setup: the clean run must find one suspect and one ok: %+v", want.Counts)
	}

	otherRepoEnv(t, b)
	// Control, proving the redirect is real here: plain git in a, with this
	// environment, lists b's files.
	cmd := exec.Command("git", "-C", a.root, "ls-files")
	cmd.Env = os.Environ()
	out, err := cmd.Output()
	if err != nil || !strings.Contains(string(out), "unrelated/file.go") || strings.Contains(string(out), "src/app.go") {
		t.Fatalf("control: with GIT_DIR set, git -C reads the other repository (out %q, err %v)", out, err)
	}

	got := a.auditWith(a.atNow())
	if got.Git != "ok" {
		t.Errorf("git = %q: the audit read the wrong repository", got.Git)
	}
	for _, name := range []string{"stale", "fresh"} {
		if g, w := entryOf(t, got, name), entryOf(t, want, name); g.Verdict != w.Verdict || g.Reason != w.Reason {
			t.Errorf("%s: with GIT_DIR pointing elsewhere got %s (%s), want %s (%s)", name, g.Verdict, g.Reason, w.Verdict, w.Reason)
		}
	}
}

func TestWithoutGitRepoSelection(t *testing.T) {
	env := []string{
		"PATH=/usr/bin", "HOME=/h",
		"GIT_DIR=/x/.git", "GIT_WORK_TREE=/x", "GIT_INDEX_FILE=/x/.git/index", "GIT_OBJECT_DIRECTORY=/x/o",
		"GIT_ALTERNATE_OBJECT_DIRECTORIES=/y", "GIT_COMMON_DIR=/x/.git", "GIT_NAMESPACE=ns", "GIT_PREFIX=sub/",
		"GIT_QUARANTINE_PATH=/q", "GIT_NO_REPLACE_OBJECTS=1", "GIT_REPLACE_REF_BASE=refs/r/", "GIT_GRAFT_FILE=/g", "GIT_SHALLOW_FILE=/s",
		// kept: configuration, identity, git's own helpers, and the ceiling, which can only narrow where git looks
		"GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_COUNT=1", "GIT_AUTHOR_NAME=a", "GIT_EXEC_PATH=/e", "GIT_CEILING_DIRECTORIES=/c",
		"GIT_DIRECTORY_NOT_A_THING=1", "NOT_GIT_DIR=1",
	}
	before := slices.Clone(env)
	got := withoutGitRepoSelection(env)
	want := []string{
		"PATH=/usr/bin", "HOME=/h",
		"GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_COUNT=1", "GIT_AUTHOR_NAME=a", "GIT_EXEC_PATH=/e", "GIT_CEILING_DIRECTORIES=/c",
		"GIT_DIRECTORY_NOT_A_THING=1", "NOT_GIT_DIR=1",
	}
	if !slices.Equal(got, want) {
		t.Errorf("withoutGitRepoSelection\n got  %v\n want %v", got, want)
	}
	if !slices.Equal(env, before) {
		t.Errorf("the input must not be modified: %v", env)
	}
}
