package tools

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"github.com/plumbkit/plumb/internal/coord"
	"github.com/plumbkit/plumb/internal/textdiff"
)

// git_own_plan.go decides, for one changed file, what of it the calling agent may commit
// when several agents share a working tree (git commit with own_changes).
//
// The evidence is the write history: every plumb write records its writer, the content's
// hash before and after, and the diff. Following those hashes from the file on disk back
// to a committed version accounts for the whole difference, or shows that something else
// had a part in it. Only what is accounted for is committed. A file that holds a change
// of the caller's which cannot be told apart is a refusal, never a best effort: the
// caller would believe its work committed, or commit somebody else's.

// RecordedWrite is one row of a file's write history.
type RecordedWrite struct {
	Writer
	// Who identifies the writing agent; a name does not, since two may share one.
	Who string
	// Created and Removed report that the file did not exist before, or after. A rename
	// or copy creates its destination, and a rename removes its source.
	Created, Removed bool
	// MovedFrom and CopiedFrom are the absolute path a rename or a copy took this
	// content from.
	MovedFrom, CopiedFrom string
	// Diff is the change as history kept it, "" when the content was withheld.
	Diff string
	// Unclear marks a write that carries no agent's identity although the caller has
	// one: made on the caller's connection, by the caller or by an agent beside it.
	Unclear bool
}

// FileWritesFn returns the recorded writes to each absolute path, newest first, renames
// away from it included. The error says why the history cannot vouch for an answer: it is
// off, cannot be read, or a write is still on its way to it. It may block on I/O.
type FileWritesFn func(ctx context.Context, paths []string) (map[string][]RecordedWrite, error)

const (
	ownKey     = "\x00me"      // the caller among a trace's writers; no session is named so
	unclearKey = "\x00unclear" // see RecordedWrite.Unclear
)

func (w RecordedWrite) key() string {
	switch {
	case w.Self:
		return ownKey
	case w.Unclear:
		return unclearKey
	}
	return w.Who
}

func (w RecordedWrite) label() string {
	if w.Unclear {
		return "an agent on your connection with no identity"
	}
	return peerName(w.Writer)
}

// version is a file's content at one moment.
type version struct {
	exists  bool
	content string
}

func (v version) sha() string {
	if !v.exists {
		return ""
	}
	sum := sha256.Sum256([]byte(v.content))
	return hex.EncodeToString(sum[:])
}

// left and made report whether v is the file as w left it, or as w found it.
func (w RecordedWrite) left(v version, sha string) bool {
	return w.Removed != v.exists && (w.Removed || w.AfterSHA == sha)
}

func (w RecordedWrite) found(v version, sha string) bool {
	return w.Created != v.exists && (w.Created || w.BeforeSHA == sha)
}

// ownFile is a changed file and what is known of it.
type ownFile struct {
	rel    string // from the repository's root, with slashes
	disk   version
	head   version
	writes []RecordedWrite
	// committed asks git for the hashes of the versions earlier commits hold, and for
	// when the last commit touched the path, in Unix seconds. Few files need either.
	committed  func() []string
	lastCommit func() int64
}

// verdict is what becomes of one changed file. Neither take nor refuse means that the
// file stays uncommitted, for the reason in others.
type verdict struct {
	take    bool
	commit  version // what to commit when take is set
	others  string  // whose changes stay behind, "" when none do
	problem string  // why the caller's part cannot be told apart
}

var (
	errNotAccounted = errors.New("not accounted for")
	errOutside      = errors.New("outside the repository")
)

func (f ownFile) judge(source sourceFn) verdict {
	if len(f.writes) == 0 {
		return verdict{others: "no recorded writer"}
	}
	if !f.writes[0].left(f.disk, f.disk.sha()) {
		if f.wroteSinceCommit() {
			return verdict{problem: "it changed outside plumb's write tools after the last recorded write (a formatter, a shell command or a native edit)"}
		}
		return verdict{others: "changed outside plumb" + f.maybeOwn()}
	}
	steps, reached := f.sinceCommit()
	if reached && len(steps) > 0 {
		if v, ok := f.whole(steps, source); ok {
			return v
		}
	}
	return f.divide(source)
}

// wroteSinceCommit reports whether the caller wrote the file after it was last committed,
// so that a broken record may hide an uncommitted change of the caller's.
func (f ownFile) wroteSinceCommit() bool {
	since := f.lastCommit()
	return slices.ContainsFunc(f.writes, func(w RecordedWrite) bool {
		return (w.Self || w.Unclear) && w.AtUnix/1000 >= since
	})
}

// maybeOwn is a remark on a file that is left although the caller wrote to it before the
// last commit: that commit may have been another agent's part only.
func (f ownFile) maybeOwn() string {
	i := slices.IndexFunc(f.writes, func(w RecordedWrite) bool { return w.Self })
	if i >= 0 && !slices.Contains(append(f.committed(), f.head.sha()), f.writes[i].AfterSHA) {
		return "; it may hold an earlier change of yours"
	}
	return ""
}

// sinceCommit are the writes between the committed version and the disk, newest first.
// reached is false when the record does not lead back to it.
func (f ownFile) sinceCommit() (steps []RecordedWrite, reached bool) {
	sha := f.head.sha()
	for i, w := range f.writes {
		if i > 0 && !continues(f.writes[i-1], w) {
			return f.writes[:i], false
		}
		if w.found(f.head, sha) {
			return f.writes[:i+1], true
		}
	}
	return f.writes, false
}

func continues(newer, older RecordedWrite) bool {
	return newer.Created == older.Removed && (newer.Created || (newer.BeforeSHA != "" && newer.BeforeSHA == older.AfterSHA))
}

// whole answers for a file whose every uncommitted write has one side: all of them the
// caller's, or none. It needs no diff, so it holds for binary and withheld content too.
func (f ownFile) whole(steps []RecordedWrite, source sourceFn) (verdict, bool) {
	own := 0
	for _, w := range steps {
		if w.Self {
			own++
		}
	}
	switch {
	case own == 0:
		return verdict{others: labels(steps)}, true
	case own < len(steps):
		return verdict{}, false
	}
	if p := carriedProblem(steps, source); p != "" {
		return verdict{problem: p}, true
	}
	return verdict{take: true, commit: f.disk}, true
}

// sourceFn returns what is known of a file that content was moved or copied from.
type sourceFn func(path string) (ownFile, error)

// carriedProblem says what is wrong with the first of the caller's steps that brought
// somebody else's uncommitted lines along from another file, or "".
func carriedProblem(steps []RecordedWrite, source sourceFn) string {
	for _, w := range steps {
		if w.Self && !carriedOwn(w, source, maxOwnMoves) {
			how, from := "moved", w.MovedFrom
			if from == "" {
				how, from = "copied", w.CopiedFrom
			}
			return "you " + how + " it from " + filepath.Base(from) + ", which held uncommitted changes that are not on record as yours"
		}
	}
	return ""
}

// maxOwnMoves bounds how many renames and copies in a row are followed back.
const maxOwnMoves = 8

// carriedOwn reports whether the content w moved or copied, if it did, held nobody else's
// uncommitted change.
//
// The two differ when the source's record does not account for its content. A rename takes
// the file away from whoever that was, so it is refused. A copy leaves the original where
// it was, and copying a file plumb never wrote is ordinary: only a write that is on record
// as another agent's counts against it.
func carriedOwn(w RecordedWrite, source sourceFn, left int) bool {
	from, moved := w.MovedFrom, w.MovedFrom != ""
	if !moved {
		from = w.CopiedFrom
	}
	if from == "" {
		return true
	}
	if left == 0 {
		return false
	}
	src, err := source(from)
	if err != nil {
		return !moved && errors.Is(err, errOutside)
	}
	versions := src.committed() // newest first
	if src.head.exists {
		versions = append([]string{src.head.sha()}, versions...)
	}
	// What was written there before, back to a version some commit holds.
	earlier := slices.DeleteFunc(slices.Clone(src.writes), func(o RecordedWrite) bool { return o.Seq >= w.Seq })
	if isCommitted(w.AfterSHA, earlier, versions) {
		return true
	}
	if moved && (len(earlier) == 0 || earlier[0].AfterSHA != w.AfterSHA) {
		return false
	}
	return allOwn(earlier, versions, moved, func(o RecordedWrite) bool { return o.Self && carriedOwn(o, source, left-1) })
}

// isCommitted reports whether the content sha is one of versions, the committed ones, newest
// first, and not there because a write went back to it from a newer one: going back is an
// uncommitted change like any other. writes are those that led to it, newest first.
func isCommitted(sha string, writes []RecordedWrite, versions []string) bool {
	at := slices.Index(versions, sha)
	return at >= 0 && !slices.ContainsFunc(writes, func(o RecordedWrite) bool {
		return slices.Contains(versions[:at], o.BeforeSHA)
	})
}

// allOwn follows writes, newest first, back to a version some commit holds and reports
// whether all of them are own. unbroken asks for a record without a gap that gets there.
func allOwn(writes []RecordedWrite, versions []string, unbroken bool, own func(RecordedWrite) bool) bool {
	for i, o := range writes {
		switch {
		case isCommitted(o.AfterSHA, writes[i:], versions):
			return true
		case !own(o):
			return false
		case o.Created || isCommitted(o.BeforeSHA, writes[i+1:], versions):
			return true
		case unbroken && i+1 < len(writes) && !continues(o, writes[i+1]):
			return false
		}
	}
	return !unbroken
}

// divide separates the caller's lines from the others' in a file both changed.
func (f ownFile) divide(source sourceFn) verdict {
	var share coord.Share
	var writes []RecordedWrite // oldest first
	names := map[string]string{}
	err := errNotAccounted
	f.replay(func(floor string, steps []replayed) bool {
		writes = make([]RecordedWrite, 0, len(steps))
		traced := make([]coord.Step, 0, len(steps))
		for _, s := range steps {
			writes = append(writes, s.RecordedWrite)
			names[s.key()] = s.label()
			traced = append(traced, coord.Step{By: s.key(), After: s.after})
		}
		share, err = coord.NewTrace(floor, traced).Of(ownKey, f.head.content)
		return errors.Is(err, coord.ErrNotFromRecord)
	})
	var clash *coord.SharedLineError
	switch {
	case errors.As(err, &clash):
		return verdict{problem: fmt.Sprintf("around line %d your change and one by %s are the same lines", clash.Line, names[clash.By])}
	case err != nil && !f.wroteSinceCommit():
		return verdict{others: labels(f.writes[:1]) + f.maybeOwn()}
	case errors.Is(err, errNotAccounted):
		return verdict{problem: f.unaccounted()}
	case err != nil:
		return verdict{problem: err.Error()}
	}
	others := make([]string, 0, len(share.Others))
	for _, o := range share.Others {
		if !slices.Contains(others, names[o]) { // two agents of one session share its name
			others = append(others, names[o])
		}
	}
	v := verdict{others: strings.Join(others, ", ")}
	if !share.Mine {
		return v
	}
	switch {
	case !f.disk.exists && share.Content != "":
		return verdict{problem: "it was deleted while it held uncommitted changes by " + v.others}
	case !f.head.exists && writes[0].key() != ownKey:
		return verdict{problem: writes[0].label() + " created it and has not committed it"}
	}
	if p := carriedProblem(writes[share.Held:], source); p != "" {
		return verdict{problem: p}
	}
	v.take, v.commit = true, version{exists: f.disk.exists, content: share.Content}
	return v
}

// replayed is a recorded write with the content it left.
type replayed struct {
	RecordedWrite
	after string
}

// unaccounted is why replay came to nothing. Most often the file was renamed: that row
// holds no content, so the lines cannot be followed, but who changed what is known.
func (f ownFile) unaccounted() string {
	steps, reached := f.sinceCommit()
	switch {
	case !reached || f.disk.exists:
		return "plumb's record does not lead from the committed version to the one on disk"
	case steps[0].Self:
		return "you moved or deleted it while it held uncommitted changes by " + labels(steps)
	}
	return steps[0].label() + " moved or deleted it with an uncommitted change of yours in it"
}

// ownFloors bounds how many versions replay offers.
const ownFloors = 4

// replay rebuilds the versions of the file by undoing the recorded diffs from the
// content on disk. Each version must have the hash history recorded for it, so a redacted
// diff, a withheld one or a lost write ends the replay.
//
// It calls try at every version some commit holds, or before which the file did not
// exist, with the steps from there to the disk, oldest first, for as long as try returns
// true. Usually the first is the one: it is HEAD's, or the last one all agents committed.
func (f ownFile) replay(try func(floor string, steps []replayed) bool) {
	now := f.disk
	head := f.head.sha()
	var newest []replayed
	var committed []string
	offered := 0
	offer := func(floor string) bool {
		steps := slices.Clone(newest)
		slices.Reverse(steps)
		offered++
		return try(floor, steps) && offered < ownFloors
	}
	for i, w := range f.writes {
		if i > 0 && !continues(f.writes[i-1], w) {
			break
		}
		before, ok := w.undo(now)
		if !ok {
			return
		}
		newest, now = append(newest, replayed{w, now.content}), before
		if !now.exists {
			continue // created here, or once more after a deletion
		}
		sha := now.sha()
		if sha != head && committed == nil {
			committed = append(f.committed(), "")
		}
		if (sha == head || slices.Contains(committed, sha)) && !offer(now.content) {
			return
		}
	}
	if len(newest) > 0 && !now.exists {
		offer("")
	}
}

// undo is the version w found, given the one it left.
func (w RecordedWrite) undo(after version) (version, bool) {
	if w.Created {
		return version{}, true
	}
	before, err := textdiff.Apply(after.content, textdiff.Reverse(w.Diff))
	v := version{exists: true, content: before}
	return v, err == nil && w.found(v, v.sha())
}

func labels(writes []RecordedWrite) string {
	var out []string
	for _, w := range writes {
		if l := w.label(); !w.Self && !slices.Contains(out, l) {
			out = append(out, l)
		}
	}
	return strings.Join(out, ", ")
}
