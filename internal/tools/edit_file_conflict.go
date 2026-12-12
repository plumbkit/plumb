package tools

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/plumbkit/plumb/internal/textfmt"
)

// edit_file_conflict.go is edit_file's conflict mode: an edits[] item that
// resolves a conflict hunk git left in the file (conflict_markers.go reads
// them) instead of replacing text. Three forms:
//
//	{take}                  every hunk keeps that side
//	{conflict: n, take}     hunk n keeps that side
//	{conflict: n, new_string} hunk n becomes new_string
//
// take is ours (the <<<<<<< side), theirs (the >>>>>>> side), ours_theirs or
// theirs_ours (both, in that order). A diff3 base section is always dropped.
// Hunk numbers are 1-based in file order and all refer to the file as read, so
// a batch resolves them bottom-up and earlier hunks' offsets never move.
//
// A batch is all conflict edits or none: mixing hunk numbers with old_string or
// a line range would make one of them refer to text the other has moved. It is
// never partial either; apply_partial is refused. Nothing is staged: the reply
// says what is left and what to run next.

const (
	takeOurs       = "ours"
	takeTheirs     = "theirs"
	takeOursTheirs = "ours_theirs"
	takeTheirsOurs = "theirs_ours"
)

// conflictEdit reports whether e resolves a conflict hunk.
func (e strEdit) conflictEdit() bool { return e.Conflict != 0 || e.Take != "" }

// conflictBatch reports whether a batch resolves conflict hunks. validateEditItems
// has already refused a batch that mixes them with text edits.
func conflictBatch(edits []strEdit) bool {
	for _, e := range edits {
		if e.conflictEdit() {
			return true
		}
	}
	return false
}

// validateEditItems checks every edits[] item before anything is read: a text
// edit names its new_string, a conflict edit is one of the three forms, and the
// batch does not mix them.
func validateEditItems(a editFileArgs) error {
	conflict := conflictBatch(a.Edits)
	if conflict && a.ApplyPartial {
		return badArgument(errors.New("edit_file: conflict edits (conflict, take) cannot be combined with apply_partial: " +
			"resolve the hunks together or not at all"))
	}
	seen := map[int]bool{}
	for i, e := range a.Edits {
		if err := validateEditItem(i, e, conflict); err != nil {
			return badArgument(err)
		}
		if !conflict {
			continue
		}
		if e.Conflict == 0 && len(a.Edits) > 1 {
			return badArgument(fmt.Errorf("edit_file: edit[%d]: take without conflict resolves every hunk, so it must be the only edit", i))
		}
		if seen[e.Conflict] {
			return badArgument(fmt.Errorf("edit_file: edit[%d]: conflict %d is resolved twice", i, e.Conflict))
		}
		seen[e.Conflict] = true
	}
	return nil
}

func validateEditItem(i int, e strEdit, batchConflict bool) error {
	if !e.conflictEdit() {
		if batchConflict {
			return fmt.Errorf("edit_file: edit[%d] is a text edit in a batch that resolves conflict hunks; "+
				"resolve the hunks in one call and make text edits in the next", i)
		}
		if !e.hasNew {
			return fmt.Errorf("edit_file: missing required parameter \"edits[].new_string\" in edit[%d]; "+
				"a \"new_string\" at the top level does not satisfy it — set it in every edits[] item", i)
		}
		return nil
	}
	switch {
	case e.OldStr != "" || e.StartLine != 0 || e.EndLine != 0 || e.ReplaceAll:
		return fmt.Errorf("edit_file: edit[%d]: conflict and take cannot be combined with old_string, start_line, end_line or replace_all", i)
	case e.Conflict < 0:
		return fmt.Errorf("edit_file: edit[%d]: conflict %d: hunks are numbered from 1", i, e.Conflict)
	case e.Take != "" && e.hasNew:
		return fmt.Errorf("edit_file: edit[%d]: give take or new_string for a hunk, not both", i)
	case e.Take == "" && !e.hasNew:
		return fmt.Errorf("edit_file: edit[%d]: conflict %d needs take (%s) or new_string", i, e.Conflict, takeChoices)
	case e.Take != "" && !validTake(e.Take):
		return fmt.Errorf("edit_file: edit[%d]: take %q is not one of %s", i, e.Take, takeChoices)
	}
	return nil
}

const takeChoices = "ours, theirs, ours_theirs, theirs_ours"

func validTake(take string) bool {
	switch take {
	case takeOurs, takeTheirs, takeOursTheirs, takeTheirsOurs:
		return true
	}
	return false
}

// conflictEditOfUnmergedPath reports whether the dirty-file guard should let a
// conflict batch through: the path is unmerged in its repository. Git wrote
// the markers there, and the merge or rebase that did is what made the file
// dirty, so refusing would only send the caller to dirty_ok. Text edits, and
// conflict edits to a file git does not list as unmerged, still face the guard.
func conflictEditOfUnmergedPath(ctx context.Context, a editFileArgs, path string) bool {
	if !conflictBatch(a.Edits) {
		return false
	}
	// --literal-pathspecs: a file named ?.txt is that file, not a pattern that
	// also matches an unmerged q.txt beside it.
	cmd := gitCommand(ctx, "--literal-pathspecs", gitNoOptionalLocks, "ls-files", "--unmerged", "--", filepath.Base(path))
	cmd.Dir = filepath.Dir(path)
	out, err := cmd.Output()
	return err == nil && len(bytes.TrimSpace(out)) > 0
}

// resolveConflictEdits applies a conflict batch to content and returns the
// result with one note per hunk resolved and one on what is left.
func resolveConflictEdits(content string, edits []strEdit) (string, []string, error) {
	hunks, err := parseConflictHunks([]byte(content))
	if err != nil {
		return "", nil, &editLogicErr{fmt.Errorf("edit_file: %w; resolve that region with a line-range edit instead", err)}
	}
	if len(hunks) == 0 {
		return "", nil, &editLogicErr{errors.New("edit_file: the file has no conflict markers, so there is no hunk to resolve " +
			"(only git's default 7-character markers, <<<<<<< ======= >>>>>>>, are recognised)")}
	}
	picks := make([]*strEdit, len(hunks))
	for i := range edits {
		e := &edits[i]
		if e.Conflict == 0 {
			for j := range picks {
				picks[j] = e
			}
			continue
		}
		if e.Conflict > len(hunks) {
			return "", nil, &editLogicErr{fmt.Errorf("edit_file: edit[%d]: conflict %d: the file has %s",
				i, e.Conflict, conflictHunkRanges(hunks))}
		}
		picks[e.Conflict-1] = e
	}
	for j := len(hunks) - 1; j >= 0; j-- {
		if e := picks[j]; e != nil {
			h := hunks[j]
			content = content[:h.startByte] + hunkReplacement(h, *e, content) + content[h.endByte:]
		}
	}
	// The hunks left are renumbered from 1 in the result; parsing it again
	// gives their numbers and line ranges as the next call will see them.
	left, _ := parseConflictHunks([]byte(content))
	return content, conflictNotes(hunks, picks, left), nil
}

// rebaseInProgressAt reports whether the repository holding path is in the
// middle of a rebase, where git's "ours" is the upstream being rebased onto.
func rebaseInProgressAt(ctx context.Context, path string) bool {
	dir := filepath.Dir(path)
	f, err := gitRebaseState(gitRunnerIn(ctx, dir), dir)
	return err == nil && f.inProgress
}

// rebaseSidesNote is the conflict reply's reminder of which side is which while
// a rebase is in progress.
const rebaseSidesNote = "a rebase is in progress, so ours is the upstream being rebased onto and theirs is your commit being replayed"

// hunkReplacement is the text hunk h becomes under edit e. new_string takes the
// file's line endings and gains a final one, so the line after the hunk stays
// its own line; a hunk that ended the file without a newline keeps it that way.
func hunkReplacement(h conflictHunk, e strEdit, content string) string {
	var text string
	switch e.Take {
	case takeOurs:
		text = h.ours
	case takeTheirs:
		text = h.theirs
	case takeOursTheirs:
		text = h.ours + h.theirs
	case takeTheirsOurs:
		text = h.theirs + h.ours
	default:
		text = matchLineEndings(e.NewStr, content)
		if text != "" && !strings.HasSuffix(text, "\n") {
			text += lineEndingOf(content)
		}
	}
	if !strings.HasSuffix(content[h.startByte:h.endByte], "\n") {
		text = strings.TrimSuffix(strings.TrimSuffix(text, "\n"), "\r")
	}
	return text
}

func lineEndingOf(content string) string {
	if strings.Contains(content, "\r\n") {
		return "\r\n"
	}
	return "\n"
}

// conflictNotes says, per hunk resolved, which side was kept under which label,
// then what is left to do: the hunks still in the file (left, as numbered in
// the result), or staging and continuing once none are.
func conflictNotes(hunks []conflictHunk, picks []*strEdit, left []conflictHunk) []string {
	var notes []string
	resolved := 0
	for j, e := range picks {
		if e == nil {
			continue
		}
		resolved++
		h := hunks[j]
		notes = append(notes, fmt.Sprintf("conflict %d (lines %d-%d): %s", j+1, h.startLine, h.endLine, keptSide(h, *e)))
	}
	if len(left) > 0 {
		return append(notes, "conflicts left, renumbered from 1: "+conflictHunkRanges(left))
	}
	if n := len(hunks) - resolved; n > 0 {
		return append(notes, fmt.Sprintf("%d conflict %s left; re-read the file first, since the remaining hunks are renumbered from 1",
			n, textfmt.Plural(n, "hunk", "hunks")))
	}
	return append(notes, "no conflict markers left: stage the file with git subcommand \"add\" (files), "+
		"then continue the merge (commit) or rebase (rebase --continue)")
}

func keptSide(h conflictHunk, e strEdit) string {
	label := func(side, l string) string {
		if l == "" {
			return side
		}
		return fmt.Sprintf("%s (%q)", side, l)
	}
	switch e.Take {
	case takeOurs:
		return "kept " + label("ours", h.oursLabel)
	case takeTheirs:
		return "kept " + label("theirs", h.theirsLabel)
	case takeOursTheirs:
		return "kept " + label("ours", h.oursLabel) + " then " + label("theirs", h.theirsLabel)
	case takeTheirsOurs:
		return "kept " + label("theirs", h.theirsLabel) + " then " + label("ours", h.oursLabel)
	}
	return "replaced with new_string"
}

// conflictReadNote is read_file's header line for a file with conflict
// markers: how many hunks, where, and how to resolve them. "" for a file with
// none.
func conflictReadNote(content string) string {
	if !strings.Contains(content, "<<<<<<<") {
		return ""
	}
	hunks, err := parseConflictHunks([]byte(content))
	if err != nil {
		return fmt.Sprintf("# conflicts: %v; edit_file's take cannot resolve this file\n", err)
	}
	if len(hunks) == 0 {
		return ""
	}
	return fmt.Sprintf("# conflicts: %s; edit_file edits [{conflict: n, take: \"ours\"|\"theirs\"}] resolves one, [{take}] all\n",
		conflictHunkRanges(hunks))
}
