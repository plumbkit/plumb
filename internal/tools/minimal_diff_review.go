package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/plumbkit/plumb/internal/answer"
	"github.com/plumbkit/plumb/internal/minchange"
	"github.com/plumbkit/plumb/internal/textfmt"
	"github.com/plumbkit/plumb/internal/tokenise"
	"github.com/plumbkit/plumb/internal/topology"
)

// maxReviewDiffBytes bounds the diff text fed to the analyser, so a huge diff
// cannot blow the review's memory or runtime. Findings past the cut are simply
// not seen — the response says so.
const maxReviewDiffBytes = 1 * 1024 * 1024 // 1 MiB

var minimalDiffReviewSchema = json.RawMessage(`{
  "type": "object",
  "properties": {
    "base_ref": {
      "type": "string",
      "description": "Git ref to diff against (default HEAD: uncommitted changes)."
    },
    "files": {
      "type": "array",
      "items": {"type": "string"},
      "description": "Limit the review to these paths; recommended in a shared worktree, to exclude peers' edits."
    },
    "mode": {
      "type": "string",
      "enum": ["changed", "staged"],
      "description": "changed (default: working tree vs base_ref) or staged (index only)."
    },
    "max_findings": {
      "type": "integer",
      "description": "Findings returned (default 20, max 100)."
    },
    "include_suggestions": {
      "type": "boolean",
      "description": "Add a smaller-alternative line per finding (default true)."
    }
  },
  "additionalProperties": false
}`)

// MinimalDiffReview is an advisory diff-review tool: it flags places a change
// may have been over-built. It is read-only and never blocks a write.
//
// Concurrency: Execute is safe for concurrent use.
type MinimalDiffReview struct {
	storeFn   func() *topology.Store
	ws        WorkspaceFn
	guard     BoundaryGuard // rejects a files entry outside the pinned workspace
	contested ContestedFn   // refuses a relative files entry once the pin is contested
}

// NewMinimalDiffReview returns a new MinimalDiffReview tool. storeFn supplies the
// topology store (may return nil when indexing is disabled — the approximate
// checks then degrade and say so).
func NewMinimalDiffReview(storeFn func() *topology.Store) *MinimalDiffReview {
	return &MinimalDiffReview{storeFn: storeFn}
}

// WithWorkspace wires the pinned-workspace accessor, used to locate the git
// repository and to bound the review to the workspace. Nil-safe.
func (t *MinimalDiffReview) WithWorkspace(ws WorkspaceFn) *MinimalDiffReview {
	t.ws = ws
	return t
}

// WithBoundary wires the workspace boundary guard so a files entry pointing
// outside the pinned workspace is refused. Nil-safe.
func (t *MinimalDiffReview) WithBoundary(guard BoundaryGuard) *MinimalDiffReview {
	t.guard = guard
	return t
}

// WithContested wires the connection's contested-pin reporter so a RELATIVE
// files entry is refused once the pin is contested (issue #182). Nil-safe.
func (t *MinimalDiffReview) WithContested(fn ContestedFn) *MinimalDiffReview {
	t.contested = fn
	return t
}

func (*MinimalDiffReview) Name() string                 { return "minimal_diff_review" }
func (*MinimalDiffReview) InputSchema() json.RawMessage { return minimalDiffReviewSchema }
func (*MinimalDiffReview) Description() string {
	return "Review a diff for over-building; findings are hints and NEVER block a write. Deterministic, no LLM: flags a single-use abstraction, a thin forwarding wrapper, a new dependency with a stdlib equivalent, a likely duplicate helper, and a logic change without a test change. A check speaks only with concrete evidence, so silence is NOT proof of minimality. high confidence = proven from the diff; low = leans on the approximate, possibly stale topology index. Diffs the working tree against base_ref (default HEAD)."
}

type minimalDiffReviewArgs struct {
	BaseRef            string   `json:"base_ref"`
	Files              []string `json:"files"`
	Mode               string   `json:"mode"`
	MaxFindings        int      `json:"max_findings"`
	IncludeSuggestions *bool    `json:"include_suggestions"`
}

func (t *MinimalDiffReview) Execute(ctx context.Context, raw json.RawMessage) (string, error) {
	a, err := parseMinimalDiffReviewArgs(raw)
	if err != nil {
		return "", err
	}
	if err := a.validate(); err != nil {
		return "", err
	}
	ws := ""
	if t.ws != nil {
		ws = t.ws(ctx)
	}
	if ws == "" {
		return "", ClassifyPathRefusal(UnattachedWorkspaceError{Path: "minimal_diff_review"})
	}
	// Resolve each files entry once here — gitDiff and untrackedDiffs both need
	// it as a git pathspec, and re-resolving per call site risked drifting out
	// of sync. Doing the boundary check in this same pass also guarantees a
	// files entry outside the workspace is rejected before any git invocation.
	resolvedFiles := make([]string, len(a.Files))
	for i, f := range a.Files {
		resolved, rerr := resolvePath(ctx, f, t.ws, t.contested)
		if rerr != nil {
			return "", fmt.Errorf("minimal_diff_review: %w", rerr)
		}
		if err := t.guard.check(ctx, resolved); err != nil {
			return "", fmt.Errorf("minimal_diff_review: %w", err)
		}
		resolvedFiles[i] = resolved
	}
	repoRoot, gitErr := reviewRepoRoot(ws, resolvedFiles)
	if mixed, ok := errors.AsType[reviewMixedTreesError](gitErr); ok {
		return "", badArgument(mixed)
	}
	if gitErr != nil {
		return notAGitRepoMessage(), nil
	}
	diffText, capped, err := t.gitDiff(ctx, repoRoot, ws, a, resolvedFiles)
	if err != nil {
		return "", err
	}
	report := t.review(ctx, diffText, a, len(capped) > 0)
	return formatReview(report, a, capped, activeTopology(t.storeFn)), nil
}

// notAGitRepoMessage renders the degrade-cleanly response for a workspace that
// is not inside a git working tree, split out (mirroring formatReview /
// writeFinding's small-helper style) instead of an inline literal in Execute.
func notAGitRepoMessage() string {
	return "minimal_diff_review: not a git repository — this tool reviews a git diff, so it has nothing to analyse here.\n" +
		"Run it inside a git working tree (init one with git_init if you intend to track this project)."
}

func parseMinimalDiffReviewArgs(raw json.RawMessage) (minimalDiffReviewArgs, error) {
	var a minimalDiffReviewArgs
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &a); err != nil {
			return a, fmt.Errorf("minimal_diff_review: invalid arguments: %w", err)
		}
	}
	if a.Mode == "" {
		a.Mode = "changed"
	}
	if a.BaseRef == "" {
		a.BaseRef = "HEAD"
	}
	return a, nil
}

func (a *minimalDiffReviewArgs) validate() error {
	if a.Mode != "changed" && a.Mode != "staged" {
		return fmt.Errorf("minimal_diff_review: mode must be \"changed\" or \"staged\", got %q", a.Mode)
	}
	// base_ref sits before the "--" pathspec separator in the git argv, so a
	// dash-leading value would be parsed as a git option (e.g. --output writes
	// a file, --ext-diff runs a command) rather than a revision.
	//
	// This deliberately does not also call git_classify.go's
	// checkGitGlobalFlags/dangerousGitGlobalFlags: every entry in that denylist
	// is itself dash-prefixed, so nothing reaching this point (already past the
	// check below) could ever match it — it would be dead code here. base_ref is
	// also the only free-form token that lands before "--" in the argv (Files
	// goes through resolvePath and the boundary guard, not raw into argv), so a
	// bare leading-dash rejection is sufficient on its own.
	if strings.HasPrefix(a.BaseRef, "-") {
		return fmt.Errorf("minimal_diff_review: base_ref must be a revision, not an option (got %q)", a.BaseRef)
	}
	return nil
}

// gitDiff runs the git diff for the requested scope and returns its text,
// bounded per file and in total (capPerFile), along with the files that bound
// left out. Pathspecs are limited to the requested files,
// or to the workspace root when none are given, so the review never reaches
// changes outside the pinned workspace even when the repo root is an ancestor.
func (t *MinimalDiffReview) gitDiff(ctx context.Context, repoRoot, ws string, a minimalDiffReviewArgs, resolvedFiles []string) (string, []cappedFile, error) {
	argv := []string{"--no-pager", "diff", "--no-color", "-U3"}
	if a.Mode == "staged" {
		argv = append(argv, "--cached")
	}
	argv = append(argv, a.BaseRef, "--")
	if len(resolvedFiles) > 0 {
		argv = append(argv, resolvedFiles...)
	} else {
		argv = append(argv, ws)
	}
	// Hand-rolled exec rather than the shared runGit path (git_exec.go): this
	// needs the raw, byte-exact diff text for minchange.ParseUnifiedDiff, and
	// runGit's postProcessGit step plus its write-tier serialisation machinery
	// are built for the git tool's read-tier command output, not that.
	cmd := gitCommand(ctx, gitReadArgv(argv)...) //nolint:gosec // G204: argv is literals plus a.BaseRef (rejected by validate() when dash-leading, so it cannot become a git option) and pathspecs, which follow the "--" separator
	cmd.Dir = repoRoot
	out, err := cmd.Output()
	if err != nil {
		if exitErr, ok := errors.AsType[*exec.ExitError](err); ok {
			msg := strings.TrimSpace(string(exitErr.Stderr))
			if msg == "" {
				msg = err.Error()
			}
			return "", nil, fmt.Errorf("minimal_diff_review: git diff: %s", msg)
		}
		return "", nil, fmt.Errorf("minimal_diff_review: running git diff: %w", err)
	}
	text := string(out)
	// `git diff` omits untracked files, but a brand-new uncommitted file is
	// exactly where over-building shows up, so synthesise a new-file diff for
	// each untracked file in scope (changed mode only — untracked files are by
	// definition not staged).
	if a.Mode == "changed" && len(text) < maxReviewDiffBytes {
		text += t.untrackedDiffs(ctx, repoRoot, ws, resolvedFiles, maxReviewDiffBytes-len(text))
	}
	text, capped := capPerFile(text, maxReviewFileBytes, maxReviewDiffBytes)
	return text, capped, nil
}

// cappedFile names a file whose diff was left out of the analysis, how big it
// was, and WHY. It is reported rather than dropped silently: a review that
// quietly skipped half the change reads exactly like a review that found
// nothing wrong with it. The why matters too — a file dropped by the global
// backstop may be well under the per-file budget itself; reporting it as "over
// the per-file budget" would be a wrong reason attached to a correct fact.
type cappedFile struct {
	Path         string
	Bytes        int
	GlobalCapped bool // true: dropped by the total-budget backstop, not its own size
}

// capPerFile bounds a diff FILE BY FILE, returning the kept text and the files
// left out.
//
// The global maxReviewDiffBytes cap used to be applied as a byte prefix
// (text[:maxReviewDiffBytes]). git emits a diff in path order, so that did not
// merely bound the work — it let one generated file DECIDE which files were
// reviewed: a `dist/` bundle sorting ahead of the source consumed the whole
// budget, everything after it was cut, and the report said only that a byte
// count had been exceeded. The truncation was silent, positionally biased, and
// could land mid-hunk, so the last file analysed was a fragment.
//
// Capping per file removes the bias without guessing which paths are
// "generated" — this tool refuses to guess that, the same way it refuses to
// guess a project's layout elsewhere. A file over the per-file budget is
// dropped WHOLE, never mid-hunk, so what is analysed is always a complete file
// diff. The global budget stays as a backstop and is likewise spent in whole
// files.
func capPerFile(text string, perFile, total int) (string, []cappedFile) {
	chunks := minchange.SplitByFile(text)
	if len(chunks) == 0 {
		return text, nil
	}
	var kept strings.Builder
	var capped []cappedFile
	for _, c := range chunks {
		switch {
		case len(c.Text) > perFile:
			capped = append(capped, cappedFile{Path: c.Path, Bytes: len(c.Text)})
		case kept.Len()+len(c.Text) > total:
			capped = append(capped, cappedFile{Path: c.Path, Bytes: len(c.Text), GlobalCapped: true})
		default:
			kept.WriteString(c.Text)
		}
	}
	return kept.String(), capped
}

// untrackedDiffs synthesises a new-file unified diff for every untracked,
// non-ignored file in scope, up to budget bytes. It reads each file directly
// (read-only — it never touches the index), so a newly-created but unstaged file
// is still reviewed. Binary and oversized files are skipped.
func (t *MinimalDiffReview) untrackedDiffs(ctx context.Context, repoRoot, ws string, resolvedFiles []string, budget int) string {
	argv := []string{"-C", repoRoot, "ls-files", "--others", "--exclude-standard", "-z", "--"}
	if len(resolvedFiles) > 0 {
		argv = append(argv, resolvedFiles...)
	} else {
		argv = append(argv, ws)
	}
	out, err := gitCommand(ctx, gitReadArgv(argv)...).Output() //nolint:gosec // G204: argv is literals plus workspace-resolved pathspecs, all after the "--" separator
	if err != nil {
		return ""
	}
	var sb strings.Builder
	for rel := range strings.SplitSeq(string(out), "\x00") {
		if rel == "" || sb.Len() >= budget {
			break
		}
		syn := synthesiseNewFileDiff(repoRoot, rel)
		if syn == "" || sb.Len()+len(syn) > budget {
			continue
		}
		sb.WriteString(syn)
	}
	return sb.String()
}

// maxReviewFileBytes caps ONE file's diff, so a single large generated file
// cannot dominate the review budget. It applies to tracked and untracked files
// alike — see capPerFile for why the tracked half needs it.
const maxReviewFileBytes = 128 * 1024

// synthesiseNewFileDiff builds the new-file unified diff ParseUnifiedDiff
// expects for one untracked file, reading its current content. Returns "" for a
// binary, oversized, or unreadable file.
func synthesiseNewFileDiff(repoRoot, rel string) string {
	content, err := os.ReadFile(filepath.Join(repoRoot, rel)) //nolint:gosec // G304: repoRoot is a resolved git root; rel comes from git ls-files, not agent input
	if err != nil || len(content) > maxReviewFileBytes || isProbablyBinary(content) {
		return ""
	}
	var sb strings.Builder
	fmt.Fprintf(&sb, "diff --git a/%s b/%s\n", rel, rel)
	sb.WriteString("new file mode 100644\n")
	if len(content) == 0 {
		// A genuinely empty file has zero lines to add. Real `git diff` emits
		// only this file-creation header with no hunk for an empty added file —
		// mirror that instead of synthesising a phantom "@@ -0,0 +1,1 @@" header
		// with one blank "+" line for a line that does not exist.
		return sb.String()
	}
	fmt.Fprintf(&sb, "--- /dev/null\n+++ b/%s\n", rel)
	lines := strings.Split(strings.TrimSuffix(string(content), "\n"), "\n")
	fmt.Fprintf(&sb, "@@ -0,0 +1,%d @@\n", len(lines))
	for _, ln := range lines {
		sb.WriteString("+")
		sb.WriteString(ln)
		sb.WriteString("\n")
	}
	return sb.String()
}

// isProbablyBinary reports whether content looks binary (contains a NUL in the
// first scanned window), so binary files are skipped rather than mangled.
func isProbablyBinary(content []byte) bool {
	window := content
	if len(window) > 8000 {
		window = window[:8000]
	}
	for _, b := range window {
		if b == 0 {
			return true
		}
	}
	return false
}

// review parses the diff and runs the analyser with topology-backed deps wired
// to this session's store.
func (t *MinimalDiffReview) review(ctx context.Context, diffText string, a minimalDiffReviewArgs, capped bool) minchange.Report {
	diff := minchange.ParseUnifiedDiff(diffText)
	include := true
	if a.IncludeSuggestions != nil {
		include = *a.IncludeSuggestions
	}
	deps := minchange.Deps{}
	if t.storeFn != nil && t.storeFn() != nil {
		deps.CallerCountAt = t.callerCountAt
		deps.SimilarSymbols = t.similarSymbols
	}
	return minchange.Analyse(ctx, diff, deps, minchange.Options{
		MaxFindings:        a.MaxFindings,
		IncludeSuggestions: include,
		ScopedToFiles:      len(a.Files) > 0,
		DiffTruncated:      capped,
	})
}

// callerCountAt returns an approximate count of the uses of one indexed symbol:
// its calling functions, or, when there is one, that function's calls of it
// (singleCallerSites). The path and kind are part of the lookup so a common
// name cannot select a different package; derived edges are admitted only for
// this subject when the call-graph gate accepts it.
func (t *MinimalDiffReview) callerCountAt(ctx context.Context, name, path, kind string) (int, minchange.SymbolRef, bool) {
	store := t.storeFn()
	if store == nil {
		return 0, minchange.SymbolRef{}, false
	}
	if store.Health().Failing {
		// A caller count from a failing index is not evidence of anything,
		// and presenting it at the usual low confidence is precisely the absence answer
		// that misleads. The report's header says the index is failing (formatReview),
		// so withholding the count here hides nothing from the reader.
		return 0, minchange.SymbolRef{}, false
	}
	cands, err := store.ResolveNodes(ctx, name, topology.NodeHint{PathSubstr: path, Kind: kind})
	if err != nil || len(cands) == 0 {
		return 0, minchange.SymbolRef{}, false
	}
	centre := cands[0]
	res, err := store.ImpactFrom(ctx, centre, topology.ImpactOpts{
		Depth:               1,
		MaxNodes:            64,
		MaxBytes:            100000,
		EdgeKinds:           []string{"calls"},
		IncludeDerivedCalls: store.DerivedCallsAdmittedFor(ctx, centre.ID),
	})
	if err != nil || res == nil || res.DependedOnBy == nil {
		return 0, minchange.SymbolRef{}, false
	}
	callers := callableNodes(res.DependedOnBy.Nodes)
	count := len(callers)
	if count == 1 {
		n, site := singleCallerSites(ctx, store, callers[0], name)
		return n, site, true
	}
	return count, minchange.SymbolRef{}, true
}

// callableNodes keeps only nodes that can be a call site (functions, methods,
// tests), filtering out non-call inward neighbours.
func callableNodes(nodes []topology.Node) []topology.Node {
	out := make([]topology.Node, 0, len(nodes))
	for _, n := range nodes {
		switch n.Kind {
		case topology.KindFunction, topology.KindMethod, topology.KindTest:
			out = append(out, n)
		}
	}
	return out
}

// similarSymbols finds indexed free functions in other files whose tokenised
// name is within an edit distance of one of name's tokenised form — a possible
// duplicate. Single-token names are ignored (too generic to flag usefully).
func (t *MinimalDiffReview) similarSymbols(ctx context.Context, name, excludeFile string) []minchange.SymbolRef {
	store := t.storeFn()
	if store == nil {
		return nil
	}
	tok := tokenise.SplitIdentifier(name)
	if len(strings.Fields(tok)) < 2 {
		return nil
	}
	results, err := store.Search(ctx, tok, topology.SearchOpts{Limit: 20})
	if err != nil {
		return nil
	}
	var out []minchange.SymbolRef
	for _, r := range results {
		n := r.Node
		if n.Kind != topology.KindFunction || samePath(n.Path, excludeFile) {
			continue
		}
		if levenshtein(tok, tokenise.SplitIdentifier(n.Name)) > 1 {
			continue
		}
		out = append(out, nodeToSymbolRef(n))
		if len(out) >= 2 {
			break
		}
	}
	return out
}

// samePath reports whether two workspace-relative-ish paths refer to the same
// file, tolerating one being a suffix of the other (absolute vs relative).
func samePath(a, b string) bool {
	a, b = strings.TrimPrefix(a, "./"), strings.TrimPrefix(b, "./")
	return a == b || strings.HasSuffix(a, "/"+b) || strings.HasSuffix(b, "/"+a)
}

func nodeToSymbolRef(n topology.Node) minchange.SymbolRef {
	return minchange.SymbolRef{Name: n.Name, Path: n.Path, Line: n.StartLine, Kind: string(n.Kind)}
}

// maxCappedFilesListed bounds how many dropped-file lines the report spells
// out. The list is not itself budget-bounded (capped is already the tail end
// of a diff walk), so without a cap a diff with hundreds of oversized files
// would turn this note into most of the response.
const maxCappedFilesListed = 10

// writeCappedFiles names the files left out of the analysis, how big they
// were, and WHY. Naming them is the point: the caller can see that the review
// covered their source and skipped a bundle, which the previous "the diff
// exceeded N bytes" note could not tell them — under a byte-prefix cut, the
// files it dropped were whichever ones sorted last.
//
// The reason is per file, not a single blanket line: a file dropped by the
// global backstop (GlobalCapped) can be well under the per-file budget on its
// own — it was pushed out by everything kept before it, not by its own size —
// so reporting every capped file as "over the per-file budget" would attach a
// wrong reason to a correct fact.
func writeCappedFiles(sb *strings.Builder, capped []cappedFile) {
	if len(capped) == 0 {
		return
	}
	fmt.Fprintf(sb, "note: %d %s not analysed:\n",
		len(capped), textfmt.Plural(len(capped), "file", "files"))
	shown := capped
	if len(shown) > maxCappedFilesListed {
		shown = shown[:maxCappedFilesListed]
	}
	for _, c := range shown {
		path := c.Path
		if path == "" {
			path = "(unnamed file)"
		}
		reason := fmt.Sprintf("over the %s per-file budget", textfmt.HumanBytesCompact(maxReviewFileBytes))
		if c.GlobalCapped {
			reason = fmt.Sprintf("dropped by the %s total-diff budget", textfmt.HumanBytesCompact(maxReviewDiffBytes))
		}
		fmt.Fprintf(sb, "        %s (%s) — %s\n", path, textfmt.HumanBytesCompact(c.Bytes), reason)
	}
	if n := len(capped) - len(shown); n > 0 {
		fmt.Fprintf(sb, "        ...and %d more\n", n)
	}
	sb.WriteString("      every other file in scope was reviewed in full.\n")
}

// formatReview renders the report as a bounded, human-readable advisory block.
func formatReview(r minchange.Report, a minimalDiffReviewArgs, capped []cappedFile, store *topology.Store) string {
	var sb strings.Builder
	sb.WriteString("minimal_diff_review — advisory (findings never block writes)\n")
	fmt.Fprintf(&sb, "scope: mode=%s, base_ref=%s, %d file(s) reviewed\n", a.Mode, a.BaseRef, r.FilesReviewed)
	sb.WriteString("source: git diff + topology index. Evidence is asymmetric — silence is not proof a change is minimal.\n")
	// This review's topology-backed evidence is only as good as the index,
	// and the header is where a reader looks before trusting a finding. callerCountAt
	// withholds its counts while the index is failing, so this line is also the reason
	// a caller-count finding is missing rather than merely a caveat.
	if stale := staleIndexSuffixFor(store, time.Now()); stale != "" {
		sb.WriteString(strings.TrimPrefix(stale, " ") + "\n")
	}
	writeCappedFiles(&sb, capped)
	sb.WriteString("\n")

	if len(r.Findings) == 0 {
		sb.WriteString("findings: none — no over-building signals in the reviewed scope.\n")
	} else {
		fmt.Fprintf(&sb, "findings (%d):\n", len(r.Findings))
		for _, f := range r.Findings {
			writeFinding(&sb, f)
		}
	}
	var cut answer.Cut
	if r.Truncated {
		sb.WriteString("\n[truncated: max_findings reached — raise max_findings to see the rest]\n")
		cut = answer.Cut{
			Unit: "findings", Shown: len(r.Findings), Total: len(r.Findings) + 1, TotalIsFloor: true,
			Cause:  "the review stopped at max_findings",
			Regrow: "max_findings=N",
			Narrow: []string{"files", "mode"},
		}
	}

	if len(r.NotChecked) > 0 {
		sb.WriteString("\nnot analysed / limits:\n")
		for _, n := range r.NotChecked {
			fmt.Fprintf(&sb, "  - %s\n", n)
		}
	}
	return withTruncationBanner(strings.TrimRight(sb.String(), "\n"), cut)
}

// writeFinding renders one finding.
func writeFinding(sb *strings.Builder, f minchange.Finding) {
	loc := ""
	if f.File != "" {
		loc = " — " + f.File
		if f.Line > 0 {
			loc += fmt.Sprintf(":%d", f.Line)
		}
	}
	fmt.Fprintf(sb, "  [%s] %s (confidence %s)%s\n",
		strings.ToUpper(string(f.Severity)), f.Kind, f.Confidence, loc)
	fmt.Fprintf(sb, "    why: %s\n", f.Rationale)
	fmt.Fprintf(sb, "    evidence: %s\n", f.Evidence)
	if f.Alternative != "" {
		fmt.Fprintf(sb, "    smaller alternative: %s\n", f.Alternative)
	}
}
