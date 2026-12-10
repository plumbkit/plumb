package treesitter

import (
	"bytes"

	"github.com/plumbkit/plumb/internal/topology"
)

// maskBareMacroLines blanks, byte for byte, the bare ALL-CAPS macro lines
// (`NS_ASSUME_NONNULL_BEGIN`, `NS_SWIFT_SENDABLE`, `OS_EXPORT`) in a run of
// macro-only lines that ends where an `@` construct starts. The grammar has no
// preprocessor: it reads such a name as the type of a C declaration and
// swallows the `@interface` after it, so one annotation cost a header its
// whole class (gotreesitter 0.59: Apple's NSURL.h fell from 285 symbols to
// 13). A function-like use in the run (`NS_CLASS_AVAILABLE(10_11, 9_0)`,
// `API_AVAILABLE_BEGIN(macos(10.11))`) is kept: the grammar takes that form
// before `@interface`, and blanking it cost more symbols over Apple's headers
// than it saved. Blank and comment lines may sit inside the run (a doc comment
// between `NS_ASSUME_NONNULL_BEGIN` and the first `@protocol` is the common
// shape); any other line ends it unmasked.
//
// Recovery is not monotone, so Extract parses both ways when the mask changed
// anything and keeps the walk with more symbols: over 1,400 Apple headers the
// mask alone recovered many files but cost a few, and taking the better of
// the two cost none. Only files the mask touched pay for
// the second parse.
//
// Masking keeps every offset, line and column, so the nodes still point into
// the real file; only the macro names themselves, which are not symbols, go.
// src is returned as is when nothing matches, the common case.
func maskBareMacroLines(src []byte) []byte {
	if !bytes.Contains(src, []byte("\n@")) {
		return src
	}
	var out []byte
	var bare [][2]int // spans of the pending run's bare macro lines
	inRun := false
	for start := 0; start < len(src); {
		end := bytes.IndexByte(src[start:], '\n')
		if end < 0 {
			end = len(src)
		} else {
			end += start
		}
		line := src[start:end]
		switch t := bytes.TrimSpace(line); {
		case len(t) == 0 || isCommentLine(t):
			// a blank or comment line neither starts nor ends a run
		case isMacroOnlyLine(t):
			inRun = true
			if bytes.IndexByte(t, '(') < 0 {
				bare = append(bare, [2]int{start, end})
			}
		case t[0] == '@' && inRun:
			for _, sp := range bare {
				if out == nil {
					out = bytes.Clone(src)
				}
				blankSpan(out, sp[0], sp[1])
			}
			bare, inRun = bare[:0], false
		default:
			bare, inRun = bare[:0], false
		}
		start = end + 1
	}
	if out == nil {
		return src
	}
	return out
}

// blankSpan turns src[from:to] into spaces, keeping line breaks.
func blankSpan(src []byte, from, to int) {
	for i := from; i < to; i++ {
		if src[i] != '\n' && src[i] != '\r' {
			src[i] = ' '
		}
	}
}

// isMacroOnlyLine: one or more ALL-CAPS identifiers, each optionally followed
// by a parenthesised argument list closed on the same line, at least one of
// them holding an underscore (a macro's shape, not a lone word), and nothing
// else: no semicolon, brace or lower-case word outside the parentheses.
func isMacroOnlyLine(t []byte) bool {
	words, underscore := 0, false
	for i := 0; i < len(t); {
		if t[i] == ' ' || t[i] == '\t' {
			i++
			continue
		}
		if t[i] < 'A' || t[i] > 'Z' {
			return false
		}
		j, u := scanMacroName(t, i)
		underscore = underscore || u
		j, ok := skipArgs(t, j)
		if !ok || j < len(t) && t[j] != ' ' && t[j] != '\t' {
			return false
		}
		words++
		i = j
	}
	return words > 0 && underscore
}

// scanMacroName returns the end of the ALL-CAPS name starting at t[i], and
// whether it holds an underscore.
func scanMacroName(t []byte, i int) (int, bool) {
	underscore := false
	for ; i < len(t); i++ {
		switch c := t[i]; {
		case c == '_':
			underscore = true
		case c >= 'A' && c <= 'Z', c >= '0' && c <= '9':
		default:
			return i, underscore
		}
	}
	return i, underscore
}

// skipArgs skips a parenthesised argument list at t[j], if there is one, and
// reports false when it is not closed on the line.
func skipArgs(t []byte, j int) (int, bool) {
	if j >= len(t) || t[j] != '(' {
		return j, true
	}
	depth := 0
	for ; j < len(t); j++ {
		switch t[j] {
		case '(':
			depth++
		case ')':
			if depth--; depth == 0 {
				return j + 1, true
			}
		}
	}
	return j, false
}

// isCommentLine: a line of a `//` or `/* … */` comment, judged by its start
// (a block comment's inner lines start with `*` by convention).
func isCommentLine(t []byte) bool {
	return bytes.HasPrefix(t, []byte("//")) || bytes.HasPrefix(t, []byte("/*")) || t[0] == '*'
}

// plainFoundMore reports whether the plain walk holds more symbols the masked
// walk lacks than the other way round. A plain symbol named after a masked
// macro does not count: that is the macro misread as a declaration, the very
// thing the mask removes. Nor does any plain-only variable with a macro's name
// (ALL_CAPS_WITH_UNDERSCORE), wherever it sits: typically a line the mask
// kept, such as `API_AVAILABLE(...) NS_SWIFT_SENDABLE` above an interface
// (review of #781).
func plainFoundMore(plain, masked []topology.Node, macros map[string]bool) bool {
	key := func(n topology.Node) string { return string(n.Kind) + "|" + n.Qualified }
	inPlain := make(map[string]bool, len(plain))
	for _, n := range plain {
		inPlain[key(n)] = true
	}
	inMasked := make(map[string]bool, len(masked))
	for _, n := range masked {
		inMasked[key(n)] = true
	}
	plainOnly, maskedOnly := 0, 0
	for _, n := range plain {
		if !inMasked[key(n)] && !macros[n.Name] && !misreadMacro(n) {
			plainOnly++
		}
	}
	for _, n := range masked {
		if !inPlain[key(n)] {
			maskedOnly++
		}
	}
	return plainOnly > maskedOnly
}

// misreadMacro reports a variable whose name has a macro's shape: upper case,
// digits and underscores only, with at least one underscore. Such a name is an
// annotation macro the grammar took for a declarator, not a variable.
func misreadMacro(n topology.Node) bool {
	if n.Kind != topology.KindVariable || n.Name == "" {
		return false
	}
	end, underscore := scanMacroName([]byte(n.Name), 0)
	return end == len(n.Name) && underscore
}

// maskedWords is the identifiers maskBareMacroLines blanked: the runs of
// identifier bytes in src where masked holds spaces instead.
func maskedWords(src, masked []byte) map[string]bool {
	words := map[string]bool{}
	for i := 0; i < len(src); {
		if src[i] == masked[i] || !isIdentByte(src[i]) {
			i++
			continue
		}
		j := i
		for j < len(src) && src[j] != masked[j] && isIdentByte(src[j]) {
			j++
		}
		words[string(src[i:j])] = true
		i = j
	}
	return words
}

func isIdentByte(c byte) bool {
	return c == '_' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9'
}
