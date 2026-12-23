package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/plumbkit/plumb/internal/history"

	"github.com/plumbkit/plumb/internal/lsp/protocol"
)

type findReplaceTool struct {
	deps WriteDeps
}

type fileChange struct {
	path  string
	count int
	err   error
	// oldData/newData hold the pre- and post-replacement content for the
	// unified diff. Populated only when show_write_diff is on and the file is
	// within the diff size cap; nil otherwise (the diff is then omitted).
	oldData []byte
	newData []byte
}

// find_replace's two diff caps are the shared response-diff caps
// (write_diff_response.go), kept as local aliases so a reader of this file still
// sees which knobs bound it. They are not separate policy: the capture decision
// below and the render cap in every other write tool move together.
const (
	maxFindReplaceDiffFiles = maxResponseDiffFiles
	maxFindReplaceDiffBytes = maxResponseDiffBytes
)

func NewFindReplace(deps ...WriteDeps) *findReplaceTool {
	var d WriteDeps
	if len(deps) > 0 {
		d = deps[0]
	}
	return &findReplaceTool{deps: d}
}

func (*findReplaceTool) Name() string { return "find_replace" }

func (*findReplaceTool) Description() string {
	return "Find and replace text across a directory tree, .gitignore-aware, skipping binary and oversized files. dry_run defaults to true: preview the per-file diff, then pass false to write. Limit with glob; a glob with a directory prefix prunes the walk. For identifier renames use rename_symbol (scope- and type-aware); this tool is for plain text such as docs, headers, hostnames and version strings."
}

func (*findReplaceTool) InputSchema() json.RawMessage {
	return json.RawMessage(`{
		"type":"object",
		"properties":{
			"path":{"type":"string","description":"Directory to walk, or one file (default: the workspace root)."},
			"pattern":{"type":"string","description":"Text to find; a regex when use_regex is true."},
			"replacement":{"type":"string","description":"Replacement text; with a regex, $1 and $2 are backreferences."},
			"use_regex":{"type":"boolean","default":false,"description":"Treat pattern as Go RE2 (default false: | or \\. match themselves)."},
			"glob":{"type":"string","description":"Files to touch, e.g. '*.go' or '**/*.md' (default: all text files)."},
			"case_sensitive":{"type":"boolean","description":"Default smart-case (insensitive when pattern is all lowercase)."},
			"dry_run":{"type":"boolean","default":true,"description":"Preview only, no write (default true)."},
			"dirty_ok":{"type":"boolean","default":false,"description":"Allow files with uncommitted git changes (default false: refused)."},
			"max_files":{"type":"integer","default":100,"description":"Cap on files modified."},
			"max_file_bytes":{"type":"integer","default":52428800,"description":"Skip larger files (default 50 MiB)."},
			"format_after":{"type":"boolean","default":false,"description":"Run the workspace formatter (gofumpt, ruff format) on each modified file; formatter errors are warnings."}
		},
		"required":["path","pattern","replacement"],
  "additionalProperties": false
}`)
}

const defaultMaxFileBytes int64 = 50 * 1024 * 1024

type findReplaceArgs struct {
	Path          string `json:"path"`
	Pattern       string `json:"pattern"`
	Replacement   string `json:"replacement"`
	UseRegex      bool   `json:"use_regex"`
	Glob          string `json:"glob"`
	CaseSensitive *bool  `json:"case_sensitive,omitempty"`
	DryRun        *bool  `json:"dry_run,omitempty"`
	DirtyOk       bool   `json:"dirty_ok"`
	FormatAfter   bool   `json:"format_after"`
	MaxFiles      int    `json:"max_files"`
	MaxFileBytes  int64  `json:"max_file_bytes"`
	// Resolved fields set by applyFindReplaceDefaults (not from JSON).
	dryRun        bool
	caseSensitive bool
}

func (t *findReplaceTool) Execute(ctx context.Context, args json.RawMessage) (string, error) {
	a, err := parseFindReplaceArgs(args)
	if err != nil {
		return "", err
	}
	applyFindReplaceDefaults(&a)
	a.Path, err = t.deps.resolvePath(ctx, a.Path)
	if err != nil {
		return "", fmt.Errorf("find_replace: %w", err)
	}
	if err := t.deps.checkBoundary(ctx, a.Path); err != nil {
		return "", fmt.Errorf("find_replace: %w", err)
	}

	re, err := compileFindReplaceRegex(a)
	if err != nil {
		return "", err
	}

	files, err := findReplaceCollectFiles(ctx, a, t.deps.Boundary)
	if err != nil {
		return "", err
	}

	wantDiff := t.deps.showWriteDiff(ctx)
	changes, writeErrs, totalReplacements, truncated := t.findReplaceRunWorkers(ctx, files, a, re, wantDiff)

	var formatted int
	var formatErrs []error
	if !a.dryRun && a.FormatAfter && len(changes) > 0 {
		formatted, formatErrs = runFormatterOnFiles(ctx, changes)
	}

	out := formatFindReplaceOutput(ctx, &t.deps, changes, a, totalReplacements, formatted, formatErrs, wantDiff, truncated)
	if len(writeErrs) > 0 {
		return out, errors.Join(writeErrs...)
	}
	return out, nil
}

func parseFindReplaceArgs(raw json.RawMessage) (findReplaceArgs, error) {
	var a findReplaceArgs
	if err := json.Unmarshal(raw, &a); err != nil {
		return a, fmt.Errorf("invalid args: %w", err)
	}
	if a.Path == "" || a.Pattern == "" {
		return a, errors.New("`path` and `pattern` are required")
	}
	return a, nil
}

func applyFindReplaceDefaults(a *findReplaceArgs) {
	a.dryRun = true
	if a.DryRun != nil {
		a.dryRun = *a.DryRun
	}
	a.caseSensitive = !allLower(a.Pattern)
	if a.CaseSensitive != nil {
		a.caseSensitive = *a.CaseSensitive
	}
	if a.MaxFiles == 0 {
		a.MaxFiles = 100
	}
	if a.MaxFileBytes == 0 {
		a.MaxFileBytes = defaultMaxFileBytes
	}
}

func compileFindReplaceRegex(a findReplaceArgs) (*regexp.Regexp, error) {
	if a.UseRegex {
		flags := ""
		if !a.caseSensitive {
			flags = "(?i)"
		}
		re, err := regexp.Compile(flags + a.Pattern)
		if err != nil {
			return nil, fmt.Errorf("invalid regex %q: %w", a.Pattern, err)
		}
		return re, nil
	}
	if !a.caseSensitive {
		return regexp.MustCompile("(?i)" + regexp.QuoteMeta(a.Pattern)), nil
	}
	return nil, nil
}

// findReplaceCollectFiles walks a.Path for candidate files. The guard is handed
// to the walk, which withholds any symlink resolving outside the boundary — so
// find_replace cannot preview or write THROUGH an in-tree link to a file the
// connection may not touch. A single-file path is boundary-checked by Execute
// before it gets here.
func findReplaceCollectFiles(ctx context.Context, a findReplaceArgs, guard BoundaryGuard) ([]string, error) {
	info, err := os.Stat(a.Path)
	if err != nil {
		return nil, fmt.Errorf("stat %s: %w", a.Path, err)
	}
	if !info.IsDir() {
		return []string{a.Path}, nil
	}
	globPrefix := globLiteralPrefix(a.Glob)
	var files []string
	opts := walkOptions{root: a.Path, respectIgnore: true, boundary: guard}
	_ = walk(ctx, opts, func(path string, d fs.DirEntry, _ int) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if d.IsDir() {
			// The walk already skips .git itself (hidden). A bare repository or a
			// separated gitdir has an ordinary name, so it is recognised by its
			// layout instead: none of its files may be written (gitadmin_guard.go).
			if path != a.Path && isGitDirLayout(path) {
				return fs.SkipDir
			}
			if globPrefix != "" && path != a.Path {
				rel, _ := filepath.Rel(a.Path, path)
				if !dirCompatibleWithPrefix(filepath.ToSlash(rel), globPrefix) {
					return fs.SkipDir
				}
			}
			return nil
		}
		if a.Glob != "" {
			matched, _ := filepath.Match(a.Glob, d.Name())
			if !matched {
				rel, _ := filepath.Rel(a.Path, path)
				if m, _ := doubleStarMatchFile(a.Glob, filepath.ToSlash(rel)); !m {
					return nil
				}
			}
		}
		files = append(files, path)
		return nil
	})
	// Sort the feed so the max_files budget prefers the lowest-path files. NOTE:
	// this only biases the selection — the workers consume `files` concurrently and
	// race on the `claimed` budget counter, so the exact set that wins the last
	// slots is not guaranteed identical between a dry-run preview and the apply.
	sort.Strings(files)
	return files, nil
}

// findReplaceScanFile reads path, applies the pattern, and returns the match
// count, the original bytes, and the replacement bytes. Returns (0, nil, nil)
// for binary, oversized, or zero-match files. oldData is returned when keepBefore
// is set, or when wantDiff is set and the file is within the diff size cap; nil otherwise.
func findReplaceScanFile(path string, a findReplaceArgs, re *regexp.Regexp, wantDiff, keepBefore bool) (count int, oldData, newData []byte) {
	if fi, err := os.Stat(path); err != nil || fi.Size() > a.MaxFileBytes {
		return 0, nil, nil
	}
	f, err := os.Open(path)
	if err != nil {
		return 0, nil, nil
	}
	head := make([]byte, binarySniffBytes)
	n, _ := io.ReadFull(f, head)
	head = head[:n]
	if bytes.IndexByte(head, 0) >= 0 {
		f.Close()
		return 0, nil, nil
	}
	rest, err := io.ReadAll(f)
	f.Close()
	if err != nil {
		return 0, nil, nil
	}
	// head was resliced to head[:n] above, so this append fills its spare capacity
	// rather than leaving zero bytes in front — the pattern makezero warns about.
	data := append(head, rest...) //nolint:makezero // head is resliced to its actual read length before the append
	count, newData = applyFindReplace(data, a, re)
	if count == 0 {
		return 0, nil, nil
	}
	if keepBefore {
		oldData = data
	} else if wantDiff && len(data) <= maxFindReplaceDiffBytes {
		oldData = data
	}
	return count, oldData, newData
}

// applyFindReplace counts matches in data and returns the replacement bytes.
// Returns (0, nil) when nothing matches.
func applyFindReplace(data []byte, a findReplaceArgs, re *regexp.Regexp) (int, []byte) {
	switch {
	case a.UseRegex:
		count := len(re.FindAll(data, -1))
		if count == 0 {
			return 0, nil
		}
		return count, re.ReplaceAll(data, []byte(a.Replacement))
	case !a.caseSensitive:
		count := len(re.FindAll(data, -1))
		if count == 0 {
			return 0, nil
		}
		return count, re.ReplaceAllLiteral(data, []byte(a.Replacement))
	default:
		pat := []byte(a.Pattern)
		count := bytes.Count(data, pat)
		if count == 0 {
			return 0, nil
		}
		return count, bytes.ReplaceAll(data, pat, []byte(a.Replacement))
	}
}

// findReplaceProcessFile re-scans path under its lock and writes the result,
// checking the rate limiter and dirty state and notifying the LSP afterwards.
// The worker's scan ran unlocked, so a write that landed in between would
// otherwise be overwritten by a replacement computed from the older bytes, and
// history would record those older bytes as Before. It returns the count and
// both sides actually written; a count of 0 means the file no longer matches
// and nothing was written.
func (t *findReplaceTool) findReplaceProcessFile(ctx context.Context, path string, a findReplaceArgs, re *regexp.Regexp) (int, []byte, []byte, error) {
	if !t.deps.limiter(ctx).Allow() {
		return 0, nil, nil, rateLimitError("find_replace", t.deps.limiter(ctx))
	}
	// Execute guarded only the root it walked from. Every file written must pass
	// the write policy itself, which is what refuses one inside a git
	// administrative directory the walk did not recognise.
	if err := t.deps.checkBoundary(ctx, path); err != nil {
		return 0, nil, nil, fmt.Errorf("find_replace: %w", err)
	}
	unlock := lockPath(path)
	// The worker context is cancelled only to stop claiming more files; this one is
	// claimed and its write does not listen, so its dirty check must not either.
	if err := checkDirtyWrite(context.WithoutCancel(ctx), t.deps, path, a.DirtyOk, "find_replace", "proceed"); err != nil {
		unlock()
		return 0, nil, nil, dirtyWrite(err)
	}
	count, oldData, newData := findReplaceScanFile(path, a, re, false, true)
	if count == 0 {
		unlock()
		return 0, nil, nil, nil
	}
	if err := t.deps.refuseHeld(context.WithoutCancel(ctx), "find_replace", path, oldData, newData); err != nil {
		unlock()
		return 0, nil, nil, err
	}
	res, writeErr := safeWrite(path, newData, 0o644)
	if writeErr == nil {
		t.deps.recordHistory(ctx, history.Change{
			Op: history.OpUpdate, Tool: "find_replace", Path: path,
			Before: history.SideFromBytes(oldData), After: history.SideFromBytes(newData),
		})
	}
	unlock()
	if writeErr != nil {
		return 0, nil, nil, fmt.Errorf("find_replace: writing %s: %w", path, writeErr)
	}
	if err := notifyLSP(ctx, t.deps.Client, path, protocol.FileChanged); err != nil {
		slog.Warn("find_replace: LSP notification failed", "path", path, "err", err)
	}
	invalidateCache(t.deps.Cache, "file://"+path)
	t.deps.recordWritten(ctx, path, res.written)
	return count, oldData, newData, nil
}

// findReplaceWorkerStep scans one file and, when it changed and is within the
// max_files budget, applies the write (non-dry-run) and builds its fileChange.
// The second return is false when the file should be skipped (no match, over
// budget). On a write error or over-budget claim it cancels the shared context.
func (t *findReplaceTool) findReplaceWorkerStep(wctx context.Context, path string, a findReplaceArgs, re *regexp.Regexp, wantDiff bool, claimed *atomic.Int64, maxFiles int64, truncated *atomic.Bool, cancel context.CancelFunc) (fileChange, bool) {
	count, oldData, newData := findReplaceScanFile(path, a, re, wantDiff, false)
	if count == 0 {
		return fileChange{}, false
	}
	if claimed.Add(1) > maxFiles {
		truncated.Store(true)
		cancel()
		return fileChange{}, false
	}
	if !a.dryRun {
		n, before, after, err := t.findReplaceProcessFile(wctx, path, a, re)
		if err != nil {
			cancel()
			return fileChange{path: path, count: count, err: err}, true
		}
		if n == 0 {
			// The file stopped matching before the lock; give the slot back so a
			// later matching file is not reported as truncated.
			claimed.Add(-1)
			return fileChange{}, false
		}
		// Report what was written, not what the unlocked scan predicted.
		count, oldData, newData = n, before, after
		if len(oldData) > maxFindReplaceDiffBytes {
			oldData = nil
		}
	}
	fc := fileChange{path: path, count: count}
	if wantDiff {
		fc.oldData, fc.newData = oldData, newData
	}
	return fc, true
}

func (t *findReplaceTool) findReplaceRunWorkers(ctx context.Context, files []string, a findReplaceArgs, re *regexp.Regexp, wantDiff bool) ([]fileChange, []error, int, bool) {
	wctx, cancel := context.WithCancel(ctx)
	defer cancel()

	workers := max(1, min(runtime.NumCPU(), len(files)))
	paths := make(chan string)
	results := make(chan fileChange, workers)
	var claimed atomic.Int64
	var truncated atomic.Bool
	maxFiles := int64(a.MaxFiles)

	var wg sync.WaitGroup
	for range workers {
		wg.Go(func() {
			for path := range paths {
				if wctx.Err() != nil {
					continue
				}
				fc, send := t.findReplaceWorkerStep(wctx, path, a, re, wantDiff, &claimed, maxFiles, &truncated, cancel)
				if !send {
					continue
				}
				if fc.err != nil {
					// findReplaceWorkerStep has already cancelled the shared
					// context for this error, so the cancel-aware send below
					// would race and drop the error. Deliver it with a
					// guaranteed blocking send; the consumer always drains
					// results until it is closed, so this cannot deadlock.
					results <- fc
					continue
				}
				select {
				case results <- fc:
				case <-wctx.Done():
				}
			}
		})
	}

	go func() {
		defer close(paths)
		for _, p := range files {
			select {
			case <-wctx.Done():
				return
			case paths <- p:
			}
		}
	}()

	go func() {
		wg.Wait()
		close(results)
	}()

	var changes []fileChange
	var writeErrs []error
	totalReplacements := 0
	for r := range results {
		if r.err != nil {
			writeErrs = append(writeErrs, r.err)
			continue
		}
		changes = append(changes, r)
		totalReplacements += r.count
	}
	sort.Slice(changes, func(i, j int) bool { return changes[i].path < changes[j].path })
	return changes, writeErrs, totalReplacements, truncated.Load()
}

func formatFindReplaceOutput(ctx context.Context, deps *WriteDeps, changes []fileChange, a findReplaceArgs, totalReplacements, formatted int, formatErrs []error, wantDiff, truncated bool) string {
	var sb strings.Builder
	if a.dryRun {
		sb.WriteString("DRY RUN — no files modified.\n\n")
	}
	verb := "would change"
	if !a.dryRun {
		verb = "changed"
	}
	fmt.Fprintf(&sb, "%d file(s), %d replacement(s) %s\n\n", len(changes), totalReplacements, verb)
	if truncated {
		fmt.Fprintf(&sb, "⚠ reached max_files=%d — additional matching file(s) were NOT modified. Raise max_files or narrow the glob/path to cover them.\n\n", a.MaxFiles)
	}
	for _, c := range changes {
		fmt.Fprintf(&sb, "  %s  (%d)\n", findReplaceRelPath(a.Path, c.path), c.count)
	}
	if wantDiff {
		appendFindReplaceDiffs(ctx, &sb, deps, changes, a.Path)
	}
	if a.dryRun && len(changes) > 0 {
		sb.WriteString("\nTo apply, re-run with dry_run=false.")
	}
	if formatted > 0 {
		fmt.Fprintf(&sb, "\nformatted %d file(s)", formatted)
	}
	for _, fe := range formatErrs {
		sb.WriteString("\nformat warning: ")
		sb.WriteString(fe.Error())
	}
	// find_replace had no literal-vs-regex nudge at all, so a pattern like
	// "foo\.bar" reported a confident "0 file(s), 0 replacement(s)" that reads as
	// "nothing to change" rather than "you meant a regex".
	sb.WriteString(literalRegexHint(a.Pattern, a.UseRegex, len(changes) > 0))
	return sb.String()
}

// findReplaceRelPath renders path relative to root, falling back to the
// absolute path when it lies outside root.
func findReplaceRelPath(root, path string) string {
	if r, err := filepath.Rel(root, path); err == nil && !strings.HasPrefix(r, "..") {
		return r
	}
	return path
}

// appendFindReplaceDiffs writes a per-file unified diff for up to
// maxResponseDiffFiles changes, then a "+N more file(s)" summary when the set is
// larger. The relay instruction is emitted once, above the diffs.
//
// A file whose captured content exceeds maxResponseDiffBytes is skipped (its
// diff was never captured); a sensitive path renders the withholding marker
// instead of its content. Both are silent about nothing: a skipped file still
// has its summary line above.
func appendFindReplaceDiffs(ctx context.Context, sb *strings.Builder, deps *WriteDeps, changes []fileChange, root string) {
	var sections []string
	for _, c := range changes {
		if len(sections) >= maxResponseDiffFiles {
			break
		}
		if c.oldData == nil || len(c.oldData) > maxResponseDiffBytes {
			continue
		}
		// The gate gets the ABSOLUTE path, not rel. MatchSensitive resolves its
		// globs against the workspace root, and handing it a path relative to the
		// SEARCH root makes that filepath.Rel fail — which degrades every
		// path-shaped glob ("config/secrets.*") to a base-name match and silently
		// un-withholds the file. rel is for the diff header only.
		rel := findReplaceRelPath(root, c.path)
		if d := deps.gatedDiff(ctx, c.path, unifiedDiff(rel, string(c.oldData), string(c.newData))); d != "" {
			sections = append(sections, d)
		}
	}
	if relay := deps.relayNoteFor(ctx, sections...); relay != "" {
		sb.WriteString("\n")
		sb.WriteString(relay)
		sb.WriteString("\n")
	}
	for _, d := range sections {
		sb.WriteString("\n")
		sb.WriteString(d)
		sb.WriteString("\n")
	}
	if remaining := len(changes) - maxResponseDiffFiles; len(sections) >= maxResponseDiffFiles && remaining > 0 {
		fmt.Fprintf(sb, "\n… +%d more file(s) (diffs omitted)\n", remaining)
	}
}

// runFormatterOnFiles runs the appropriate source formatter on each changed
// file. Returns the count of successfully formatted files and any warnings.
func runFormatterOnFiles(ctx context.Context, changes []fileChange) (int, []error) {
	formatted := 0
	var errs []error
	for _, c := range changes {
		cmd, ok := formatterCmd(c.path)
		if !ok {
			continue
		}
		out, err := exec.CommandContext(ctx, cmd[0], cmd[1:]...).CombinedOutput() //nolint:gosec // G204: cmd[0] is a hardcoded formatter binary name (gofumpt/gofmt/ruff/black) resolved via LookPath; path arg is workspace-validated
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w: %s", filepath.Base(c.path), err, strings.TrimSpace(string(out))))
			slog.Warn("find_replace: formatter failed", "path", c.path, "err", err)
			continue
		}
		formatted++
	}
	return formatted, errs
}

// formatterCmd returns the command to format path based on its extension.
// Returns (cmd, true) when a formatter is available, (nil, false) otherwise.
func formatterCmd(path string) ([]string, bool) {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".go":
		if _, err := exec.LookPath("gofumpt"); err == nil {
			return []string{"gofumpt", "-w", path}, true
		}
		if _, err := exec.LookPath("gofmt"); err == nil {
			return []string{"gofmt", "-w", path}, true
		}
	case ".py":
		if _, err := exec.LookPath("ruff"); err == nil {
			return []string{"ruff", "format", path}, true
		}
		if _, err := exec.LookPath("black"); err == nil {
			return []string{"black", "--quiet", path}, true
		}
	}
	return nil, false
}
