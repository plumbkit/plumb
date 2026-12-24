package treesitter

import (
	"bytes"
	"slices"
	"strings"

	tsg "github.com/odvcencio/gotreesitter"

	"github.com/plumbkit/plumb/internal/topology"
)

// c_recover.go — declarations the C grammar reaches only through an error.
//
// The grammar parses the text as written, before the preprocessor, and ordinary
// C is often not balanced until then: an `#ifdef` that opens a brace in both of
// its branches, a macro that stands for a whole statement. One such line leaves
// the parser a level too deep for the rest of the file, and what follows arrives
// inside an ERROR node or inside the body of the function that held the line.
// Those later functions still parse, each as a typed node, so they are taken
// from there; of the function that held the line only the header may be left, as
// loose tokens, and it is put together from those.

// recoverUnder records the file-scope declarations found anywhere beneath n.
func (w *cWalk) recoverUnder(n *tsg.Node) {
	w.eachFileScope(n, w.top)
}

// eachFileScope calls fn for the outermost declarations beneath n that sit at
// file scope in the source, and records the loose function headers among them.
//
// Depth in a damaged tree says nothing about scope, so the column decides: a
// declaration that starts its line is at file scope, and one that is indented is
// a local, a member, or a statement misread as a declaration.
func (w *cWalk) eachFileScope(n *tsg.Node, fn func(*tsg.Node)) {
	kids := n.Children()
	for i, c := range kids {
		switch {
		case w.isFileScope(c):
			fn(c)
		case !w.addLoose(kids, i):
			w.eachFileScope(c, fn)
		}
	}
}

func (w *cWalk) isFileScope(n *tsg.Node) bool {
	if n.StartPoint().Column != 0 {
		return false
	}
	switch n.Type(w.lang) {
	case "function_definition", "type_definition", "declaration":
		return true
	case "struct_specifier", "union_specifier", "enum_specifier":
		// Without a body it is the return type of a definition whose
		// declarator the error split off, not a type declared here.
		return childByType(n, "field_declaration_list", w.lang) != nil ||
			childByType(n, "enumerator_list", w.lang) != nil
	case "preproc_include", "preproc_def", "preproc_function_def":
		return true
	}
	return false
}

// addSwallowed records the definitions that a function read past its own end
// has taken into its body.
//
// A preprocessor line or a plain declaration in column 0 does occur inside a
// body, so those are not evidence of a function that ran on.
func (w *cWalk) addSwallowed(n *tsg.Node, idx int64) {
	if !n.HasError() {
		return
	}
	ranOn := false
	w.eachFileScope(n, func(c *tsg.Node) {
		if t := c.Type(w.lang); t != "declaration" && !strings.HasPrefix(t, "preproc_") {
			ranOn = true
		} else if !ranOn {
			return
		}
		w.top(c)
	})
	// The function ends at its first closing brace, unless that only closes a
	// block written in column 0. One that the parser ends there may still have
	// been cut short, by a macro's `} while (0)`: endOf sees the whole line.
	body := w.src[n.StartByte():n.EndByte()]
	if at := functionEnd(body); at == len(body) || at >= 0 && startsAtFileScope(body[at:]) {
		w.recovered = append(w.recovered, idx)
	}
}

// functionEnd returns the offset just past the first brace in src that can close
// a function: in column 0, with nothing but a comment after it. That is not how
// a type ends (`};`) or a macro's body (`} while (0)`). It is -1 without one.
func functionEnd(src []byte) int {
	for at := 0; ; {
		i := bytes.Index(src[at:], []byte("\n}"))
		if i < 0 {
			return -1
		}
		at += i + len("\n}")
		rest, _, _ := bytes.Cut(src[at:], []byte("\n"))
		if rest = bytes.TrimSpace(rest); len(rest) == 0 || rest[0] == '/' {
			return at
		}
	}
}

// startsAtFileScope reports whether the first line of code in src, comments and
// the preprocessor's lines aside, is outside a function: neither indented nor a
// closing brace. The rest of the line src starts on does not count.
func startsAtFileScope(src []byte) bool {
	_, src, _ = bytes.Cut(src, []byte("\n"))
	directive, comment := false, false
	for line := range bytes.Lines(src) {
		text := bytes.TrimSpace(line)
		switch {
		case comment:
			comment = !bytes.Contains(text, []byte("*/"))
		case directive || bytes.HasPrefix(text, []byte("#")):
			directive = bytes.HasSuffix(text, []byte("\\"))
		case bytes.HasPrefix(text, []byte("/*")):
			comment = !bytes.Contains(text, []byte("*/"))
		case len(text) > 0 && !bytes.HasPrefix(text, []byte("//")):
			return !bytes.ContainsAny(line[:1], " \t}")
		}
	}
	return false
}

// addLoose records the function whose opening brace is kids[i], when what stands
// before it is a header broken into siblings: `static`, `int`, `f(int a)`, `{`.
func (w *cWalk) addLoose(kids []*tsg.Node, i int) bool {
	if i == 0 || kids[i].Type(w.lang) != "{" {
		return false
	}
	decl := kids[i-1]
	if decl.Type(w.lang) == "pointer_declarator" {
		decl = w.findDeclarator(decl)
	}
	if decl == nil || decl.Type(w.lang) != "function_declarator" {
		return false
	}
	name := w.declaratorName(decl)
	start, atFileScope := w.headerStart(clampU32(decl.StartByte()))
	if name == "" || !atFileScope {
		return false
	}
	first := i - 1
	for first > 0 && clampU32(kids[first-1].StartByte()) >= start {
		first--
	}
	idx := w.addDefinition(name, kids[first], decl)
	f, last := &w.nodes[idx], kids[len(kids)-1]
	if broken := kids[0].Parent(); first == 0 && broken != nil {
		f.DocStartByte, f.DocEndByte = docSpanBefore(broken, w.lang, w.src, isCComment)
	}
	f.StartByte = start
	f.StartLine = line(decl.StartPoint()) - bytes.Count(w.src[start:decl.StartByte()], []byte("\n"))
	f.StartCol = start - lineStart(w.src, start)
	f.Signature = strings.Join(strings.Fields(string(w.src[start:decl.EndByte()])), " ")
	_, f.EndByte, _, f.EndCol = span(last)
	f.EndLine = line(last.EndPoint())
	w.loose = append(w.loose, idx)
	w.recovered = append(w.recovered, idx)
	return true
}

// headerStart returns where the header of the declarator at decl starts, and
// whether that is at file scope: on a line that is neither indented nor the
// preprocessor's. The text decides, because the parser may have ended a
// declaration in the middle of the header. A header reaches back to whatever
// last ended before it: a statement, a body, a comment or a preprocessor line.
func (w *cWalk) headerStart(decl int) (int, bool) {
	start := lastEnd(w.src[:decl])
	directive := false
	for at := lineStart(w.src, start); at < decl; {
		end := decl
		if i := bytes.IndexByte(w.src[at:decl], '\n'); i >= 0 {
			end = at + i + 1
		}
		text := w.src[at:end]
		directive = directive || text[0] == '#'
		if directive || bytes.Contains(text, []byte("//")) {
			start = end
		}
		directive = directive && bytes.HasSuffix(bytes.TrimSpace(text), []byte("\\")) // it goes on
		at = end
	}
	start = decl - len(bytes.TrimLeft(w.src[start:decl], " \t\r\n"))
	return start, w.onFileScopeLine(start)
}

// lastEnd returns the offset after the last statement, body or comment in src. A
// comment in the middle of a header ends nothing: `static int /* why */ f(int a)`.
func lastEnd(src []byte) int {
	i := bytes.LastIndexAny(src, ";{}/")
	if i < 1 || string(src[i-1:i+1]) != "*/" {
		return i + 1
	}
	open := max(0, bytes.LastIndex(src[:i-1], []byte("/*")))
	if len(bytes.TrimSpace(src[lineStart(src, open):open])) == 0 {
		return i + 1
	}
	if before := lastEnd(src[:open]); len(bytes.TrimSpace(src[before:open])) > 0 {
		return before
	}
	return i + 1
}

// onFileScopeLine reports whether the byte at is on a line that is neither
// indented nor the preprocessor's.
func (w *cWalk) onFileScopeLine(at int) bool {
	return !bytes.ContainsAny(w.src[lineStart(w.src, at):][:1], "# \t")
}

// lineStart returns the start of the line that holds the byte at.
func lineStart(src []byte, at int) int { return bytes.LastIndexByte(src[:at], '\n') + 1 }

// fileScopeDecl is where a declaration of the file starts, its doc comment
// included.
type fileScopeDecl struct {
	start    int
	function bool
}

// endRecovered gives each recovered function an end of its own. An edit by
// symbol replaces that span, so it must neither reach into a neighbour nor stop
// in the middle of the body.
func (w *cWalk) endRecovered() {
	if len(w.recovered) == 0 {
		return
	}
	var decls []fileScopeDecl
	for _, n := range slices.Concat(w.nodes, w.prototypes) {
		// What is indented, or the preprocessor's, may stand inside a body.
		if !n.HasBytes || !w.onFileScopeLine(n.StartByte) {
			continue
		}
		d := fileScopeDecl{start: n.StartByte, function: n.Kind == topology.KindFunction}
		if n.DocEndByte > n.DocStartByte {
			d.start = n.DocStartByte
		}
		decls = append(decls, d)
	}
	slices.SortFunc(decls, func(a, b fileScopeDecl) int { return a.start - b.start })
	for _, idx := range w.recovered {
		f := &w.nodes[idx]
		i, _ := slices.BinarySearchFunc(decls, f.StartByte+1, func(d fileScopeDecl, at int) int { return d.start - at })
		end := w.endOf(f, decls[i:])
		f.EndByte = end
		f.EndLine = f.StartLine + bytes.Count(w.src[f.StartByte:end], []byte("\n"))
		f.EndCol = end - lineStart(w.src, end)
	}
}

// endOf returns where f ends, given the declarations after its start: at the
// first brace that can close it, unless the next function begins before that.
// Then f's own brace is indented, and f ends where the next declaration begins.
func (w *cWalk) endOf(f *topology.Node, after []fileScopeDecl) int {
	limit := len(w.src)
	if i := slices.IndexFunc(after, func(d fileScopeDecl) bool { return d.function }); i >= 0 {
		limit = after[i].start
	}
	if at := functionEnd(w.src[f.StartByte:limit]); at >= 0 {
		return f.StartByte + at
	}
	limit = min(limit, f.EndByte)
	if len(after) > 0 {
		limit = min(limit, after[0].start)
	}
	return f.StartByte + len(bytes.TrimRight(w.src[f.StartByte:limit], " \t\r\n"))
}

// nameAfterType returns the name in `API int (name)(int a)`, how Lua's headers
// declare functions. API is a macro, so the parser takes it for the return type,
// `int` for the name and `(name)` for a first list of parameters.
func (w *cWalk) nameAfterType(decl *tsg.Node) string {
	inner := childByType(decl, "function_declarator", w.lang)
	if inner == nil {
		return ""
	}
	params := childByType(inner, "parameter_list", w.lang)
	if params == nil {
		return ""
	}
	param := firstNamedChild(params)
	if param == nil || param.NamedChildCount() == 0 {
		return ""
	}
	return w.declaredIdentifier(firstNamedChild(param))
}

// looseAround returns the loose function that n is in, or -1.
func (w *cWalk) looseAround(n *tsg.Node) int64 {
	at := clampU32(n.StartByte())
	for _, idx := range w.loose {
		if f := &w.nodes[idx]; at >= f.StartByte && at < f.EndByte {
			return idx
		}
	}
	return -1
}
