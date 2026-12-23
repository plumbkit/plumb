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
	// MovedFrom is the absolute path a rename took this content from.
	MovedFrom string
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

var errNotAccounted = errors.New("not accounted for")

func (f ownFile) judge(source func(path string) (ownFile, error)) verdict {
	if len(f.writes) == 0 {
		return verdict{others: "no recorded writer"}
	}
	if !f.writes[0].left(f.disk, f.disk.sha()) {
		if f.wroteSinceCommit() {
			return verdict{problem: "it changed outside plumb's write tools after the last recorded write (a formatter, a shell command or a native edit)"}
		}
		return verdict{others: "changed outside plumb"}
	}
	steps, reached := f.sinceCommit()
	if reached && len(steps) > 0 {
		if v, ok := f.whole(steps, source); ok {
			return v
		}
	}
	return f.divide()
}

// wroteSinceCommit reports whether the caller wrote the file after it was last committed,
// so that a broken record may hide an uncommitted change of the caller's.
func (f ownFile) wroteSinceCommit() bool {
	since := f.lastCommit()
	return slices.ContainsFunc(f.writes, func(w RecordedWrite) bool {
		return (w.Self || w.Unclear) && w.AtUnix/1000 >= since
	})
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
func (f ownFile) whole(steps []RecordedWrite, source func(string) (ownFile, error)) (verdict, bool) {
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
	for _, w := range steps {
		if w.MovedFrom != "" && !movedOwn(w, source, maxOwnMoves) {
			return verdict{problem: "you moved it from " + filepath.Base(w.MovedFrom) + ", which held uncommitted changes that are not on record as yours"}, true
		}
	}
	return verdict{take: true, commit: f.disk}, true
}

// maxOwnMoves bounds how many renames in a row are followed back.
const maxOwnMoves = 8

// movedOwn reports whether the content w moved held nobody else's uncommitted change.
func movedOwn(w RecordedWrite, source func(string) (ownFile, error), left int) bool {
	src, err := source(w.MovedFrom)
	if err != nil || left == 0 {
		return false
	}
	// The source's own record of the move, and what came before it.
	at := slices.IndexFunc(src.writes, func(o RecordedWrite) bool { return o.Seq == w.Seq })
	if at < 0 {
		return false
	}
	src.writes = src.writes[at:]
	steps, reached := src.sinceCommit()
	if !reached {
		return false
	}
	for _, s := range steps {
		if !s.Self || (s.MovedFrom != "" && !movedOwn(s, source, left-1)) {
			return false
		}
	}
	return true
}

// divide separates the caller's lines from the others' in a file both changed.
func (f ownFile) divide() verdict {
	floor, steps, err := f.replay()
	if err != nil {
		if f.wroteSinceCommit() {
			return verdict{problem: "plumb's record does not lead from the committed version to the one on disk"}
		}
		return verdict{others: labels(f.writes[:1])}
	}
	names := map[string]string{}
	traced := make([]coord.Step, 0, len(steps))
	for _, s := range steps {
		names[s.key()] = s.label()
		traced = append(traced, coord.Step{By: s.key(), After: s.after})
	}
	share, err := coord.NewTrace(floor, traced).Of(ownKey, f.head.content)
	var clash *coord.SharedLineError
	switch {
	case errors.As(err, &clash):
		return verdict{problem: fmt.Sprintf("around line %d your change and one by %s are the same lines", clash.Line, names[clash.By])}
	case err != nil && !f.wroteSinceCommit():
		return verdict{others: labels(f.writes[:1])}
	case err != nil:
		return verdict{problem: err.Error()}
	}
	others := make([]string, 0, len(share.Others))
	for _, o := range share.Others {
		others = append(others, names[o])
	}
	v := verdict{others: strings.Join(others, ", ")}
	if !share.Mine {
		return v
	}
	switch creator := steps[0]; {
	case !f.disk.exists && share.Content != "":
		return verdict{problem: "it was deleted while it held uncommitted changes by " + v.others}
	case !f.head.exists && creator.key() != ownKey:
		return verdict{problem: creator.label() + " created it and has not committed it"}
	}
	v.take, v.commit = true, version{exists: f.disk.exists, content: share.Content}
	return v
}

// replayed is a recorded write with the content it left.
type replayed struct {
	RecordedWrite
	after string
}

// replay rebuilds the versions of the file by undoing the recorded diffs from the
// content on disk, and returns the steps oldest first. Each version must have the hash
// history recorded for it, so a redacted diff, a withheld one or a lost write ends the
// replay. It ends well at a version some commit holds, or before the file existed.
func (f ownFile) replay() (floor string, steps []replayed, err error) {
	now := f.disk
	head := f.head.sha()
	var committed []string
	for i, w := range f.writes {
		if i > 0 && !continues(f.writes[i-1], w) {
			break
		}
		before, ok := w.undo(now)
		if !ok {
			return "", nil, errNotAccounted
		}
		steps, now = append(steps, replayed{w, now.content}), before
		if !now.exists {
			continue // created here, or once more after a deletion
		}
		sha := now.sha()
		if sha != head && committed == nil {
			committed = append(f.committed(), "")
		}
		if sha == head || slices.Contains(committed, sha) {
			slices.Reverse(steps)
			return now.content, steps, nil
		}
	}
	if len(steps) == 0 || now.exists {
		return "", nil, errNotAccounted
	}
	slices.Reverse(steps)
	return "", steps, nil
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
