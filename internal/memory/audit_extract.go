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
	w := strings.TrimRight(strings.Trim(word, "\"'`,;()[]{}<>!?"), ".:")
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
	if p, weak, isPath := asPath(w, strong); isPath {
		ex.add(Candidate{Kind: AnchorFile, Ref: p, Weak: weak})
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
	p, weak, isPath := asPath(file, true)
	if !isPath {
		return
	}
	ex.add(Candidate{Kind: AnchorFile, Ref: p, Weak: weak})
	if identToken.MatchString(sym) && !lineAnchor.MatchString(sym) {
		ex.add(Candidate{Kind: AnchorSymbol, Ref: sym, File: p})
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

// asPath cleans w as a repository-relative slash path. weak is true when the
// spelling alone does not make it one. isPath is false when it is not a path.
func asPath(w string, strong bool) (cleaned string, weak, isPath bool) {
	w = lineSuffix.ReplaceAllString(w, "")
	w = strings.TrimPrefix(w, "./")
	if w == "" || hasParentSegment(w) {
		return "", false, false
	}
	trimmed := strings.TrimSuffix(w, "/")
	hasExt := fileExtensions[strings.TrimPrefix(path.Ext(trimmed), ".")]
	switch {
	case extensionless[trimmed]:
		return trimmed, false, true
	case hasExt:
		return trimmed, false, true
	case !strong:
		return "", false, false
	case trimmed != w: // a trailing slash says it is a directory
		return trimmed, false, true
	case strings.Contains(trimmed, "/") && validSegments(trimmed):
		return trimmed, true, true
	}
	return "", false, false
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
)

// ChooseBaseline picks the date a memory describes the code as of, and says
// where it came from: the header's `metadata.modified`, else `created_at`, else
// the first commit that added the file (zero when the file is not tracked), else
// the file's modification time, which a checkout or a copy resets, so it is
// labelled unreliable.
func ChooseBaseline(meta AuditMeta, firstCommit, mtime time.Time) (time.Time, string) {
	switch {
	case !meta.Modified.IsZero():
		return meta.Modified, BaselineModified
	case !meta.Created.IsZero():
		return meta.Created, BaselineCreated
	case !firstCommit.IsZero():
		return firstCommit.UTC(), BaselineGit
	}
	return mtime.UTC(), BaselineMtime
}

// RaiseBaseline lifts a baseline to a floor (`--since`), reporting whether it
// did. A zero floor changes nothing.
func RaiseBaseline(baseline, floor time.Time) (time.Time, bool) {
	if floor.IsZero() || !floor.After(baseline) {
		return baseline, false
	}
	return floor, true
}
