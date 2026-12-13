package tools

// memory_audit_screen.go — the name checks of `plumb memory audit`: is a symbol
// declared, does a `--flag` still appear, does a `make` target still exist.
//
// They are screens, not a build. A symbol is looked up with a line regex over
// the tracked Go files, so a name made by code generation, declared in another
// language or hidden in an unusual layout reads as undeclared, and a name
// declared in a test file counts as declared. The report says so wherever it
// leans on one.

import (
	"bytes"
	"path"
	"regexp"
	"strings"
)

// maxScreenBytes bounds one file the screens read.
const maxScreenBytes = 1 << 20

var (
	// declLine matches a top-level Go declaration: a function or method (group 1
	// is the receiver type, 2 the name) or a type, var or const (group 3).
	declLine = regexp.MustCompile(`^(?:func\s+(?:\(\s*(?:\w+\s+)?\*?\s*(\w+)(?:\[[^\]]*\])?\s*\)\s*)?(\w+)|(?:type|var|const)\s+(\w+))`)
	// declBlockOpen starts a grouped `const (` / `var (` / `type (` block, whose
	// members are declarations indented by exactly one tab.
	declBlockOpen = regexp.MustCompile(`^(?:type|var|const)\s*\($`)
	blockMember   = regexp.MustCompile(`^\t(\w+)`)

	flagText = regexp.MustCompile(`--[a-z][a-z0-9]*(?:-[a-z0-9]+)*`)
	// flagLiteral is a whole string literal spelled like a flag name; on a line
	// that registers a flag it is the flag's name.
	flagLiteral = regexp.MustCompile(`"([a-z][a-z0-9]*(?:-[a-z0-9]+)*)"`)
	makeRule    = regexp.MustCompile(`^([A-Za-z0-9_./-]+(?:[ \t]+[A-Za-z0-9_./-]+)*)[ \t]*:(?:[^=]|$)`)
)

// auditScreen is what the name checks found, built once for the whole run and
// only from the scans some memory asked for.
type auditScreen struct {
	// decls maps a name asked for (`Foo`, `Recv.Method`) to the Go files that
	// declare it, in sorted order.
	decls map[string][]string
	// referenced holds the asked-for names that no Go file declares but that
	// tracked code still spells out: a library's function, a protocol field, a
	// string. The declaration screen cannot judge such a name, so it is not
	// reported as missing.
	referenced map[string]bool
	flags      map[string]bool
	targets    map[string]bool
}

// screenWants is what the memories' anchors need the screen to look for.
type screenWants struct {
	symbols map[string]bool
	flags   bool
	targets bool
}

// buildScreen reads the tracked files once for everything wanted.
func buildScreen(r *auditRepo, w screenWants) *auditScreen {
	s := &auditScreen{decls: map[string][]string{}, referenced: map[string]bool{}, flags: map[string]bool{}, targets: map[string]bool{}}
	for _, f := range r.files {
		switch {
		case strings.HasSuffix(f, ".go") && (len(w.symbols) > 0 || w.flags):
			if data, ok := r.readAuditFile(f); ok {
				if len(w.symbols) > 0 {
					s.scanDecls(f, data, w.symbols)
				}
				if w.flags {
					s.scanFlagRegistrations(data)
				}
			}
		case w.flags && isFlagTextFile(f):
			if data, ok := r.readAuditFile(f); ok {
				s.addFlagText(data)
			}
		}
		if w.targets && isMakefile(f) {
			if data, ok := r.readAuditFile(f); ok {
				s.scanMakeTargets(data)
			}
		}
	}
	s.markReferenced(r, w.symbols)
	return s
}

// markReferenced finds which of the wanted names that no Go file declares are
// still spelled out as a word in tracked code. A dotted `Recv.Method` is left
// out: finding its two halves apart proves nothing about the pair.
func (s *auditScreen) markReferenced(r *auditRepo, wanted map[string]bool) {
	missing := map[string]bool{}
	for name := range wanted {
		if len(s.decls[name]) == 0 && !strings.Contains(name, ".") {
			missing[name] = true
		}
	}
	if len(missing) == 0 {
		return
	}
	for _, f := range r.files {
		if path.Ext(f) == ".md" {
			continue
		}
		if data, ok := r.readAuditFile(f); ok && !bytes.Contains(data[:min(len(data), 512)], []byte{0}) {
			forEachWord(data, func(word []byte) {
				if missing[string(word)] {
					s.referenced[string(word)] = true
				}
			})
		}
	}
}

// forEachWord calls fn with every identifier-shaped run of bytes in data.
func forEachWord(data []byte, fn func([]byte)) {
	isWord := func(c byte) bool {
		return c == '_' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9'
	}
	for i := 0; i < len(data); {
		if !isWord(data[i]) {
			i++
			continue
		}
		j := i
		for j < len(data) && isWord(data[j]) {
			j++
		}
		fn(data[i:j])
		i = j
	}
}

// scanDecls records the wanted names a Go file declares.
func (s *auditScreen) scanDecls(file string, src []byte, want map[string]bool) {
	record := func(name string) {
		if !want[name] {
			return
		}
		if l := s.decls[name]; len(l) == 0 || l[len(l)-1] != file {
			s.decls[name] = append(l, file)
		}
	}
	inBlock := false
	for line := range bytes.SplitSeq(src, []byte("\n")) {
		switch {
		case len(line) == 0:
		case line[0] == ')':
			inBlock = false
		case line[0] == '\t':
			if m := blockMember.FindSubmatch(line); inBlock && m != nil {
				record(string(m[1]))
			}
		case line[0] == 'f' || line[0] == 't' || line[0] == 'v' || line[0] == 'c':
			inBlock = declBlockOpen.Match(line)
			if m := declLine.FindSubmatch(line); m != nil {
				recordDecl(record, string(m[1]), string(m[2]), string(m[3]))
			}
		}
	}
}

// recordDecl records one declaration: a method under both `Recv.Method` and its
// bare name, anything else under its name.
func recordDecl(record func(string), recv, fn, other string) {
	switch {
	case recv != "":
		record(recv + "." + fn)
		record(fn)
	case fn != "":
		record(fn)
	default:
		record(other)
	}
}

// scanFlagRegistrations records the names a Go file registers as flags: a string
// literal spelled like a flag name on a line that touches a flag set.
func (s *auditScreen) scanFlagRegistrations(src []byte) {
	for line := range bytes.SplitSeq(src, []byte("\n")) {
		if !bytes.Contains(line, []byte("Flags()")) && !bytes.Contains(line, []byte("flag.")) && !bytes.Contains(line, []byte("FlagSet")) {
			continue
		}
		for _, m := range flagLiteral.FindAllSubmatch(line, -1) {
			s.flags["--"+string(m[1])] = true
		}
	}
	s.addFlagText(src)
}

// addFlagText records every `--flag` the text spells out.
func (s *auditScreen) addFlagText(src []byte) {
	for _, m := range flagText.FindAll(src, -1) {
		s.flags[string(m)] = true
	}
}

// scanMakeTargets records the targets a makefile defines.
func (s *auditScreen) scanMakeTargets(src []byte) {
	for line := range bytes.SplitSeq(src, []byte("\n")) {
		m := makeRule.FindSubmatch(line)
		if m == nil {
			continue
		}
		for _, name := range strings.Fields(string(m[1])) {
			s.targets[name] = true
		}
	}
}

// isFlagTextFile reports whether a non-Go file may spell out a flag that is
// really used: a script, a makefile, a CI file or a config. Markdown is
// excluded on purpose: a flag that only the docs still mention is the case the
// audit is looking for.
func isFlagTextFile(f string) bool {
	switch path.Ext(f) {
	case ".sh", ".mk", ".yml", ".yaml", ".toml", ".py":
		return true
	}
	return isMakefile(f) || path.Base(f) == "Dockerfile"
}

func isMakefile(f string) bool {
	base := path.Base(f)
	return base == "Makefile" || base == "makefile" || base == "GNUmakefile" || path.Ext(base) == ".mk"
}
