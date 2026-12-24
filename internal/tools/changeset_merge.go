package tools

// changeset_merge.go — bringing a change set up to date with the disk.
//
// While a draft is open its file may change on disk. Where that change and the draft do
// not meet, both are kept: the draft is rebuilt on the file as it is now, before the set
// is compiled, so that the compiler judges what will land.
//
// They meet when they share or touch a line, and also when they change the same function
// on different lines: two halves of one function can compile together and still be wrong.
// Documents and data have no functions, so there only the lines count.

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/plumbkit/plumb/internal/coord"
	"github.com/plumbkit/plumb/internal/fsync"
	"github.com/plumbkit/plumb/internal/textdiff"
	"github.com/plumbkit/plumb/internal/textfmt"
)

// mergedDraft is a draft rebuilt on what its file holds now.
type mergedDraft struct {
	f      *stagedFile
	disk   string
	draft  string
	theirs []string // the functions and types that changed on disk
}

// catchUp rebuilds every draft whose file has changed on disk. With any conflict it
// changes nothing and returns them all, worded for the agent.
func (t *ChangeSetTool) catchUp(ctx context.Context, cs *changeSet) (merged []mergedDraft, conflicts []string, err error) {
	runs, active := mutationRun.interferes(cs.Workspace)
	for _, f := range cs.Files {
		if err := t.deps.checkBoundary(ctx, f.Path); err != nil {
			return nil, nil, err
		}
		state, disk, err := cs.onDisk(f)
		if err != nil {
			return nil, nil, ioFailure(fmt.Errorf("%q: %w", f.Path, err))
		}
		if state != diskDrifted && state != diskDeleted {
			continue
		}
		m, clash, err := t.deps.mergeDraft(ctx, cs, f, state, disk)
		switch {
		case err != nil:
			return nil, nil, ioFailure(fmt.Errorf("%q: %w", f.Path, err))
		case clash != "":
			conflicts = append(conflicts, relTo(cs.Workspace, f.Path)+": "+clash+
				causeTail(t.deps.staleAttrib(ctx), f.Path, staleEvidence{tokenSHA: f.Base}))
		default:
			merged = append(merged, m)
		}
	}
	if len(conflicts) > 0 || len(merged) == 0 {
		return nil, conflicts, nil
	}
	if now, _ := mutationRun.interferes(cs.Workspace); active || now != runs {
		return nil, nil, errors.New("a mutation_test run is changing files here, and one of them is staged; try again when it has ended")
	}
	return merged, nil, cs.adopt(merged, t.deps.reads(ctx))
}

// mergeDraft puts f's change and the one on disk together, or says why they conflict.
func (d WriteDeps) mergeDraft(ctx context.Context, cs *changeSet, f *stagedFile, state diskState, disk string) (m mergedDraft, clash string, err error) {
	switch {
	case state == diskDeleted:
		return m, "it was deleted on disk", nil
	case f.Base == "":
		return m, "you both created it", nil
	case strings.ContainsRune(disk, 0):
		return m, "it is a binary file", nil
	}
	base, err := cs.base(f)
	if err != nil {
		return m, "", err
	}
	draft, err := cs.draft(f)
	if err != nil {
		return m, "", err
	}
	text, clashes := textdiff.Merge(base, draft, disk)
	if len(clashes) > 0 {
		lines := make([]string, 0, len(clashes))
		for _, l := range clashes {
			lines = append(lines, strconv.Itoa(l))
		}
		return m, fmt.Sprintf("the same lines changed, at %s %s of your draft", textfmt.Plural(len(lines), "line", "lines"),
			joinCappedNames(lines, maxPeerSets)), nil
	}
	if len(text) > maxStagedFileBytes {
		return m, fmt.Sprintf("together the changes are over the %d MiB a change set can hold", maxStagedFileBytes>>20), nil
	}
	// Both are named by the version they started from: a function one side renamed has two
	// names afterwards.
	mine := d.touched(ctx, f.Path, []byte(base), []byte(draft))
	theirs := d.touched(ctx, f.Path, []byte(base), []byte(disk))
	if filepath.Ext(f.Path) == ".go" && mine.Degraded != "" {
		return m, "no line changed twice, but plumb cannot tell which functions changed (" + string(mine.Degraded) + ")", nil
	}
	// Without functions the lines decide, and Merge has compared them.
	if mine.Degraded == "" && !isDocument(f.Path) && coord.Overlap(mine, theirs) == coord.Same {
		names := theirs.Symbols()
		return m, "you both changed " + describeNames(slices.DeleteFunc(mine.Symbols(), func(n string) bool { return !slices.Contains(names, n) })), nil
	}
	return mergedDraft{f: f, disk: disk, draft: text, theirs: theirs.Symbols()}, "", nil
}

// isDocument reports whether path holds text or data and no code. What plumb names there
// are headings, keys and elements, and two lines under one of those are not two halves of
// one function.
func isDocument(path string) bool {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".md", ".markdown", ".json", ".jsonc", ".yaml", ".yml", ".toml", ".xml", ".xsd", ".xsl", ".html", ".htm":
		return true
	}
	return false
}

// adopt makes the merged drafts the set's, all of them or none: the new copies are written
// beside the old ones, and the manifest then switches to them in one write.
//
// The agent's read of the old draft is carried over as it is, so that the new one counts
// as changed since then until the agent reads it.
func (cs *changeSet) adopt(merged []mergedDraft, reads *ReadTracker) error {
	before := make([]stagedFile, len(merged))
	for i, m := range merged {
		before[i] = *m.f
		m.f.Rev++
		m.f.Base = sha256OfString(m.disk)
	}
	err := cs.writeCopies(merged)
	if err == nil {
		err = cs.save()
	}
	stale := before
	if err != nil {
		stale = make([]stagedFile, len(merged))
		for i, m := range merged {
			stale[i], *m.f = *m.f, before[i]
		}
	}
	for i := range stale {
		if rmErr := cs.removeCopies(&stale[i]); rmErr != nil {
			slog.Warn("change set: an unused copy is left until the set ends", "set", cs.ID, "err", rmErr)
		}
	}
	if err != nil {
		return ioFailure(fmt.Errorf("combining the drafts with the disk: %w", err))
	}
	for i, m := range merged {
		if e, ok := reads.recorded(cs.draftPath(&before[i])); ok {
			reads.Record(cs.draftPath(m.f), e.mtime, e.sha)
		}
	}
	return nil
}

func (cs *changeSet) writeCopies(merged []mergedDraft) error {
	for _, m := range merged {
		draft := cs.draftPath(m.f)
		if err := errors.Join(
			os.MkdirAll(filepath.Dir(draft), 0o700),
			// Durable, because the manifest that will name them is.
			fsync.AtomicWrite(cs.basePath(m.f), []byte(m.disk), fsync.Options{Mode: 0o600, Label: "change set base"}),
			fsync.AtomicWrite(draft, []byte(m.draft), fsync.Options{Mode: 0o600, Label: "change set draft"}),
		); err != nil {
			return err
		}
	}
	return nil
}

func (cs *changeSet) removeCopies(f *stagedFile) error {
	err := os.RemoveAll(filepath.Dir(cs.draftPath(f)))
	if rmErr := os.Remove(cs.basePath(f)); !errors.Is(rmErr, os.ErrNotExist) {
		err = errors.Join(err, rmErr)
	}
	return err
}

// unread takes back the read record of every landed file whose combined draft the agent
// has not read. The write itself recorded one, for lines the agent has never been shown,
// and a blind write over them would then pass every check.
func (cs *changeSet) unread(reads *ReadTracker, written []txPrepared) {
	for _, p := range written {
		f := cs.file(p.path)
		if f == nil || f.Rev == 0 {
			continue
		}
		if e, ok := reads.recorded(cs.draftPath(f)); !ok || e.sha != sha256OfString(p.after) {
			reads.Record(p.path, p.preMtime, f.Base) // the version the write replaced
		}
	}
}

// keepUnread is called before an edit of the staged files, and what it returns after it. An
// edit records its whole result as read. That is not so for a combined draft the agent has
// not read: it edited one place, and the lines plumb brought in are still new to it.
func (s *staging) keepUnread(ctx context.Context) (restore func()) {
	reads := s.deps.reads(ctx)
	stale := map[string]readEntry{}
	for _, f := range s.files {
		path := s.cs.draftPath(f)
		if e, ok := reads.recorded(path); ok && f.Rev > 0 {
			if draft, err := s.cs.draft(f); err == nil && sha256OfString(draft) != e.sha {
				stale[path] = e
			}
		}
	}
	return func() {
		for path, e := range stale {
			reads.Record(path, e.mtime, e.sha)
		}
	}
}

// mergedNote tells the agent what its drafts were combined with, or "".
func (cs *changeSet) mergedNote(merged []mergedDraft) string {
	if len(merged) == 0 {
		return ""
	}
	names := make([]string, 0, len(merged))
	for _, m := range merged {
		name := relTo(cs.Workspace, m.f.Path)
		if len(m.theirs) > 0 {
			name += " (" + describeNames(m.theirs) + ")"
		}
		if !slices.Contains(names, name) {
			names = append(names, name)
		}
	}
	return "your drafts were combined with what changed on disk since you staged them: " + joinCappedNames(names, maxPeerSets) +
		". Read a file again before you edit it further.\n"
}

// conflictText is the list of conflicts with the way out.
func conflictText(conflicts []string) string {
	n := len(conflicts)
	return fmt.Sprintf("%d %s changed on disk since you staged %s, in a way plumb cannot combine with your draft:\n  %s\n"+
		"For each one: change_set discard with its path (which prints your diff), read it again, and re-apply your edit",
		n, textfmt.Plural(n, "file", "files"), textfmt.Plural(n, "it", "them"), strings.Join(conflicts, "\n  "))
}
