package tools

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/plumbkit/plumb/internal/answer"
)

var readFileSchema = json.RawMessage(`{
  "type": "object",
  "properties": {
    "file_path": {
      "type": "string",
      "description": "File: absolute path, file:// URI, or workspace-relative."
    },
    "start_line": {
      "type": "integer",
      "description": "First line, 1-based inclusive (default 1).",
      "minimum": 1
    },
    "end_line": {
      "type": "integer",
      "description": "Last line, 1-based inclusive (default: end of file).",
      "minimum": 1
    },
    "offset": {
      "type": "integer",
      "description": "Alias for start_line (start_line wins).",
      "minimum": 1
    },
    "limit": {
      "type": "integer",
      "description": "Number of lines from the first line. Not with end_line or pattern.",
      "minimum": 1
    },
    "pattern": {
      "type": "string",
      "description": "Search the whole file instead of windowing: returns matching lines with line numbers. Literal unless use_regex. Narrow with start_line/end_line; not with limit."
    },
    "use_regex": {
      "type": "boolean",
      "description": "Treat pattern as Go RE2. Omitted: literal, retried as RE2 if that finds nothing; false: literal only."
    },
    "case_sensitive": {
      "type": "boolean",
      "description": "Default smart-case (insensitive when pattern is all lowercase); false forces insensitive."
    },
    "context_lines": {
      "type": "integer",
      "description": "Context lines around each match (default 0).",
      "minimum": 0,
      "maximum": 50
    },
    "max_matches": {
      "type": "integer",
      "description": "Matching lines returned (default 200; truncation is labelled).",
      "minimum": 1,
      "maximum": 2000
    }
  },
  "required": ["file_path"],
  "additionalProperties": false
}`)

const maxReadFileBytes = 200 * 1024 // 200 KiB

// ReadFile reads a file and returns its contents as text.
// Supports line-range slicing for large files (streamed — only the requested
// lines are read into memory).
//
// Output begins with a header line carrying the file's mtime and SHA-256:
//
//	# plumb-read mtime=2026-05-11T13:46:38.895137000+10:00 sha256=3a7bd3e2…
//
// Subsequent edit_file calls may pass either value as expected_mtime or
// expected_sha to guard against concurrent modifications. The header is
// followed by a blank line, then the content (or selected line range). Each
// content line is prefixed with a display-only 1-based file line-number gutter
// ("<n>\t…", the cat -n convention); the gutter is not part of the file and
// must be stripped before a line is used as an edit_file old_string.
// sha256 is computed over the full file, not the sliced excerpt.
//
// If a non-nil ReadTracker is supplied, every successful read records the
// observed mtime so edit_file's strict mode can verify the agent did read
// the file before editing it.
//
// Concurrency: Execute is safe for concurrent use.
type ReadFile struct {
	tracker      *ReadTracker                            // may be nil; strict-mode tracking disabled when nil
	writes       *WriteTracker                           // may be nil; powers the concurrent-edit-on-read warning
	readsFor     func(ctx context.Context) *ReadTracker  // per-agent resolver; overrides tracker
	writesFor    func(ctx context.Context) *WriteTracker // per-agent resolver; overrides writes
	guard        BoundaryGuard
	clientNameFn func() string                                 // may be nil; gates the edit-lane hint to conflict-prone clients
	outsideFn    func(ctx context.Context, path string) string // may be nil; returns the CALLER's root label when the path is outside its workspace
	outlineFn    func(string) bool                             // may be nil; reports whether the path has a structural engine (file_outline is worthwhile)
	ws           WorkspaceFn                                   // may be nil; anchors a workspace-relative file_path to the pinned root
	contested    ContestedFn                                   // may be nil; refuses a relative file_path once the connection's pin is contested
	changeSetFor ChangeSetCallerFn                             // may be nil; shows the caller its own draft of a file it has staged
}

func NewReadFile(tracker *ReadTracker) *ReadFile { return &ReadFile{tracker: tracker} }

// WithWrites wires the per-session WriteTracker so read_file can warn when a
// file changed on disk since plumb last wrote it this session (a concurrent
// peer/external edit). Nil-safe; without it no concurrent-edit warning is shown.
func (t *ReadFile) WithWrites(w *WriteTracker) *ReadFile {
	t.writes = w
	return t
}

// WithReadsFor wires a per-call ReadTracker resolver: on a shared
// connection each logical agent records its reads against its own tracker. The
// resolver takes precedence over the tracker passed to NewReadFile.
func (t *ReadFile) WithReadsFor(fn func(ctx context.Context) *ReadTracker) *ReadFile {
	t.readsFor = fn
	return t
}

// WithWritesFor is the WriteTracker counterpart of WithReadsFor.
func (t *ReadFile) WithWritesFor(fn func(ctx context.Context) *WriteTracker) *ReadFile {
	t.writesFor = fn
	return t
}

// ReadDeps implements readRecordingTool (see read_deps.go).
func (t *ReadFile) ReadDeps() (tracker, readsFor, writes, client bool) {
	return t.tracker != nil, t.readsFor != nil, t.writes != nil, t.clientNameFn != nil
}

// readTracker resolves the ReadTracker for this call: the per-logical-agent
// tracker (readsFor) on a shared connection, else the connection-level tracker.
func (t *ReadFile) readTracker(ctx context.Context) *ReadTracker {
	if t.readsFor != nil {
		if r := t.readsFor(ctx); r != nil {
			return r
		}
	}
	return t.tracker
}

// writeTracker resolves the WriteTracker for this call.
func (t *ReadFile) writeTracker(ctx context.Context) *WriteTracker {
	if t.writesFor != nil {
		if w := t.writesFor(ctx); w != nil {
			return w
		}
	}
	return t.writes
}

// concurrentEditNote returns a one-line warning when plumb wrote this file
// earlier in the session and its on-disk mtime has since advanced — i.e. a peer
// or external process edited it after plumb's write. Returns "" otherwise.
func (t *ReadFile) concurrentEditNote(ctx context.Context, fpath string, mtime time.Time) string {
	recorded, ok := t.writeTracker(ctx).WroteMtime(fpath)
	if !ok || recorded == 0 || mtime.UnixNano() <= recorded {
		return ""
	}
	return "# plumb-warn: changed on disk since plumb last wrote it this session — a peer or external process may have edited it; this read reflects the new content\n"
}

func (t *ReadFile) WithBoundary(guard BoundaryGuard) *ReadFile {
	t.guard = guard
	return t
}

// WithWorkspace wires the pinned-workspace accessor so a relative file_path is
// resolved against the workspace root rather than the daemon's working
// directory. Nil-safe (a relative path then stays relative and the boundary
// check rejects it).
func (t *ReadFile) WithWorkspace(ws WorkspaceFn) *ReadFile {
	t.ws = ws
	return t
}

// WithClient wires the MCP client-name accessor so read_file can append the
// edit-lane hint only for clients whose native Edit tool conflicts with plumb's
// read-state (see edit_lane.go). Nil-safe; without it no hint is emitted.
func (t *ReadFile) WithClient(fn func() string) *ReadFile {
	t.clientNameFn = fn
	return t
}

// WithOutsideLabel wires an accessor that, given the caller's context and a
// resolved path, returns the allowed-root label when the path lies outside the
// CALLER's workspace (a read-only dependency or configured read root), or ""
// when inside it. It takes the context because the roots a path is judged
// against are the calling agent's own, not the connection's. read_file uses it
// to annotate out-of-workspace reads so the agent knows the content is not
// editable. Nil-safe.
func (t *ReadFile) WithOutsideLabel(fn func(ctx context.Context, path string) string) *ReadFile {
	t.outsideFn = fn
	return t
}

func (t *ReadFile) outsideLabel(ctx context.Context, path string) string {
	if t.outsideFn == nil {
		return ""
	}
	return t.outsideFn(ctx, path)
}

// WithOutlineHint wires an accessor reporting whether path has a structural
// engine (Go AST, tree-sitter, including Markdown/config) so a one-call
// file_outline would return a useful map. read_file uses it to gate the
// large-read nudge — a suggestion to call file_outline on a big structured file
// is only helpful when there is structure to outline. Nil-safe (no nudge).
func (t *ReadFile) WithOutlineHint(fn func(string) bool) *ReadFile {
	t.outlineFn = fn
	return t
}

func (t *ReadFile) outlineSupported(path string) bool {
	return t.outlineFn != nil && t.outlineFn(path)
}

func (t *ReadFile) Name() string                 { return "read_file" }
func (t *ReadFile) InputSchema() json.RawMessage { return readFileSchema }
func (t *ReadFile) Description() string {
	return "Read a text file, or a 1-based line window of it. Lines carry a display-only '<n>\\t' gutter; strip it before reusing a line as an old_string. Binary files are refused; output is capped at 200 KiB. The header's mtime and sha256 go back to edit_file as expected_mtime/expected_sha. pattern searches within the file instead, so an over-cap file stays searchable."
}

type readFileArgs struct {
	Path          string `json:"file_path"`
	StartLine     *int   `json:"start_line"`
	EndLine       *int   `json:"end_line"`
	Offset        *int   `json:"offset"`
	Limit         *int   `json:"limit"`
	Pattern       string `json:"pattern"`
	UseRegex      *bool  `json:"use_regex"` // nil = omitted; see useRegexOn
	CaseSensitive *bool  `json:"case_sensitive"`
	ContextLines  int    `json:"context_lines"`
	MaxMatches    int    `json:"max_matches"`
}

// ExecTimeoutBounded opts read_file into the dispatcher's tool-execution
// deadline: a blocking stat/open on a stalled mount fails fast instead of
// hanging the call to the client's own timeout. See mcp.ExecTimeoutBounded.
func (*ReadFile) ExecTimeoutBounded() {}

func (t *ReadFile) Execute(ctx context.Context, raw json.RawMessage) (string, error) {
	var a readFileArgs
	if err := json.Unmarshal(raw, &a); err != nil {
		return "", fmt.Errorf("read_file: invalid arguments: %w", err)
	}
	if a.Path == "" {
		return "", badArgument(errors.New("read_file: file_path is required"))
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}

	// Accept absolute paths, file:// URIs, and workspace-relative paths.
	fpath, err := resolvePath(ctx, a.Path, t.ws, t.contested)
	if err != nil {
		return "", fmt.Errorf("read_file: %w", err)
	}
	if err := t.guard.check(ctx, fpath); err != nil {
		return "", fmt.Errorf("read_file: %w", err)
	}
	if t.changeSetFor != nil {
		draft, set, err := StagedCopy(t.changeSetFor(ctx), fpath)
		if err != nil {
			return "", fmt.Errorf("read_file: %w", err)
		}
		if draft != "" {
			return t.readDraft(ctx, fpath, draft, set, a)
		}
	}
	return t.read(ctx, fpath, a)
}

// read answers for the file at fpath, already resolved and allowed.
func (t *ReadFile) read(ctx context.Context, fpath string, a readFileArgs) (string, error) {
	info, err := os.Stat(fpath)
	if err != nil {
		return "", fmt.Errorf("read_file: %w", err)
	}
	if info.IsDir() {
		return "", badArgument(fmt.Errorf("read_file: %q is a directory — use find_files to browse directories", fpath))
	}
	mtime := info.ModTime()
	concurrentNote := t.concurrentEditNote(ctx, fpath, mtime)

	// Search mode: pattern locates matching lines within the file (streamed
	// line-by-line, so an over-cap file stays searchable) instead of returning a
	// positional window.
	if a.Pattern != "" {
		return t.searchWithinFile(ctx, fpath, concurrentNote, a)
	}

	body, snap, err := readFileBody(fpath, a)
	if err != nil {
		return "", err
	}
	// The recorded and printed version is the one the body was read from (see
	// read_snapshot.go), not the stat above, which only served the checks before it.
	t.readTracker(ctx).Record(fpath, snap.mtime, snap.sha)

	firstLine := firstWindowLine(body.start)
	largeNote := t.largeReadNote(fpath, len(body.content), !body.cut.IsZero(), body.ranged)
	if !body.ranged && body.cut.IsZero() {
		// Whole-file reads only: a slice's line numbers and half-hunks would mislead.
		largeNote += conflictReadNote(body.content)
	}
	return t.formatOutput(snap, body.content, firstLine, body.hasLines, body.cut, t.outsideLabel(ctx, fpath), concurrentNote, largeNote), nil
}

// readBody is the decoded result of reading (a slice of) a file.
type readBody struct {
	content  string
	hasLines bool       // real content vs an "(no lines in range …)" placeholder
	cut      answer.Cut // set when the body hit the 200 KiB hard cap; zero otherwise
	ranged   bool       // a start_line/end_line/offset/limit window was requested
	start    *int       // resolved first line (nil ⇒ from line 1)
}

// readFileBody opens fpath, rejects binaries, applies the optional line window,
// and caps the result at maxReadFileBytes. Extracted from Execute so the
// orchestrator stays under the complexity bound.
func readFileBody(fpath string, a readFileArgs) (readBody, fileSnapshot, error) {
	start, end, err := resolveLineWindow(a)
	if err != nil {
		return readBody{}, fileSnapshot{}, fmt.Errorf("read_file: %w", err)
	}
	var content string
	var hasLines bool
	snap, err := readSnapshot(fpath, func(r io.Reader) error {
		// Sniff up to binarySniffBytes for null bytes. We hand the prefix bytes
		// back into the read path via io.MultiReader so no Seek is needed — Seek
		// fails on pipes/devices and is wasted work on regular files.
		sniff := make([]byte, binarySniffBytes)
		n, _ := io.ReadFull(r, sniff)
		sniff = sniff[:n]
		if bytes.IndexByte(sniff, 0) >= 0 {
			return fmt.Errorf("%q appears to be a binary file", fpath)
		}
		var rerr error
		content, hasLines, rerr = readContentMaybeRanged(io.MultiReader(bytes.NewReader(sniff), r), start, end)
		return rerr
	})
	if err != nil {
		return readBody{}, fileSnapshot{}, fmt.Errorf("read_file: %w", err)
	}

	var cut answer.Cut
	if len(content) > maxReadFileBytes {
		cut = readCut(content, firstWindowLine(start))
		content = content[:cut.ShownBytes]
	}
	return readBody{content: content, hasLines: hasLines, cut: cut, ranged: start != nil || end != nil, start: start}, snap, nil
}

// largeReadFileThreshold is the whole-file body size above which read_file
// nudges toward file_outline. Well below the 200 KiB hard cap but above a
// typical client's comfortable token budget for a single file, so the agent is
// pointed at the structural map before its own context cap (which plumb cannot
// see) forces a spill. 32 KiB ≈ 8k–10k tokens.
const largeReadFileThreshold = 32 * 1024

// largeReadNote returns a one-line nudge toward file_outline when an unranged,
// non-truncated read returns a large body for a structurally-known file. It is
// suppressed for ranged reads (the agent is already slicing), truncated reads
// (the truncation note already names file_outline), and paths with no
// structural engine (nothing useful to outline). Returns "" otherwise.
func (t *ReadFile) largeReadNote(path string, size int, truncated, ranged bool) string {
	if truncated || ranged || size <= largeReadFileThreshold || !t.outlineSupported(path) {
		return ""
	}
	return fmt.Sprintf("# plumb-note: large file (%d KiB) — file_outline returns its structure "+
		"in ~200 tokens (symbols/sections, no bodies); read_file with start_line/end_line reads a slice\n", size/1024)
}

// formatOutput assembles the read_file response: the plumb-read header line
// (mtime + optional sha + indent), an optional edit-lane hint line for clients
// whose native Edit tool conflicts with plumb's read-state, a blank separator,
// then the (possibly truncated) content.
func (t *ReadFile) formatOutput(snap fileSnapshot, content string, firstLine int, number bool, cut answer.Cut, outsideLabel, concurrentNote, largeNote string) string {
	var sb strings.Builder
	mtimeStr := snap.mtime.Format(time.RFC3339Nano)
	baseline := snap.size
	// lines/chars describe the body actually returned (a ranged read reflects the
	// slice), and lines says how long the file is when the body is only a window of
	// it. chars is rune count, not bytes — context-window limits are
	// character-denominated and bytes mislead for any non-ASCII text
	// (from dogfooding feedback). baseline is the whole-file byte size, so
	// the savings scorer can value a ranged read against the cost of reading it all.
	lines, chars := linesField(displayLineCount(content), snap.lines), utf8.RuneCountInString(content)
	sb.WriteString(readHeader(mtimeStr, snap.sha, classifyIndent(content), lines, chars, baseline))
	// Ahead of every other note: it qualifies the lines/chars just printed. Those
	// describe what was RETURNED, while baseline is the real file size, and a
	// reader who does not know the body was cut will read them as the file's.
	// The trailing marker stays; this is the copy that gets seen. The banner is the
	// second line, not the first: the savings scorer reads the plumb-read header
	// for its baseline.
	truncated := !cut.IsZero()
	if truncated {
		sb.WriteString(answer.Lead(cut))
		fmt.Fprintf(&sb, "\n# plumb-note: lines/chars above count the returned slice; baseline=%d is the whole file. "+
			"file_outline gives the whole structure.\n", baseline)
	}
	if concurrentNote != "" {
		sb.WriteString(concurrentNote)
	}
	if largeNote != "" {
		sb.WriteString(largeNote)
	}
	if outsideLabel != "" {
		fmt.Fprintf(&sb, "# plumb-note: read-only — outside the workspace (%s); not editable\n", outsideLabel)
	}
	// For clients whose native Edit tool conflicts with plumb's read-state
	// tracking, append a copy-paste-ready pointer to edit_file at the exact
	// moment the agent is about to act on what it just read. Suppressed for
	// out-of-workspace reads — those files are not editable, so an edit hint
	// would contradict the read-only note above.
	if outsideLabel == "" && clientHasNativeEditConflict(t.clientNameFn) {
		sb.WriteString(nativeEditReadHint(mtimeStr))
	}
	sb.WriteByte('\n')
	if number {
		content = withLineGutter(content, firstLine)
	}
	sb.WriteString(content)
	if truncated {
		sb.WriteString("\n… (output truncated at 200 KiB — use start_line/end_line to read specific sections, " +
			"or file_outline for a one-call structural map of the whole file: symbols/sections without the body)")
	}
	return sb.String()
}

// resolveLineWindow reconciles plumb's absolute start_line/end_line range with
// Claude Code's native offset/limit window into the (start, end) pair
// readContentMaybeRanged expects. offset is a synonym for start_line (start_line
// wins when both are given); limit — "N lines from the first line" — is
// translated to an absolute end_line and is mutually exclusive with end_line.
func resolveLineWindow(a readFileArgs) (start, end *int, err error) {
	start = a.StartLine
	if start == nil {
		start = a.Offset
	}
	if a.Limit == nil {
		return start, a.EndLine, nil
	}
	if a.EndLine != nil {
		return nil, nil, errors.New("specify end_line or limit, not both")
	}
	if *a.Limit < 1 {
		return nil, nil, errors.New("limit must be >= 1")
	}
	s := 1
	if start != nil {
		s = *start
	}
	e := s + *a.Limit - 1
	return &s, &e, nil
}

// classifyIndent inspects the leading whitespace of each non-empty line in
// content and returns one of "tabs", "spaces", "mixed", or "none". The
// classification is over the body actually returned (so a line-ranged read
// reflects the slice the agent received). It exists so clients that render
// tabs as visual spaces don't leave the agent guessing what character to
// use when authoring old_str.
func classifyIndent(content string) string {
	sawTab, sawSpace := false, false
	for line := range strings.SplitSeq(content, "\n") {
		if len(line) == 0 {
			continue
		}
		switch line[0] {
		case '\t':
			sawTab = true
		case ' ':
			sawSpace = true
		}
		if sawTab && sawSpace {
			return "mixed"
		}
	}
	switch {
	case sawTab:
		return "tabs"
	case sawSpace:
		return "spaces"
	default:
		return "none"
	}
}

// readContentMaybeRanged reads either the whole stream or just the requested
// 1-based [startLine, endLine] range. When a range is given we use a bufio
// Scanner that stops at endLine — so a 50MB file with a 100-line range only
// reads ~100 lines, not the whole file.
// The bool return reports whether the string is real file content (true) versus
// an "(no lines in range …)" placeholder (false); only real content gets the
// display line-number gutter.
func readContentMaybeRanged(src io.Reader, startLine, endLine *int) (string, bool, error) {
	if startLine == nil && endLine == nil {
		data, err := io.ReadAll(src)
		if err != nil {
			return "", false, err
		}
		return string(data), true, nil
	}
	start, end := resolveReadRange(startLine, endLine)
	if end >= 0 && start > end {
		return fmt.Sprintf("(no lines in range %d–%d)", start, end), false, nil
	}
	return readLineRange(src, start, end)
}

// withLineGutter prefixes each line of content with its 1-based file line
// number, right-aligned and tab-separated — the cat -n convention Claude Code's
// native Read uses, so agents already strip it for str_replace. firstLine is
// the file line number of content's first line (1 for a whole-file read; the
// range start for a sliced read). The gutter is display-only: callers strip the
// leading "<n>\t" before using a line as an edit_file/find_replace old_string.
func withLineGutter(content string, firstLine int) string {
	if content == "" {
		return content
	}
	trailingNL := strings.HasSuffix(content, "\n")
	body := content
	if trailingNL {
		body = body[:len(body)-1]
	}
	lines := strings.Split(body, "\n")
	width := len(strconv.Itoa(firstLine + len(lines) - 1))
	var sb strings.Builder
	sb.Grow(len(content) + len(lines)*(width+1))
	for i, line := range lines {
		if i > 0 {
			sb.WriteByte('\n')
		}
		fmt.Fprintf(&sb, "%*d\t%s", width, firstLine+i, line)
	}
	if trailingNL {
		sb.WriteByte('\n')
	}
	return sb.String()
}

func resolveReadRange(startLine, endLine *int) (start, end int) {
	start = 1
	if startLine != nil && *startLine > 1 {
		start = *startLine
	}
	end = -1 // -1 means unbounded
	if endLine != nil {
		end = *endLine
	}
	return start, end
}

func readLineRange(src io.Reader, start, end int) (string, bool, error) {
	scanner := bufio.NewScanner(src)
	scanner.Buffer(make([]byte, 64*1024), 4*1024*1024) // up to 4 MiB per line
	var sb strings.Builder
	lineNo := 0
	// Every line is written WITH its terminator. Joining with separators made a
	// blank line at either edge of the window ambiguous: a leading one vanished
	// (every later line numbered one too low, so a range edit hit the wrong
	// lines) and a trailing one read as the last line's terminator.
	for scanner.Scan() {
		lineNo++
		if lineNo < start {
			continue
		}
		if end >= 0 && lineNo > end {
			break
		}
		sb.WriteString(scanner.Text())
		sb.WriteByte('\n')
	}
	if err := scanner.Err(); err != nil {
		return "", false, err
	}
	if lineNo < start {
		endLabel := strconv.Itoa(end)
		if end < 0 {
			endLabel = "EOF"
		}
		return fmt.Sprintf("(no lines in range %d–%s; file has %d lines)", start, endLabel, lineNo), false, nil
	}
	return sb.String(), true, nil
}
