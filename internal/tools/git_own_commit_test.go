package tools

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/plumbkit/plumb/internal/textdiff"
)

// sharedTree is a repository two agents write to, with the history their writes leave.
type sharedTree struct {
	t    *testing.T
	root string
	rows map[string][]RecordedWrite // absolute path → newest first
	seq  int64
	cfg  WriteSettings

	limit []string // files a table's case commits, nil for all
}

func newSharedTree(t *testing.T, files map[string]string) *sharedTree {
	t.Helper()
	root, err := filepath.EvalSymlinks(initGitRepo(t))
	if err != nil {
		t.Fatal(err)
	}
	s := &sharedTree{t: t, root: root, rows: map[string][]RecordedWrite{}}
	for name, content := range files {
		s.native(name, content)
	}
	gitExec(t, root, "add", "-A")
	gitExec(t, root, "commit", "-m", "base", "--allow-empty")
	return s
}

func (s *sharedTree) abs(name string) string { return filepath.Join(s.root, name) }

// native changes the disk behind plumb's back.
func (s *sharedTree) native(name, content string) {
	s.t.Helper()
	if err := errors.Join(os.MkdirAll(filepath.Dir(s.abs(name)), 0o755), os.WriteFile(s.abs(name), []byte(content), 0o644)); err != nil {
		s.t.Fatal(err)
	}
}

func (s *sharedTree) read(name string) version { return readDisk(s.abs(name)).version }

func (s *sharedTree) record(name string, w RecordedWrite) {
	s.seq++
	w.Seq, w.AtUnix = s.seq, time.Now().UnixMilli()
	s.rows[s.abs(name)] = slices.Insert(s.rows[s.abs(name)], 0, w)
}

// write is a plumb write by who.
func (s *sharedTree) write(who, name, content string) {
	s.t.Helper()
	before := s.read(name)
	s.native(name, content)
	after := s.read(name)
	s.record(name, RecordedWrite{
		Who: who, Created: !before.exists, Diff: textdiff.Unified(before.content, after.content),
		Writer: Writer{Name: who, BeforeSHA: before.sha(), AfterSHA: after.sha()},
	})
}

func (s *sharedTree) remove(who, name string) {
	s.t.Helper()
	before := s.read(name)
	if err := os.Remove(s.abs(name)); err != nil {
		s.t.Fatal(err)
	}
	s.record(name, RecordedWrite{
		Who: who, Removed: true, Diff: textdiff.Unified(before.content, ""),
		Writer: Writer{Name: who, BeforeSHA: before.sha()},
	})
}

func (s *sharedTree) move(who, from, to string) {
	s.t.Helper()
	was := s.read(from)
	if err := os.Rename(s.abs(from), s.abs(to)); err != nil {
		s.t.Fatal(err)
	}
	s.record(to, RecordedWrite{Who: who, Created: true, MovedFrom: s.abs(from), Writer: Writer{Name: who, AfterSHA: was.sha()}})
	s.record(from, RecordedWrite{Who: who, Removed: true, Writer: Writer{Name: who, BeforeSHA: was.sha()}})
	s.rows[s.abs(from)][0].Seq = s.rows[s.abs(to)][0].Seq // one row, seen from both paths
}

func (s *sharedTree) copy(who, from, to string) {
	s.t.Helper()
	was, over := s.read(from), s.read(to)
	s.native(to, was.content)
	s.record(to, RecordedWrite{
		Who: who, Created: !over.exists, CopiedFrom: s.abs(from), Diff: textdiff.Unified(over.content, was.content),
		Writer: Writer{Name: who, BeforeSHA: over.sha(), AfterSHA: was.sha()},
	})
}

// age makes everything recorded so far older than the commits that follow.
func (s *sharedTree) age() {
	for _, rows := range s.rows {
		for i := range rows {
			rows[i].AtUnix -= 5000
		}
	}
}

func (s *sharedTree) commit(who string, files ...string) (string, error) {
	s.t.Helper()
	return s.git(who, map[string]any{"subcommand": "commit", "message": "by " + who, "own_changes": true, "files": files}, GitPolicy{AllowWrites: true})
}

func (s *sharedTree) git(who string, args map[string]any, policy GitPolicy) (string, error) {
	s.t.Helper()
	deps := WriteDeps{
		WorkspaceFn: func(context.Context) string { return s.root },
		SettingsFor: func(context.Context) WriteSettings { return s.cfg },
		FileWrites: func(_ context.Context, paths []string) (map[string][]RecordedWrite, error) {
			out := map[string][]RecordedWrite{}
			for _, p := range paths {
				for _, w := range s.rows[p] {
					w.Self = w.Who == who
					out[p] = append(out[p], w)
				}
			}
			return out, nil
		},
	}
	tool := NewGit(deps, func() GitPolicy { return policy }).
		WithSession(func() string { return "s-" + who }, func() string { return who })
	args["repo"] = s.root
	raw, err := json.Marshal(args)
	if err != nil {
		s.t.Fatal(err)
	}
	return tool.Execute(s.t.Context(), raw)
}

func (s *sharedTree) out(args ...string) string {
	s.t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = s.root
	out, err := cmd.CombinedOutput()
	if err != nil {
		s.t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return string(out)
}

func (s *sharedTree) mustCommit(who string, files ...string) string {
	s.t.Helper()
	out, err := s.commit(who, files...)
	if err != nil {
		s.t.Fatalf("%s's commit: %v", who, err)
	}
	return out
}

func (s *sharedTree) wantHead(name, content string) {
	s.t.Helper()
	if got := s.out("show", "HEAD:"+name); got != content {
		s.t.Errorf("HEAD:%s is\n%s\nwant\n%s", name, got, content)
	}
}

const tenLines = "1\n2\n3\n4\n5\n6\n7\n8\n9\n10\n"

// files limits the commit to some of the caller's changes. It must not reach git as a
// pathspec: git would then commit the named files as they are on disk, the peer's part too.
func TestOwnCommit_FilesLimitIt(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct{ files []string }{
		"the shared file": {[]string{"d/both.txt"}},
		"its directory":   {[]string{"d"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := newSharedTree(t, map[string]string{"d/both.txt": tenLines, "d/theirs.txt": "a\n", "mine.txt": "a\n"})
			s.write("peer", "d/both.txt", strings.Replace(tenLines, "9\n", "nine\n", 1))
			s.write("me", "d/both.txt", strings.Replace(strings.Replace(tenLines, "9\n", "nine\n", 1), "2\n", "two\n", 1))
			s.write("peer", "d/theirs.txt", "b\n")
			s.write("me", "mine.txt", "b\n")
			s.mustCommit("me", tc.files...)
			s.wantHead("d/both.txt", strings.Replace(tenLines, "2\n", "two\n", 1))
			if got := s.out("show", "--name-only", "--format=", "HEAD"); got != "d/both.txt\n" {
				t.Errorf("the commit holds\n%s", got)
			}
			if got := s.out("status", "--porcelain"); got != " M d/both.txt\n M d/theirs.txt\n M mine.txt\n" {
				t.Errorf("left behind:\n%s", got)
			}
		})
	}
}

// The whole point: two agents, one checkout, one file in common, and each commit holds
// its author's changes only. Nothing on disk changes and nothing is left staged.
func TestOwnCommit_TwoAgentsShareAFile(t *testing.T) {
	t.Parallel()
	s := newSharedTree(t, map[string]string{"both.txt": tenLines, "mine.txt": "a\n", "theirs.txt": "a\n", "gone.txt": "x\n"})
	s.write("peer", "both.txt", strings.Replace(tenLines, "9\n", "nine\n", 1))
	s.write("me", "both.txt", strings.Replace(strings.Replace(tenLines, "9\n", "nine\n", 1), "2\n", "two\n", 1))
	s.write("me", "mine.txt", "b\n")
	s.write("me", "dir/new.txt", "n\n")
	s.remove("me", "gone.txt")
	s.write("peer", "theirs.txt", "b\n")
	s.write("peer", "theirs-new.txt", "n\n")
	s.native("unknown.txt", "?\n")
	disk := s.read("both.txt")

	out := s.mustCommit("me")
	s.wantHead("both.txt", strings.Replace(tenLines, "2\n", "two\n", 1))
	if got := s.out("show", "--name-status", "--format=", "HEAD"); got != "M\tboth.txt\nA\tdir/new.txt\nD\tgone.txt\nM\tmine.txt\n" {
		t.Errorf("my commit holds\n%s", got)
	}
	if got := s.out("status", "--porcelain"); got != " M both.txt\n M theirs.txt\n?? theirs-new.txt\n?? unknown.txt\n" {
		t.Errorf("left behind:\n%s", got)
	}
	if s.read("both.txt") != disk {
		t.Error("the file on disk changed")
	}
	for _, want := range []string{"both.txt (your part)", "part of both.txt (peer)", "theirs.txt (peer)", "unknown.txt (no recorded writer)"} {
		if !strings.Contains(out, want) {
			t.Errorf("the result does not say %q:\n%s", want, out)
		}
	}

	// HEAD now holds a version of both.txt that never was on disk. The peer's own commit,
	// and mine after further edits, must still be told apart from there.
	s.write("me", "both.txt", strings.Replace(disk.content, "5\n", "five\n", 1))
	s.mustCommit("peer")
	s.wantHead("both.txt", disk.content)
	s.mustCommit("me")
	s.wantHead("both.txt", strings.Replace(disk.content, "5\n", "five\n", 1))
	if got := s.out("status", "--porcelain"); got != "?? unknown.txt\n" {
		t.Errorf("after both committed:\n%s", got)
	}
}

func TestOwnCommit_Refusals(t *testing.T) {
	t.Parallel()
	edit := func(old, repl string) string { return strings.Replace(tenLines, old, repl, 1) }
	for name, tc := range map[string]struct {
		do    func(s *sharedTree)
		files []string
		want  string
	}{
		"nothing of mine": {func(s *sharedTree) { s.write("peer", "f.txt", "x\n") }, nil, "no uncommitted change of yours"},
		"one line by both": {func(s *sharedTree) {
			s.write("peer", "f.txt", edit("5\n", "five\n"))
			s.write("me", "f.txt", edit("5\n", "FIVE\n"))
		}, nil, "around line 5"},
		"a native edit after mine": {func(s *sharedTree) {
			s.write("me", "f.txt", edit("5\n", "five\n"))
			s.native("f.txt", edit("5\n", "FIVE\n"))
		}, nil, "outside plumb"},
		"a native edit before mine": {func(s *sharedTree) {
			s.native("f.txt", edit("1\n", "one\n"))
			s.write("me", "f.txt", strings.Replace(edit("1\n", "one\n"), "9\n", "nine\n", 1))
		}, nil, "does not lead"},
		"a withheld diff in a shared file": {func(s *sharedTree) {
			s.write("peer", "f.txt", edit("1\n", "one\n"))
			s.write("me", "f.txt", strings.Replace(edit("1\n", "one\n"), "9\n", "nine\n", 1))
			s.rows[s.abs("f.txt")][0].Diff = ""
		}, nil, "does not lead"},
		"an unclear writer": {func(s *sharedTree) {
			s.write("?", "f.txt", edit("5\n", "five\n"))
			s.rows[s.abs("f.txt")][0].Unclear = true
			s.write("me", "f.txt", edit("5\n", "FIVE\n"))
		}, nil, "no identity"},
		"the peer's new file": {func(s *sharedTree) {
			s.write("peer", "new.txt", "1\n2\n3\n")
			s.write("me", "new.txt", "1\n2\n3\nmine\n")
		}, nil, "created it"},
		"deleted with the peer's change in it": {func(s *sharedTree) {
			s.write("peer", "f.txt", edit("5\n", "five\n"))
			s.remove("me", "f.txt")
		}, nil, "f.txt"},
		"deleted after the peer took a line out": {func(s *sharedTree) {
			s.write("peer", "f.txt", edit("5\n", ""))
			s.remove("me", "f.txt")
		}, nil, "it was deleted while"},
		"the peer deleted my change": {func(s *sharedTree) {
			s.write("me", "f.txt", edit("5\n", "five\n"))
			s.remove("peer", "f.txt")
		}, nil, "f.txt"},
		"moved with the peer's change in it": {func(s *sharedTree) {
			s.write("peer", "f.txt", edit("5\n", "five\n"))
			s.move("me", "f.txt", "g.txt")
		}, nil, "moved it from f.txt"},
		"the place it was moved from": {func(s *sharedTree) {
			s.write("peer", "f.txt", edit("5\n", "five\n"))
			s.move("me", "f.txt", "g.txt")
		}, []string{"f.txt"}, "you moved or deleted it while it held uncommitted changes by peer"},
		"the place a peer moved it from": {func(s *sharedTree) {
			s.write("me", "f.txt", edit("5\n", "five\n"))
			s.move("peer", "f.txt", "g.txt")
		}, []string{"f.txt"}, "peer moved or deleted it with an uncommitted change of yours"},
		"a file that did not change": {func(s *sharedTree) { s.write("me", "f.txt", "x\n") }, []string{"g.txt"}, "g.txt has no uncommitted change"},
		"a merge in progress": {func(s *sharedTree) {
			s.write("me", "f.txt", "x\n")
			s.native(".git/MERGE_HEAD", s.out("rev-parse", "HEAD"))
		}, nil, "MERGE_HEAD"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := newSharedTree(t, map[string]string{"f.txt": tenLines, "ok.txt": "a\n"})
			head := s.out("rev-parse", "HEAD")
			tc.do(s)
			status := s.out("status", "--porcelain")
			out, err := s.commit("me", tc.files...)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("got %q, %v; want a refusal with %q", out, err, tc.want)
			}
			if s.out("rev-parse", "HEAD") != head || s.out("status", "--porcelain") != status {
				t.Errorf("a refused commit changed the repository:\n%s", s.out("status", "--porcelain"))
			}
			if name == "nothing of mine" || name == "a merge in progress" {
				return
			}
			// The way out the refusal names: a clean file can go on its own.
			s.write("me", "ok.txt", "b\n")
			s.mustCommit("me", "ok.txt")
			if got := s.out("show", "--name-only", "--format=", "HEAD"); got != "ok.txt\n" {
				t.Errorf("the clean file's commit holds %q", got)
			}
		})
	}
}

// An old write of mine, long committed, does not make a peer's or a native change a
// problem of mine.
func TestOwnCommit_OldWritesDoNotCount(t *testing.T) {
	t.Parallel()
	s := newSharedTree(t, map[string]string{"f.txt": tenLines, "a.txt": "a\n"})
	s.write("me", "f.txt", "x\n"+tenLines)
	s.rows[s.abs("f.txt")][0].AtUnix = time.Now().Add(-time.Hour).UnixMilli()
	gitExec(t, s.root, "commit", "-am", "whole")
	s.native("f.txt", "native\n"+tenLines)
	s.write("me", "a.txt", "b\n")
	if out := s.mustCommit("me"); !strings.Contains(out, "f.txt (changed outside plumb)") {
		t.Errorf("got %s", out)
	}
}

func TestOwnCommit_Moves(t *testing.T) {
	t.Parallel()
	s := newSharedTree(t, map[string]string{"a.txt": tenLines})
	s.write("me", "a.txt", "0\n"+tenLines)
	s.move("me", "a.txt", "b.txt")
	s.move("me", "b.txt", "c.txt")
	s.mustCommit("me")
	if got := s.out("show", "--name-status", "--no-renames", "--format=", "HEAD"); got != "D\ta.txt\nA\tc.txt\n" {
		t.Errorf("got %s", got)
	}
}

// A rename or a copy carries lines along. Those another agent had not committed are not
// the caller's for having moved them, whoever wrote to the file afterwards.
func TestOwnCommit_CarriedLines(t *testing.T) {
	t.Parallel()
	peers := strings.Replace(tenLines, "9\n", "nine\n", 1)
	for name, tc := range map[string]struct {
		setup func(s *sharedTree)
		files []string
		want  string // what the refusal says, "" for a commit
		head  map[string]string
	}{
		"moved, then the peer writes": {func(s *sharedTree) {
			s.write("peer", "a.txt", peers)
			s.move("me", "a.txt", "b.txt")
			s.write("peer", "b.txt", peers+"11\n")
		}, []string{"b.txt"}, "you moved it from a.txt", nil},
		"moved over a deleted file, then the peer writes": {func(s *sharedTree) {
			s.write("peer", "a.txt", peers)
			s.remove("me", "old.txt")
			s.move("me", "a.txt", "old.txt")
			s.write("peer", "old.txt", peers+"11\n")
		}, []string{"old.txt"}, "you moved it from a.txt", nil},
		"copied": {func(s *sharedTree) {
			s.write("peer", "a.txt", peers)
			s.copy("me", "a.txt", "b.txt")
		}, nil, "you copied it from a.txt", nil},
		"copied over a file, then the peer writes": {func(s *sharedTree) {
			s.write("peer", "a.txt", peers)
			s.copy("me", "a.txt", "old.txt")
			s.write("peer", "old.txt", peers+"11\n")
		}, nil, "you copied it from a.txt", nil},
		"copied from my copy of it": {func(s *sharedTree) {
			s.write("peer", "a.txt", peers)
			s.copy("me", "a.txt", "b.txt")
			s.copy("me", "b.txt", "c.txt")
		}, []string{"c.txt"}, "you copied it from b.txt", nil},
		"copied after the peer committed": {func(s *sharedTree) {
			s.write("peer", "a.txt", peers)
			s.mustCommit("peer")
			s.write("peer", "a.txt", peers+"11\n")
			s.write("me", "a.txt", peers) // back to what is committed
			s.copy("me", "a.txt", "b.txt")
		}, []string{"b.txt"}, "", map[string]string{"b.txt": peers}},
		"copied before the peer wrote": {func(s *sharedTree) {
			s.copy("me", "a.txt", "b.txt")
			s.write("peer", "a.txt", peers)
		}, nil, "", map[string]string{"b.txt": tenLines, "a.txt": tenLines}},
		"copied from a file plumb knows nothing of": {func(s *sharedTree) {
			s.native("template.txt", "x\n")
			s.copy("me", "template.txt", "b.txt")
		}, nil, "", map[string]string{"b.txt": "x\n"}},
		"moved as it was committed": {func(s *sharedTree) {
			s.move("me", "a.txt", "b.txt")
		}, nil, "", map[string]string{"b.txt": tenLines}},
		"moved as it was committed, then the peer writes": {func(s *sharedTree) {
			s.move("me", "a.txt", "b.txt")
			s.write("peer", "b.txt", tenLines+"11\n")
		}, nil, "", map[string]string{"b.txt": tenLines}},
		"moved, with a native edit between my two": {func(s *sharedTree) {
			s.write("me", "a.txt", peers)
			s.native("a.txt", "one\n"+peers)
			s.write("me", "a.txt", "one\n"+peers+"11\n")
			s.move("me", "a.txt", "b.txt")
		}, []string{"b.txt"}, "you moved it from a.txt", nil},
		"moved, with a native edit before mine": {func(s *sharedTree) {
			s.native("a.txt", "one\n"+tenLines)
			s.write("me", "a.txt", "one\n"+tenLines+"11\n")
			s.move("me", "a.txt", "b.txt")
		}, []string{"b.txt"}, "you moved it from a.txt", nil},
		"moved twice, the peer's lines from the first place": {func(s *sharedTree) {
			s.write("peer", "a.txt", peers)
			s.write("me", "a.txt", "0\n"+peers)
			s.move("me", "a.txt", "b.txt")
			s.move("me", "b.txt", "c.txt")
		}, []string{"c.txt"}, "you moved it from b.txt", nil},
		"moved with my lines, then the peer writes": {func(s *sharedTree) {
			s.write("me", "a.txt", peers)
			s.move("me", "a.txt", "b.txt")
			s.write("peer", "b.txt", peers+"11\n")
		}, nil, "", map[string]string{"b.txt": peers}},
		"moved and committed, then both write on": {func(s *sharedTree) {
			s.write("me", "a.txt", peers)
			s.move("me", "a.txt", "b.txt")
			s.write("peer", "b.txt", peers+"11\n")
			s.write("me", "b.txt", "0\n"+peers+"11\n")
			s.age()
			s.mustCommit("me") // HEAD now holds a version of b.txt that never was on disk
			s.write("me", "b.txt", "00\n"+peers+"11\n")
		}, nil, "", map[string]string{"b.txt": "00\n" + peers}},
		"moved, then an older staged version committed": {func(s *sharedTree) {
			s.write("me", "old.txt", "y\n")
			gitExec(s.t, s.root, "add", "old.txt")
			s.write("peer", "a.txt", peers)
			s.remove("me", "old.txt")
			s.move("me", "a.txt", "old.txt")
			s.age()
			gitExec(s.t, s.root, "commit", "-m", "the index as it was")
			s.write("peer", "old.txt", peers+"11\n")
		}, []string{"old.txt"}, "you moved it from a.txt", nil},
		"copied over a file, and the peer commits its own part of that": {func(s *sharedTree) {
			s.write("peer", "a.txt", peers)
			s.copy("me", "a.txt", "ten.txt")
			s.write("peer", "ten.txt", strings.Replace(peers, "2\n", "two\n", 1))
			s.age()
			s.mustCommit("peer", "ten.txt")
			s.wantHead("ten.txt", strings.Replace(tenLines, "2\n", "two\n", 1))
		}, []string{"ten.txt"}, "you copied it from a.txt", nil},
		"copied after a native edit on top of the peer's": {func(s *sharedTree) {
			s.write("peer", "a.txt", peers)
			s.native("a.txt", "one\n"+peers)
			s.copy("me", "a.txt", "b.txt")
		}, []string{"b.txt"}, "you copied it from a.txt", nil},
		"copied after a native edit on top of a committed version": {func(s *sharedTree) {
			s.write("peer", "a.txt", peers)
			s.mustCommit("peer")
			s.native("a.txt", "one\n"+peers)
			s.copy("me", "a.txt", "b.txt")
		}, []string{"b.txt"}, "", map[string]string{"b.txt": "one\n" + peers}},
		"copied after the peer went back to an older version": {func(s *sharedTree) {
			s.write("peer", "a.txt", peers)
			s.mustCommit("peer")
			s.write("peer", "a.txt", tenLines)
			s.copy("me", "a.txt", "b.txt")
		}, []string{"b.txt"}, "you copied it from a.txt", nil},
		"moved after the peer went back and I wrote on": {func(s *sharedTree) {
			s.write("peer", "a.txt", peers)
			s.mustCommit("peer")
			s.write("peer", "a.txt", tenLines)
			s.write("me", "a.txt", "0\n"+tenLines)
			s.move("me", "a.txt", "b.txt")
		}, []string{"b.txt"}, "you moved it from a.txt", nil},
		"copied after I went back to an older version": {func(s *sharedTree) {
			s.write("peer", "a.txt", peers)
			s.mustCommit("peer")
			s.write("me", "a.txt", tenLines)
			s.copy("me", "a.txt", "b.txt")
		}, []string{"b.txt"}, "", map[string]string{"b.txt": tenLines}},
		"copied from a version the peer committed and then replaced": {func(s *sharedTree) {
			s.write("peer", "a.txt", peers)
			s.mustCommit("peer")
			s.copy("me", "a.txt", "b.txt")
			s.write("peer", "a.txt", peers+"11\n")
			s.mustCommit("peer")
		}, nil, "", map[string]string{"b.txt": peers}},
		"copied, and the peer writes on at the source": {func(s *sharedTree) {
			s.write("peer", "a.txt", peers)
			s.copy("me", "a.txt", "b.txt")
			s.write("peer", "a.txt", peers+"11\n")
		}, []string{"b.txt"}, "you copied it from a.txt", nil},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := newSharedTree(t, map[string]string{"a.txt": tenLines, "old.txt": "x\n", "ten.txt": tenLines})
			tc.setup(s)
			before := s.out("rev-parse", "HEAD") + s.out("status", "--porcelain")
			out, err := s.commit("me", tc.files...)
			if tc.want == "" {
				if err != nil {
					t.Fatalf("refused: %v", err)
				}
				for name, content := range tc.head {
					s.wantHead(name, content)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("want a refusal saying %q, got %v\n%s", tc.want, err, out)
			}
			if after := s.out("rev-parse", "HEAD") + s.out("status", "--porcelain"); after != before {
				t.Errorf("a refusal changed something:\n%s\nwas\n%s", after, before)
			}
		})
	}
}

// The peer's part of a file is committed after my change to it, which that commit does not
// hold; then the file changes outside plumb. It stays, and I am told why it matters to me.
func TestOwnCommit_SaysWhatMayBeMine(t *testing.T) {
	t.Parallel()
	s := newSharedTree(t, map[string]string{"f.txt": tenLines, "g.txt": "a\n"})
	s.write("me", "f.txt", "0\n"+tenLines)
	s.write("peer", "f.txt", "0\n"+tenLines+"11\n")
	s.age()
	s.mustCommit("peer")
	s.native("f.txt", "00\n"+tenLines+"11\n")
	s.write("me", "g.txt", "b\n")
	if out := s.mustCommit("me"); !strings.Contains(out, "f.txt (changed outside plumb; it may hold an earlier change of yours)") {
		t.Errorf("got %s", out)
	}
}

// Two agents of one session are two writers with one name, which is said once.
func TestOwnCommit_NamesOnce(t *testing.T) {
	t.Parallel()
	s := newSharedTree(t, map[string]string{"f.txt": tenLines})
	s.write("me", "f.txt", "0\n"+tenLines)
	s.write("p1", "f.txt", "0\n"+tenLines+"11\n")
	s.write("p2", "f.txt", "0\n"+tenLines+"11\n12\n")
	for i := range s.rows[s.abs("f.txt")] {
		s.rows[s.abs("f.txt")][i].Name = "red-fox"
	}
	if out := s.mustCommit("me"); !strings.Contains(out, "part of f.txt (red-fox)") {
		t.Errorf("got %s", out)
	}
}

// Where the source cannot be looked up, a copy is allowed only from outside the repository.
func TestCarriedOwn_SourceUnknown(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		w    RecordedWrite
		err  error
		want bool
	}{
		{RecordedWrite{CopiedFrom: "/elsewhere/a"}, errOutside, true},
		{RecordedWrite{CopiedFrom: "/repo/a"}, errors.New("the history cannot be read"), false},
		{RecordedWrite{MovedFrom: "/elsewhere/a"}, errOutside, false},
		{RecordedWrite{}, errors.New("not asked"), true},
	} {
		if got := carriedOwn(tc.w, func(string) (ownFile, error) { return ownFile{}, tc.err }, maxOwnMoves); got != tc.want {
			t.Errorf("%+v, %v: %v, want %v", tc.w, tc.err, got, tc.want)
		}
	}
}

// The file went back to an older committed version in between. The record is followed past
// that version when the way from it to HEAD is not on record.
func TestOwnCommit_BackToAnOlderVersion(t *testing.T) {
	t.Parallel()
	s := newSharedTree(t, map[string]string{"f.txt": tenLines})
	s.write("me", "f.txt", tenLines+"foo\n")
	s.mustCommit("me")
	s.write("peer", "f.txt", tenLines)
	s.write("me", "f.txt", "bar\n"+tenLines)
	s.mustCommit("me")
	s.wantHead("f.txt", "bar\n"+tenLines+"foo\n")
}

// A committed file that ends without a line break, and the peer's line below: my line
// would stand on the last committed one. Once the peer has committed, it does not.
func TestOwnCommit_NoFinalNewline(t *testing.T) {
	t.Parallel()
	s := newSharedTree(t, map[string]string{"notes.md": "# Notes\n- one"})
	s.write("peer", "notes.md", "# Notes\n- one\n- peer\n")
	s.write("me", "notes.md", "# Notes\n- one\n- peer\n- mine\n")
	if out, err := s.commit("me"); err == nil || !strings.Contains(err.Error(), "one by peer") {
		t.Fatalf("want a refusal naming peer, got %v\n%s", err, out)
	}
	s.mustCommit("peer")
	s.mustCommit("me")
	s.wantHead("notes.md", "# Notes\n- one\n- peer\n- mine\n")
}

// What was staged before the commit: my own file as it stood, a shared file with the
// peer's lines in it, and a file of the peer's.
func TestOwnCommit_StagedState(t *testing.T) {
	t.Parallel()
	s := newSharedTree(t, map[string]string{"mine.txt": "a\n", "both.txt": tenLines, "older.txt": tenLines, "theirs.txt": "a\n"})
	s.write("me", "mine.txt", "b\n")
	s.write("me", "both.txt", "0\n"+tenLines)
	s.write("peer", "both.txt", "0\n"+tenLines+"11\n")
	s.write("me", "older.txt", "0\n"+tenLines)
	s.write("peer", "theirs.txt", "b\n")
	gitExec(t, s.root, "add", "-A")
	s.write("me", "mine.txt", "c\n")
	s.write("peer", "older.txt", "0\n"+tenLines+"11\n")
	s.mustCommit("me")
	s.wantHead("mine.txt", "c\n")
	s.wantHead("both.txt", "0\n"+tenLines)
	s.wantHead("older.txt", "0\n"+tenLines)
	if got := s.out("status", "--porcelain"); got != "M  both.txt\n M older.txt\nM  theirs.txt\n" {
		t.Errorf("the peer's staged changes must stay as they were:\n%s", got)
	}
}

func (s *sharedTree) hook(name, script string) {
	s.t.Helper()
	if err := os.WriteFile(filepath.Join(s.root, ".git/hooks", name), []byte("#!/bin/sh\n"+script+"\n"), 0o755); err != nil { //nolint:gosec // G306: a git hook must be executable
		s.t.Fatal(err)
	}
}

func TestOwnCommit_Hooks(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		hook, script string
		landed       bool
		want         string
	}{
		"sees the commit, not the peer's part": {"pre-commit", "git diff --cached --name-only > seen; git show :both.txt | grep -c 11 >> seen; true", true, "your part"},
		"fails":                                {"pre-commit", "echo no way; exit 1", false, "no way"},
		"stages the whole file":                {"pre-commit", "git add both.txt", false, "taken back"},
		"fails after the commit landed":        {"post-commit", "kill -9 $PPID", true, "landed"},
		"rewrites the message only":            {"commit-msg", "echo extra >> $1", true, "your part"},
		"stages it and fails afterwards":       {"post-commit", "git add both.txt", true, "your part"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			for _, detach := range []bool{false, true} {
				s := newSharedTree(t, map[string]string{"both.txt": tenLines})
				s.write("me", "both.txt", "0\n"+tenLines)
				s.write("peer", "both.txt", "0\n"+tenLines+"11\n")
				head := s.out("rev-parse", "HEAD")
				script, policy := tc.script, GitPolicy{AllowWrites: true}
				if detach {
					script, policy.DetachAfter = "sleep 0.4; "+script, 200*time.Millisecond
				}
				s.hook(tc.hook, script)
				out, err := s.git("me", map[string]any{"subcommand": "commit", "message": "m", "own_changes": true}, policy)
				if detach {
					if err != nil || !strings.Contains(out, "background") {
						t.Fatalf("the commit must be left running, got %q, %v", out, err)
					}
					if err := waitGitBackground(t.Context(), s.root); err != nil {
						t.Fatal(err)
					}
					out, err = s.git("me", map[string]any{"subcommand": "status", "args": []string{"--porcelain"}}, policy)
				}
				said := out
				if err != nil {
					said += err.Error()
				}
				if !strings.Contains(said, tc.want) {
					t.Errorf("detached=%v: the result does not say %q:\n%s", detach, tc.want, said)
				}
				if (s.out("rev-parse", "HEAD") != head) != tc.landed {
					t.Errorf("detached=%v: landed is not %v", detach, tc.landed)
				}
				if tc.landed {
					s.wantHead("both.txt", "0\n"+tenLines)
				}
				if tc.hook == "pre-commit" && tc.landed {
					if got := s.read("seen").content; got != "both.txt\n0\n" {
						t.Errorf("the hook saw %q", got)
					}
					continue
				}
				if tc.script != "git add both.txt" || !tc.landed {
					if got := s.out("status", "--porcelain"); got != " M both.txt\n" {
						t.Errorf("detached=%v: afterwards:\n%s", detach, got)
					}
				}
			}
		})
	}
}

// If plumb dies between staging and committing, what stays staged is the caller's own
// change; the committed content must never be staged over by what came before it.
func TestOwnCommit_StagesBeforeItCommits(t *testing.T) {
	t.Parallel()
	s := newSharedTree(t, map[string]string{"both.txt": tenLines})
	s.write("me", "both.txt", "0\n"+tenLines)
	s.write("peer", "both.txt", "0\n"+tenLines+"11\n")
	s.hook("pre-commit", "env -u GIT_INDEX_FILE git show :both.txt > seen")
	s.mustCommit("me")
	if got := s.read("seen").content; got != "0\n"+tenLines {
		t.Errorf("while the commit runs the shared index holds\n%s", got)
	}
}

func TestOwnCommit_KeepsModesAndFilters(t *testing.T) {
	t.Parallel()
	s := newSharedTree(t, map[string]string{".gitattributes": "*.crlf text eol=crlf\n", "run.sh": tenLines})
	gitExec(t, s.root, "update-index", "--chmod=+x", "run.sh")
	if err := os.Chmod(s.abs("run.sh"), 0o755); err != nil { //nolint:gosec // G302: the test is about the executable bit
		t.Fatal(err)
	}
	s.native("w.crlf", strings.ReplaceAll(tenLines, "\n", "\r\n"))
	gitExec(t, s.root, "add", "-A")
	gitExec(t, s.root, "commit", "-m", "modes")
	for _, f := range []string{"run.sh", "w.crlf"} {
		was := s.read(f).content
		s.write("me", f, "0"+was)
		s.write("peer", f, "0"+was+"11\n")
	}
	s.mustCommit("me")
	s.wantHead("run.sh", "0"+tenLines)
	s.wantHead("w.crlf", "0"+tenLines)
	if got := s.out("ls-tree", "HEAD", "run.sh"); !strings.HasPrefix(got, "100755") {
		t.Errorf("the mode was lost: %s", got)
	}
}

// Whether a peer's commit in between stops mine depends on what it did to the branch.
func TestOwnCommit_AfterAPeersCommit(t *testing.T) {
	t.Parallel()
	s := newSharedTree(t, map[string]string{"a.txt": "a\n", "b.txt": "b\n"})
	see := func(who string) {
		t.Helper()
		if _, err := s.git(who, map[string]any{"subcommand": "status"}, GitPolicy{AllowWrites: true}); err != nil {
			t.Fatal(err)
		}
	}
	see("me")
	s.write("peer", "b.txt", "B\n")
	s.mustCommit("peer")
	s.write("me", "a.txt", "A\n")
	s.mustCommit("me")

	see("peer")
	see("me")
	if _, err := s.git("peer", map[string]any{"subcommand": "switch", "args": []string{"-c", "elsewhere"}}, GitPolicy{AllowWrites: true}); err != nil {
		t.Fatal(err)
	}
	s.write("me", "a.txt", "AA\n")
	if _, err := s.commit("me"); err == nil || !strings.Contains(err.Error(), "moved since") {
		t.Errorf("a commit onto the peer's other branch must be refused, got %v", err)
	}
}

func TestOwnCommit_CompilesTheCommitAlone(t *testing.T) {
	t.Parallel()
	base := map[string]string{"go.mod": "module m\n\ngo 1.24\n", "a.go": "package m\n\nfunc A() {}\n", "b.go": "package m\n\nfunc B() {}\n"}
	for name, tc := range map[string]struct {
		do     func(s *sharedTree)
		refuse string
	}{
		"mine stands alone": {func(s *sharedTree) {
			s.write("me", "a.go", "package m\n\nfunc A() { B() }\n")
			s.write("peer", "b.go", "package m\n\nfunc B() { C() }\n\nfunc C() {}\n")
		}, ""},
		"mine needs the peer's new file": {func(s *sharedTree) {
			s.write("peer", "c.go", "package m\n\nfunc C() {}\n")
			s.write("me", "a.go", "package m\n\nfunc A() { C() }\n")
		}, "undefined: C"},
		"mine needs my own new file, not named": {func(s *sharedTree) {
			s.write("me", "c.go", "package m\n\nfunc C() {}\n")
			s.write("me", "a.go", "package m\n\nfunc A() { C() }\n")
			s.limit = []string{"a.go"}
		}, "If it is yours, in a file you did not name, name that file too"},
		"mine breaks the committed form of the peer's file": {func(s *sharedTree) {
			s.write("peer", "b.go", "package m\n\nfunc B() { A(1) }\n")
			s.write("me", "a.go", "package m\n\nfunc A(int) {}\n\nfunc a() { B() }\n")
			s.out("rev-parse", "HEAD")
			s.write("peer", "a_test.go", "package m\n\nvar _ = B\n")
		}, ""},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := newSharedTree(t, base)
			s.cfg.CompileGate = true
			tc.do(s)
			out, err := s.commit("me", s.limit...)
			switch {
			case tc.refuse == "" && (err != nil || !strings.Contains(out, "commit alone: pass")):
				t.Errorf("got %q, %v", out, err)
			case tc.refuse != "" && (err == nil || !strings.Contains(err.Error(), tc.refuse)):
				t.Errorf("got %q, %v; want %q", out, err, tc.refuse)
			}
			if tc.refuse != "" { // with the setting off nothing asks the compiler
				s.cfg.CompileGate = false
				s.mustCommit("me")
			}
		})
	}
}

func TestOwnCommit_Arguments(t *testing.T) {
	t.Parallel()
	s := newSharedTree(t, map[string]string{"a.txt": "a\n"})
	s.write("me", "a.txt", "b\n")
	for _, args := range []map[string]any{
		{"subcommand": "add", "files": []string{"a.txt"}, "own_changes": true},
		{"subcommand": "commit", "message": "m", "amend": true, "own_changes": true},
		{"subcommand": "commit", "own_changes": true},
	} {
		if out, err := s.git("me", args, GitPolicy{AllowWrites: true}); err == nil {
			t.Errorf("%v: got %q, want a refusal", args, out)
		}
	}
	if s.out("status", "--porcelain") != " M a.txt\n" {
		t.Error("a refused call staged something")
	}
	raw, _ := json.Marshal(map[string]any{"subcommand": "commit", "message": "m", "own_changes": true, "repo": s.root})
	if _, err := NewGit(WriteDeps{}, func() GitPolicy { return GitPolicy{AllowWrites: true} }).Execute(t.Context(), raw); err == nil || !strings.Contains(err.Error(), "write history") {
		t.Errorf("without a history: %v", err)
	}
}
