package treesitter

import "bytes"

// maskTrailingAttributes blanks, byte for byte, the annotation macros that end
// an Objective-C member declaration:
//
//	@property (readonly) BOOL ready API_DEPRECATED_WITH_REPLACEMENT("x", macos(10.15, 13.0)) API_UNAVAILABLE(tvos);
//
// The grammar has no preprocessor, and after a long annotation it can take the
// declaration for a statement and stop reading the enclosing `@interface` or
// `@protocol` as one: in Apple's MTLDevice.h that one line cost the whole
// protocol, about 130 symbols. Only a function-like invocation of an ALL-CAPS
// name with an underscore is blanked, and only on a line that starts as a
// member declaration (`@property`, a `-`/`+` method, or the next selector part
// of one), or consists of such invocations alone while a declaration is still
// open, so a statement in a method body is left alone. The
// availability macros the grammar reads cleanly (API_AVAILABLE and its
// kin) are kept, as is everything else on the line.
//
// Masking keeps every offset, line and column. src is returned as is when
// nothing matches.
func maskTrailingAttributes(src []byte) []byte {
	var out []byte
	open := false // the declaration on the lines before has not ended
	for start := 0; start < len(src); {
		end := bytes.IndexByte(src[start:], '\n')
		if end < 0 {
			end = len(src)
		} else {
			end += start
		}
		line := src[start:end]
		for _, sp := range trailingAttributeSpans(line, open) {
			if out == nil {
				out = bytes.Clone(src)
			}
			blankSpan(out, start+sp[0], start+sp[1])
		}
		if t := bytes.TrimSpace(line[:codeEnd(line)]); len(t) > 0 && t[0] != '#' && !isCommentLine(t) {
			open = !bytes.HasSuffix(t, []byte(";")) && !bytes.HasSuffix(t, []byte("{")) && !bytes.HasSuffix(t, []byte("}"))
		}
		start = end + 1
	}
	if out == nil {
		return src
	}
	return out
}

// keptAttributes are the availability macros maskTrailingAttributes leaves in
// place.
var keptAttributes = map[string]bool{"API_AVAILABLE": true, "API_DEPRECATED": true, "API_UNAVAILABLE": true}

// trailingAttributeSpans returns the spans of line to blank: the macro
// invocations in the run that ends the declaration before its `;`. open is
// whether the declaration on the lines before is unfinished, which is what
// tells a line of annotations alone from a macro statement.
func trailingAttributeSpans(line []byte, open bool) [][2]int {
	end := declarationEnd(line, open)
	var spans [][2]int
	for end > 0 {
		from, to, name, ok := lastInvocation(line, end)
		if !ok {
			break
		}
		if !keptAttributes[string(name)] {
			spans = append(spans, [2]int{from, to})
		}
		end = from
	}
	return spans
}

// declarationEnd is the index of the `;` that ends the declaration line holds
// the tail of, or 0 when line is not such a tail.
func declarationEnd(line []byte, open bool) int {
	t := bytes.TrimSpace(line)
	if len(t) == 0 || !startsMemberDeclaration(t) && !startsSelectorPart(t) && (!open || !onlyMacroInvocations(t)) {
		return 0
	}
	end := codeEnd(line)
	if end == 0 || line[end-1] != ';' {
		return 0
	}
	return end - 1
}

// lastInvocation is the macro invocation that ends line[:end] once blanks are
// skipped: its first and last byte offsets and its name. A name glued to what
// precedes it (`with:MY_FLAG(1)`) is not an annotation.
func lastInvocation(line []byte, end int) (from, to int, name []byte, ok bool) {
	for end > 0 && (line[end-1] == ' ' || line[end-1] == '\t') {
		end--
	}
	if end == 0 || line[end-1] != ')' {
		return 0, 0, nil, false
	}
	paren := matchingOpen(line, end-1)
	if paren <= 0 {
		return 0, 0, nil, false
	}
	from = paren
	for from > 0 && isIdentByte(line[from-1]) {
		from--
	}
	name = line[from:paren]
	if !isMacroName(name) || from > 0 && line[from-1] != ' ' && line[from-1] != '\t' {
		return 0, 0, nil, false
	}
	return from, end, name, true
}

// startsMemberDeclaration: `@property`, or a method declaration's `-`/`+`
// followed by its parenthesised return type.
func startsMemberDeclaration(t []byte) bool {
	if bytes.HasPrefix(t, []byte("@property")) {
		return true
	}
	if t[0] != '-' && t[0] != '+' {
		return false
	}
	rest := bytes.TrimLeft(t[1:], " \t")
	return len(rest) > 0 && rest[0] == '('
}

// startsSelectorPart: the line of a method declaration that carries on from
// the line before, `error:(NSError **)error API_X(...);`: a selector part, a
// colon and a parenthesised argument type.
func startsSelectorPart(t []byte) bool {
	i := 0
	for i < len(t) && isIdentByte(t[i]) {
		i++
	}
	if i == 0 || i >= len(t) || t[i] != ':' {
		return false
	}
	rest := bytes.TrimLeft(t[i+1:], " \t")
	return len(rest) > 0 && rest[0] == '('
}

// onlyMacroInvocations: a line of ALL-CAPS macro invocations and nothing else,
// the tail of a declaration that ran over several lines.
func onlyMacroInvocations(t []byte) bool {
	t = bytes.TrimSuffix(bytes.TrimSpace(t), []byte(";"))
	return len(t) > 0 && t[0] >= 'A' && t[0] <= 'Z' && isMacroOnlyLine(t) && bytes.IndexByte(t, '(') > 0
}

// codeEnd is the length of line up to its trailing whitespace and `//` comment.
func codeEnd(line []byte) int {
	end, inString := len(line), false
	for i := 0; i < len(line); i++ {
		switch {
		case line[i] == '"' && (i == 0 || line[i-1] != '\\'):
			inString = !inString
		case !inString && line[i] == '/' && i+1 < len(line) && line[i+1] == '/':
			end = i
			i = len(line)
		}
	}
	for end > 0 && (line[end-1] == ' ' || line[end-1] == '\t' || line[end-1] == '\r') {
		end--
	}
	return end
}

// matchingOpen is the index of the `(` that closes at line[at] (a `)`), or -1.
// A quoted string inside the argument list may hold unbalanced parentheses.
func matchingOpen(line []byte, at int) int {
	depth := 0
	for i := at; i >= 0; i-- {
		switch line[i] {
		case ')':
			depth++
		case '(':
			if depth--; depth == 0 {
				return i
			}
		case '"':
			i--
			for i >= 0 && line[i] != '"' {
				i--
			}
		}
	}
	return -1
}

// isMacroName: ALL-CAPS letters, digits and underscores with at least one
// underscore, the shape of an annotation macro rather than a lone word.
func isMacroName(name []byte) bool {
	if len(name) == 0 || name[0] < 'A' || name[0] > 'Z' {
		return false
	}
	end, underscore := scanMacroName(name, 0)
	return end == len(name) && underscore
}
