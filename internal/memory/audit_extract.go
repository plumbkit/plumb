package memory

// audit_extract.go — the pure half of `plumb memory audit`: which code things a
// memory's prose names, and which date the memory is taken to describe the code
// as of. Neither reads a file or runs a command, so the CLI's rules for "what
// counts as an anchor" are table-testable without a repository.

import (
	"path"
	"regexp"
	"strings"
	"time"
)

// Candidate is one thing the prose names, before the repository is asked about
// it. A path is always AnchorFile here: only the repository can say whether it
// is a file or a directory, and the audit's result carries the answer.
type Candidate struct {
	Kind AnchorKind
	// Ref is the token as cleaned for lookup: a slash path, an identifier, a
	// `Recv.Method`, a `--flag` or a make target.
	Ref string
	// File is set on a symbol written `path#Symbol`: the file it must be
	// declared in. It is how a memory says which of two declarations it means.
	File string
	// Rooted is set on a bare name written with a leading `./` (`./README.md`):
	// the one at the workspace root, whatever else carries the name. A name with a
	// directory part is not marked; its leading `./` changes nothing about it.
	Rooted bool
	// Dir is set on a path written with a trailing slash (`src/`): a directory,
	// never a file of that name.
	Dir bool
	// Weak marks a token that may not be about this repository: a path whose
	// spelling does not say it is one (`owner/repo`, an extensionless `a/b`), or
	// a flag that is not written as part of a `plumb` command and so may belong
	// to git, gh or any other tool. A weak token that resolves to nothing is not
	// held against its memory.
	Weak bool
}

var (
	inlineCode = regexp.MustCompile("`([^`\n]+)`")
	flagToken  = regexp.MustCompile(`^--[a-z][a-z0-9]*(?:-[a-z0-9]+)*$`)
	identToken = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	lineSuffix = regexp.MustCompile(`:\d+(?:-\d+)?$`)
	// lineAnchor is the `#L12` of a forge link to a line, which is not a symbol.
	lineAnchor = regexp.MustCompile(`^L\d+$`)
	// exportedName is a Go name written like prose naming code: a capital letter,
	// at least one lowercase letter. An all-capitals word (`LSP`, `MCP`) is an
	// acronym or an environment variable, and no Go declaration is named so.
	exportedName = regexp.MustCompile(`^[A-Z][A-Za-z0-9]*[a-z][A-Za-z0-9]*$`)
	// camelName is an unexported Go name: lowercase start, a later capital.
	camelName = regexp.MustCompile(`^[a-z][a-z0-9]*[A-Z][A-Za-z0-9]*$`)
	// methodName is `Recv.Method` with an exported receiver.
	methodName = regexp.MustCompile(`^[A-Z][A-Za-z0-9]*\.[A-Za-z_][A-Za-z0-9_]*$`)
	makeTarget = regexp.MustCompile(`^[a-z][a-z0-9_.-]*$`)
)

// fileExtensions are the extensions that make a bare word in prose a path. The
// list is closed on purpose: `e.g.`, `v1.2.3` and `example.com` must not become
// anchors.
var fileExtensions = map[string]bool{
	"go": true, "md": true, "toml": true, "yaml": true, "yml": true, "json": true,
	"sh": true, "py": true, "ts": true, "tsx": true, "js": true, "jsx": true,
	"svelte": true, "css": true, "html": true, "sql": true, "mod": true, "sum": true,
	"txt": true, "mk": true, "rs": true, "swift": true,
	"kt": true, "java": true, "zig": true, "proto": true,
}

// extensionless are file names that carry no extension and are always paths.
var extensionless = map[string]bool{"Makefile": true, "Dockerfile": true, "Justfile": true}

// makeValueOptions are the `make` options that take their value as the next word.
var makeValueOptions = map[string]bool{"-C": true, "-f": true, "-I": true, "-o": true, "-W": true}

// ExtractCandidates returns what body names, in order of first appearance and
// without duplicates.
//
// Code spans and fenced blocks are strong evidence that a token is code, so
// they are searched for paths, symbols, flags and `make` targets. Plain prose is
// searched only for `--flags` and for words ending in a known file extension:
// a bare `Foo` or `a/b` in a sentence is a word.
func ExtractCandidates(body string) []Candidate {
	ex := &extractor{seen: map[Candidate]bool{}}
	inFence := false
	for line := range strings.SplitSeq(body, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "```") {
			inFence = !inFence
			continue
		}
		if inFence {
			ex.codeText(strings.TrimPrefix(trimmed, "$ "))
			continue
		}
		ex.proseLine(line)
	}
	return ex.out
}

type extractor struct {
	seen map[Candidate]bool
	out  []Candidate
	// plumbCmd is true while reading code that is a `plumb` command line, whose
	// flags are therefore this repository's own.
	plumbCmd bool
}

func (ex *extractor) add(c Candidate) {
	if !ex.seen[c] {
		ex.seen[c] = true
		ex.out = append(ex.out, c)
	}
}

// proseLine reads the inline code spans of a line as code and what is left as prose.
func (ex *extractor) proseLine(line string) {
	last := 0
	var prose strings.Builder
	line = strings.ReplaceAll(line, "](", " ") // a markdown link: keep its target as a word
	for _, m := range inlineCode.FindAllStringSubmatchIndex(line, -1) {
		prose.WriteString(line[last:m[0]])
		prose.WriteByte(' ')
		ex.codeText(line[m[2]:m[3]])
		last = m[1]
	}
	prose.WriteString(line[last:])
	for _, w := range strings.Fields(prose.String()) {
		ex.token(w, false)
	}
}

// codeText reads text known to be code: a `make` command line, or words.
func (ex *extractor) codeText(text string) {
	text = strings.TrimSpace(text)
	ex.plumbCmd = strings.HasPrefix(text, "plumb ")
	defer func() { ex.plumbCmd = false }()
	if strings.HasPrefix(text, "make ") {
		for _, t := range makeTargets(text) {
			ex.add(Candidate{Kind: AnchorMake, Ref: t})
		}
		return
	}
	for _, w := range strings.Fields(text) {
		ex.token(w, true)
	}
}

// token classifies one word. strong is true inside code.
func (ex *extractor) token(word string, strong bool) {
	w := strings.Trim(word, "\"'`,;()[]{}<>!?")
	if !strings.HasSuffix(w, "/..") {
		// Sentence punctuation, but not a `..` segment: `internal/..` is the parent of
		// internal, and must not be read as `internal/`.
		w = strings.TrimRight(w, ".:")
	}
	if strings.HasPrefix(w, "--") {
		name, _, _ := strings.Cut(w, "=")
		if flagToken.MatchString(name) {
			ex.add(Candidate{Kind: AnchorFlag, Ref: name, Weak: !ex.plumbCmd})
		}
		return
	}
	if w == "" || notAnchorable(w) {
		return
	}
	if file, sym, ok := strings.Cut(w, "#"); ok && strong {
		ex.fileAndSymbol(file, sym)
		return
	}
	if p, isPath := asPath(w, strong); isPath {
		ex.add(p.candidate())
		return
	}
	if strong && looksLikeSymbol(w) {
		ex.add(Candidate{Kind: AnchorSymbol, Ref: w})
	}
}

// fileAndSymbol reads a `path#Symbol` token: the file is an anchor on its own,
// and the symbol is tied to it, unless the part after the hash is a line anchor
// (`#L12`) or not a name.
func (ex *extractor) fileAndSymbol(file, sym string) {
	p, isPath := asPath(file, true)
	if !isPath {
		return
	}
	ex.add(p.candidate())
	if identToken.MatchString(sym) && !lineAnchor.MatchString(sym) {
		ex.add(Candidate{Kind: AnchorSymbol, Ref: sym, File: p.ref})
	}
}

// notAnchorable reports whether a word cannot name something in the repository:
// a URL, an absolute or home path, a variable, a glob or placeholder.
func notAnchorable(w string) bool {
	if strings.Contains(w, "://") || strings.ContainsAny(w, "*?<>{}|\\=$@~") {
		return true
	}
	return strings.HasPrefix(w, "/") || strings.HasPrefix(w, "-") || strings.HasPrefix(w, "_") || fileExtensions[strings.TrimPrefix(w, ".")]
}

// pathToken is a word read as a repository-relative slash path.
type pathToken struct {
	ref string
	// weak is true when the spelling alone does not make it a path.
	weak bool
	// rooted and dir are how the word was written: see Candidate.Rooted and Dir.
	rooted, dir bool
}

func (p pathToken) candidate() Candidate {
	return Candidate{Kind: AnchorFile, Ref: p.ref, Weak: p.weak, Rooted: p.rooted, Dir: p.dir}
}

// asPath cleans w as a repository-relative slash path. isPath is false when w is
// not a path.
func asPath(w string, strong bool) (tok pathToken, isPath bool) {
	w = lineSuffix.ReplaceAllString(w, "")
	dotSlash := strings.HasPrefix(w, "./")
	w = strings.TrimPrefix(w, "./")
	if w == "" || hasParentSegment(w) {
		return pathToken{}, false
	}
	trimmed := strings.TrimSuffix(w, "/")
	tok = pathToken{ref: trimmed, dir: trimmed != w, rooted: dotSlash && !strings.Contains(trimmed, "/")}
	hasExt := fileExtensions[strings.TrimPrefix(path.Ext(trimmed), ".")]
	switch {
	case extensionless[trimmed], hasExt:
		return tok, true
	case !strong:
		return pathToken{}, false
	case tok.dir: // a trailing slash says it is a directory
		return tok, true
	case strings.Contains(trimmed, "/") && validSegments(trimmed):
		tok.weak = true
		return tok, true
	}
	return pathToken{}, false
}

// hasParentSegment reports whether p climbs out of the repository with a `..`
// segment, which no repository-relative anchor does.
func hasParentSegment(p string) bool {
	for seg := range strings.SplitSeq(p, "/") {
		if seg == ".." {
			return true
		}
	}
	return false
}

// validSegments reports whether every segment of p is a plausible file name, so
// `a b/c` and `1/2` style fragments are not taken for paths.
func validSegments(p string) bool {
	for seg := range strings.SplitSeq(p, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return false
		}
		for _, r := range seg {
			ok := r == '.' || r == '_' || r == '-' || r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9'
			if !ok {
				return false
			}
		}
	}
	return true
}

// looksLikeSymbol reports whether a code word is spelled like a Go name.
func looksLikeSymbol(w string) bool {
	return exportedName.MatchString(w) || camelName.MatchString(w) || methodName.MatchString(w)
}

// makeTargets returns the targets a `make ...` command line names: the words
// after `make` that are not options, `VAR=value` settings or an option's value,
// up to the first word that is not a target (a redirection, `&&`, a pipe).
func makeTargets(cmd string) []string {
	words := strings.Fields(cmd)
	var out []string
	for i := 1; i < len(words); i++ {
		w := words[i]
		switch {
		case makeValueOptions[w]:
			i++
		case strings.HasPrefix(w, "-"), strings.Contains(w, "="), w[0] >= '0' && w[0] <= '9':
		case makeTarget.MatchString(w):
			out = append(out, w)
		default:
			return out
		}
	}
	return out
}

// The baseline sources, strongest first. A baseline is the date the memory is
// taken to describe the code as of.
const (
	BaselineModified = "metadata.modified"
	BaselineCreated  = "created_at"
	BaselineGit      = "first git commit"
	BaselineMtime    = "file mtime (unreliable)"
	// BaselineNone labels a memory none of whose dates could be used.
	BaselineNone = "no usable date"
)

// Baseline is the date a memory is taken to describe the code as of.
type Baseline struct {
	// At is the date, or the zero time when no source gave a usable one.
	At time.Time
	// Source is the report's label for it: where it came from, and which sources
	// were passed over for lying in the future.
	Source string
	// Weak is true when At is a file modification time, which a checkout or a copy
	// resets. A weak baseline can show a memory is stale but never that it is current.
	Weak bool
}

// ChooseBaseline picks the date a memory describes the code as of: the header's
// `metadata.modified`, else `created_at`, else the first commit that added the
// file (zero when the file is not tracked), else the file's modification time.
//
// A date after now is not a date the memory can have been written on (a typo, a
// clock that was wrong, a copied file), and a baseline in the future would make
// every anchor read as unchanged since it. Such a source is passed over for the
// next one; when every source is in the future the baseline has no date, and the
// audit cannot compare anything with it.
func ChooseBaseline(meta AuditMeta, firstCommit, mtime, now time.Time) Baseline {
	sources := []struct {
		label string
		at    time.Time
		weak  bool
	}{
		{BaselineModified, meta.Modified, false},
		{BaselineCreated, meta.Created, false},
		{BaselineGit, firstCommit.UTC(), false},
		{BaselineMtime, mtime.UTC(), true},
	}
	var future []string
	for _, s := range sources {
		switch {
		case s.at.IsZero():
		case s.at.After(now):
			future = append(future, s.label)
		default:
			return Baseline{At: s.at, Source: s.label + passedOver(future), Weak: s.weak}
		}
	}
	if len(future) == 0 {
		return Baseline{Source: BaselineNone + ": the memory carries no date"}
	}
	return Baseline{Source: BaselineNone + ": " + strings.Join(future, ", ") + " in the future"}
}

// passedOver is the label suffix naming the sources a baseline skipped.
func passedOver(future []string) string {
	if len(future) == 0 {
		return ""
	}
	return " (" + strings.Join(future, ", ") + " in the future, ignored)"
}

// Raise lifts the baseline to a floor (`--since`), reporting whether it did. A
// zero floor changes nothing, and neither does a baseline with no date: the floor
// says which changes to count, not when the memory was written, so it cannot
// stand in for a date the memory lacks. A weak baseline stays weak.
func (b Baseline) Raise(floor time.Time) (Baseline, bool) {
	if b.At.IsZero() || floor.IsZero() || !floor.After(b.At) {
		return b, false
	}
	b.At, b.Source = floor, b.Source+"; raised to --since"
	return b, true
}

// Doubt says why a memory with this baseline cannot be reported ok, or is empty
// when it can. Suspect, unresolved and ambiguous do not depend on the date and
// are unaffected.
func (b Baseline) Doubt() string {
	switch {
	case b.At.IsZero():
		// Source already starts "no usable date: "; the reason says it once.
		return "the memory has no usable date (" + strings.TrimPrefix(b.Source, BaselineNone+": ") + "), so no change can be compared with it"
	case b.Weak:
		return "the memory has no date of its own and its file modification time is unreliable, so \"unchanged since\" proves nothing"
	}
	return ""
}
