package topology

import (
	"bytes"
	"path/filepath"
	"strings"
)

// objcDirectives are the directives that open an Objective-C declaration. No C
// or C++ line starts with one, so a header with such a line is Objective-C.
var objcDirectives = [][]byte{
	[]byte("@interface"), []byte("@protocol"), []byte("@implementation"),
	[]byte("@class"), []byte("@import"),
}

// refineExtractor is findExtractor's answer corrected by the file's content:
// the extractor for a `.h` file is C's, but a header that declares Objective-C
// (every header of Apple's frameworks, and of the projects that use them) is
// read by the Objective-C extractor, which knows classes, protocols, methods and
// properties where C's reads the same header as a pile of misread functions and
// variables. Every other path, and a `.h` that no Objective-C directive opens a
// line in, keeps ex.
//
// The Objective-C extractor is looked up in exts by language, so a registry
// without one leaves every header with C's.
func refineExtractor(ex Extractor, relPath string, src []byte, exts []Extractor) Extractor {
	if ex == nil || ex.Language() != "c" || strings.ToLower(filepath.Ext(relPath)) != ".h" || !looksLikeObjC(src) {
		return ex
	}
	for _, e := range exts {
		if e.Language() == "objc" {
			return e
		}
	}
	return ex
}

// looksLikeObjC reports whether a line of src, outside any comment, starts with
// an Objective-C directive (objcDirectives). Doxygen commands such as `@class`
// in a documentation block do not count, which is why comments are skipped
// rather than the file searched for the text.
func looksLikeObjC(src []byte) bool {
	if bytes.IndexByte(src, '@') < 0 {
		return false
	}
	inBlock := false
	for len(src) > 0 {
		line := src
		if i := bytes.IndexByte(src, '\n'); i >= 0 {
			line, src = src[:i], src[i+1:]
		} else {
			src = nil
		}
		var code []byte
		code, inBlock = codeAfterComments(line, inBlock)
		if startsObjCDirective(code) {
			return true
		}
	}
	return false
}

// codeAfterComments returns what follows the comments that open line, and
// whether a block comment is still open at its end. inBlock is whether one was
// open at its start. A line holding only a comment returns nothing.
func codeAfterComments(line []byte, inBlock bool) (code []byte, stillInBlock bool) {
	for {
		if inBlock {
			end := bytes.Index(line, []byte("*/"))
			if end < 0 {
				return nil, true
			}
			line, inBlock = line[end+2:], false
			continue
		}
		line = bytes.TrimLeft(line, " \t\r")
		switch {
		case bytes.HasPrefix(line, []byte("/*")):
			line, inBlock = line[2:], true
		case bytes.HasPrefix(line, []byte("//")):
			return nil, false
		default:
			return line, false
		}
	}
}

// startsObjCDirective reports whether code starts with one of objcDirectives
// as a whole word.
func startsObjCDirective(code []byte) bool {
	for _, d := range objcDirectives {
		if bytes.HasPrefix(code, d) && (len(code) == len(d) || !isIdentChar(code[len(d)])) {
			return true
		}
	}
	return false
}

func isIdentChar(c byte) bool {
	return c == '_' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9'
}
