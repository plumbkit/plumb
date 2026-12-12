package tools

import (
	"bytes"
	"fmt"
	"strings"
)

// conflict_markers.go reads the conflict markers git writes into a file when a
// merge, rebase or cherry-pick stops on a conflict:
//
//	<<<<<<< ours-label
//	ours
//	||||||| base-label     (diff3 and zdiff3 only)
//	base
//	=======
//	theirs
//	>>>>>>> theirs-label
//
// Only 7-character markers count, as git writes them by default; a longer run
// (`<<<<<<<<`) is text. A marker line is recognised with its line ending
// stripped, so a CRLF file parses the same as an LF one, but every span below
// keeps the file's own bytes.
//
// The parse is strict wherever a wrong reading would put the wrong text in the
// file: a `<<<<<<<` inside a hunk (nesting), a hunk with no `>>>>>>>`, a second
// `=======` or a misplaced `|||||||`, and a `>>>>>>>` or `|||||||` outside any
// hunk all refuse, naming the line. A lone `=======` outside a hunk is left
// alone: it is a Markdown heading underline far more often than a marker, and
// it cannot belong to a hunk that has no `<<<<<<<`.

// conflictMarkerLen is the marker length git uses unless the conflict-marker-size
// attribute says otherwise.
const conflictMarkerLen = 7

// conflictHunk is one conflict region. Line numbers are 1-based; byte offsets
// index the content it was parsed from.
type conflictHunk struct {
	startLine, endLine int // the <<<<<<< and >>>>>>> lines
	startByte, endByte int // the hunk's span, endByte just past the >>>>>>> line's ending
	oursLabel          string
	theirsLabel        string
	baseLabel          string
	ours, base, theirs string // each side's text, with its own line endings
	hasBase            bool
}

// conflictMarkerError names the line on which the markers stop making sense.
type conflictMarkerError struct {
	line int
	msg  string
}

func (e *conflictMarkerError) Error() string {
	return fmt.Sprintf("conflict markers: line %d: %s", e.line, e.msg)
}

// conflictMarker classifies one line: '<', '|', '=', '>' for a marker (with
// its label, if any), 0 for text.
func conflictMarker(line []byte) (kind byte, label string) {
	line = bytes.TrimSuffix(line, []byte("\n"))
	line = bytes.TrimSuffix(line, []byte("\r"))
	if len(line) < conflictMarkerLen {
		return 0, ""
	}
	c := line[0]
	if c != '<' && c != '|' && c != '=' && c != '>' {
		return 0, ""
	}
	for _, b := range line[:conflictMarkerLen] {
		if b != c {
			return 0, ""
		}
	}
	rest := line[conflictMarkerLen:]
	if c == '=' {
		if len(rest) != 0 {
			return 0, ""
		}
		return c, ""
	}
	if len(rest) == 0 {
		return c, ""
	}
	if rest[0] != ' ' {
		return 0, "" // `<<<<<<<<` or `<<<<<<<x`: not a marker
	}
	return c, string(rest[1:])
}

// splitLinesKeep splits content into lines that keep their endings; a final
// line without one is kept as it is.
func splitLinesKeep(content []byte) [][]byte {
	var lines [][]byte
	for len(content) > 0 {
		i := bytes.IndexByte(content, '\n')
		if i < 0 {
			lines = append(lines, content)
			break
		}
		lines = append(lines, content[:i+1])
		content = content[i+1:]
	}
	return lines
}

// hunkParse is the state of one parse: the hunk being read, and which side
// its lines currently belong to.
type hunkParse struct {
	hunks []conflictHunk
	cur   *conflictHunk
	side  byte // '<' ours, '|' base, '=' theirs
	buf   strings.Builder
}

// parseConflictHunks returns every conflict hunk in content, in file order, or
// the error naming the first line where the markers are not well formed. A
// file with no markers yields no hunks and no error.
func parseConflictHunks(content []byte) ([]conflictHunk, error) {
	var p hunkParse
	offset := 0
	for i, line := range splitLinesKeep(content) {
		if err := p.line(i+1, offset, line); err != nil {
			return nil, err
		}
		offset += len(line)
	}
	if p.cur != nil {
		return nil, &conflictMarkerError{line: p.cur.startLine, msg: "`<<<<<<<` has no closing `>>>>>>>`"}
	}
	return p.hunks, nil
}

func (p *hunkParse) line(n, offset int, line []byte) error {
	kind, label := conflictMarker(line)
	if p.cur == nil {
		switch kind {
		case '<':
			p.cur = &conflictHunk{startLine: n, startByte: offset, oursLabel: label}
			p.side = '<'
			p.buf.Reset()
		case '|', '>':
			return &conflictMarkerError{line: n, msg: fmt.Sprintf("`%s` outside a conflict hunk", strings.Repeat(string(kind), conflictMarkerLen))}
		}
		return nil // text, or a lone ======= (a heading underline)
	}
	switch kind {
	case 0:
		p.buf.Write(line)
		return nil
	case '<':
		return &conflictMarkerError{line: n, msg: fmt.Sprintf("`<<<<<<<` inside the hunk opened at line %d (nested conflict)", p.cur.startLine)}
	case '|':
		if p.side != '<' {
			return &conflictMarkerError{line: n, msg: "`|||||||` after the hunk's base or `=======`"}
		}
		p.cur.ours, p.cur.hasBase, p.cur.baseLabel = p.buf.String(), true, label
	case '=':
		if p.side == '=' {
			return &conflictMarkerError{line: n, msg: fmt.Sprintf("a second `=======` in the hunk opened at line %d", p.cur.startLine)}
		}
		p.flushSide()
	case '>':
		if p.side != '=' {
			return &conflictMarkerError{line: n, msg: fmt.Sprintf("`>>>>>>>` before the `=======` of the hunk opened at line %d", p.cur.startLine)}
		}
		p.cur.theirs, p.cur.theirsLabel = p.buf.String(), label
		p.cur.endLine, p.cur.endByte = n, offset+len(line)
		p.hunks = append(p.hunks, *p.cur)
		p.cur = nil
		return nil
	}
	p.side = kind
	p.buf.Reset()
	return nil
}

// flushSide stores the text read so far as the side the ======= ends.
func (p *hunkParse) flushSide() {
	if p.side == '|' {
		p.cur.base = p.buf.String()
		return
	}
	p.cur.ours = p.buf.String()
}
