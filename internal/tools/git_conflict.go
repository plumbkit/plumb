package tools

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/plumbkit/plumb/internal/textfmt"
)

// git_conflict.go reports a merge or rebase that stopped on conflicts: which
// files conflict, how many hunks each holds and on which lines, and the two
// ways on. Conflicts are read from the index (`diff --diff-filter=U`) rather
// than parsed from git's CONFLICT lines, whose wording varies by conflict kind
// and locale; the hunks are read from the files themselves (conflict_markers.go).

// maxConflictScanBytes bounds the size of a file whose hunks the report counts.
// A larger one is listed by name only.
const maxConflictScanBytes = 4 << 20

// conflictHeadline replaces a failed merge's or rebase's generic headline when
// git stopped on conflicts. It is "" for any other failure — a refusing hook,
// --ff-only on a diverged branch, an unknown ref — which the ordinary report
// already describes.
func conflictHeadline(repoRoot, sub string, runErr error) string {
	if (sub != "merge" && sub != "rebase") || !exitedWithOne(runErr) {
		return ""
	}
	files := unmergedPaths(repoRoot)
	if len(files) == 0 {
		return ""
	}
	list := conflictFileList(repoRoot, files)
	count := fmt.Sprintf("%d %s", len(files), textfmt.Plural(len(files), "file", "files"))
	if sub == "rebase" {
		return rebaseConflictHeadline(repoRoot, count, list)
	}
	return fmt.Sprintf("git merge: stopped with conflicts in %s — the repository is left in git's merging state "+
		"(MERGE_HEAD) for you to resolve:\n%s\n"+
		"Resolve each file, stage it with subcommand \"add\" (files), then conclude the merge with subcommand \"commit\" "+
		"(message), which records the two-parent merge commit and runs the hooks. To abandon the merge instead: "+
		"subcommand \"merge\", args [\"--abort\"], confirm: true (destructive tier).",
		count, list)
}

// rebaseConflictHeadline is conflictHeadline's rebase form. In a rebase git's
// "ours" is the side being rebased ONTO and "theirs" is the commit being
// replayed — the reverse of a merge — so the report says which is which.
func rebaseConflictHeadline(repoRoot, count, list string) string {
	run := gitRunnerIn(context.Background(), repoRoot)
	replaying := probeLine(run, "log", "-1", "--format=%h %s", "REBASE_HEAD")
	if replaying != "" {
		replaying = " while replaying " + replaying
	}
	tip := probeLine(run, "rev-parse", "--short=12", "ORIG_HEAD")
	abort := "To abandon the rebase instead: subcommand \"rebase\", args [\"--abort\"] (write tier)"
	if tip != "" {
		abort += ", which returns the branch to " + tip
	}
	return fmt.Sprintf("git rebase: stopped with conflicts in %s%s — the repository is mid-rebase with HEAD detached. "+
		"In each hunk the `<<<<<<<` side (git's \"ours\") is the upstream you are rebasing onto and the `>>>>>>>` side "+
		"(\"theirs\") is your commit being replayed:\n%s\n"+
		"Resolve each hunk, stage the files with subcommand \"add\" (files), then subcommand \"rebase\", args [\"--continue\"] "+
		"(write tier) to replay the rest. %s.",
		count, replaying, list, abort)
}

// conflictFileList renders one line per conflicted file: its path, and when its
// markers parse, how many hunks it holds and their line ranges. A file with no
// text markers (a delete/modify or binary conflict) or markers that do not
// parse is listed by path alone.
func conflictFileList(repoRoot string, files []string) string {
	lines := make([]string, len(files))
	for i, f := range files {
		lines[i] = "  " + f + conflictHunkSummary(filepath.Join(repoRoot, filepath.FromSlash(f)))
	}
	return strings.Join(lines, "\n")
}

// conflictHunkSummary is ": N hunks, lines a-b, c-d" for a file whose markers
// parse, or "" when it cannot be read, is too large, or holds no parseable hunk.
func conflictHunkSummary(path string) string {
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() > maxConflictScanBytes {
		return ""
	}
	data, err := os.ReadFile(path) //nolint:gosec // G304: path is an unmerged path git listed, joined to the repository root
	if err != nil {
		return ""
	}
	hunks, err := parseConflictHunks(data)
	if err != nil || len(hunks) == 0 {
		return ""
	}
	return ": " + conflictHunkRanges(hunks)
}

// conflictHunkRanges renders "N hunks, lines a-b, c-d".
func conflictHunkRanges(hunks []conflictHunk) string {
	ranges := make([]string, len(hunks))
	for i, h := range hunks {
		ranges[i] = fmt.Sprintf("%d-%d", h.startLine, h.endLine)
	}
	return fmt.Sprintf("%d %s, lines %s", len(hunks), textfmt.Plural(len(hunks), "hunk", "hunks"), strings.Join(ranges, ", "))
}

// unmergedPaths lists the index's unmerged paths, or nil when they cannot be
// read — a failure to enumerate them must not hide the ordinary report.
func unmergedPaths(repoRoot string) []string {
	cmd := gitCommand(context.Background(), gitNoOptionalLocks, "diff", "--name-only", "--diff-filter=U")
	cmd.Dir = repoRoot
	out, err := cmd.Output()
	if err != nil {
		return nil
	}
	var files []string
	for line := range strings.SplitSeq(string(out), "\n") {
		if line != "" {
			files = append(files, line)
		}
	}
	return files
}

// stoppedOnConflict reports whether a git child's failure is a stop on
// conflicts: exit 1 with unmerged paths in the index. Such a stop has still
// moved HEAD (a rebase leaves it detached partway), so the caller records the
// move as a successful run would.
func stoppedOnConflict(repoRoot string, runErr error) bool {
	return exitedWithOne(runErr) && len(unmergedPaths(repoRoot)) > 0
}
