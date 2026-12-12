package tools

import (
	"errors"
	"strings"
	"testing"
)

// conflict_markers_test.go pins how git's conflict markers are read: every
// marker style git writes, each line ending, and every malformed shape that
// must refuse rather than be guessed at.

func TestParseConflictHunks(t *testing.T) {
	twoWay := "a\n<<<<<<< HEAD\nours\n=======\ntheirs\n>>>>>>> topic\nz\n"
	diff3 := "<<<<<<< HEAD\nours\n||||||| base\nbase\n=======\ntheirs\n>>>>>>> topic\n"
	crlf := "a\r\n<<<<<<< HEAD\r\nours\r\n=======\r\ntheirs\r\n>>>>>>> topic\r\n"
	atEOF := "<<<<<<< HEAD\nours\n=======\ntheirs\n>>>>>>> topic"
	zdiff3 := "<<<<<<< HEAD\nx\n||||||| merged common ancestors\n=======\ny\n>>>>>>> t\n"
	unlabelled := "<<<<<<<\nx\n=======\ny\n>>>>>>>\n"
	twoHunks := twoWay + "<<<<<<< HEAD\n=======\nonly theirs\n>>>>>>> topic\n"
	for _, c := range []struct {
		name    string
		in      string
		want    []conflictHunk
		errLine int // 0: no error
	}{
		{"no markers", "plain\ntext\n", nil, 0},
		{"two-way", twoWay, []conflictHunk{{
			startLine: 2, endLine: 6, startByte: 2, endByte: len(twoWay) - 2,
			oursLabel: "HEAD", theirsLabel: "topic", ours: "ours\n", theirs: "theirs\n",
		}}, 0},
		{"diff3", diff3, []conflictHunk{{
			startLine: 1, endLine: 7, startByte: 0, endByte: len(diff3),
			oursLabel: "HEAD", theirsLabel: "topic", baseLabel: "base",
			ours: "ours\n", base: "base\n", theirs: "theirs\n", hasBase: true,
		}}, 0},
		// zdiff3 writes the same shape as diff3, with the common lines moved out.
		{"zdiff3 empty base", zdiff3, []conflictHunk{{
			startLine: 1, endLine: 6, startByte: 0, endByte: len(zdiff3),
			oursLabel: "HEAD", theirsLabel: "t", baseLabel: "merged common ancestors",
			ours: "x\n", theirs: "y\n", hasBase: true,
		}}, 0},
		{"CRLF", crlf, []conflictHunk{{
			startLine: 2, endLine: 6, startByte: 3, endByte: len(crlf),
			oursLabel: "HEAD", theirsLabel: "topic", ours: "ours\r\n", theirs: "theirs\r\n",
		}}, 0},
		{"hunk at EOF without a newline", atEOF, []conflictHunk{{
			startLine: 1, endLine: 5, startByte: 0, endByte: len(atEOF),
			oursLabel: "HEAD", theirsLabel: "topic", ours: "ours\n", theirs: "theirs\n",
		}}, 0},
		{"unlabelled markers", unlabelled, []conflictHunk{{
			startLine: 1, endLine: 5, startByte: 0, endByte: len(unlabelled), ours: "x\n", theirs: "y\n",
		}}, 0},
		{"two hunks", twoHunks, []conflictHunk{
			{startLine: 2, endLine: 6, startByte: 2, endByte: len(twoWay) - 2, oursLabel: "HEAD", theirsLabel: "topic", ours: "ours\n", theirs: "theirs\n"},
			{startLine: 8, endLine: 11, startByte: len(twoWay), endByte: len(twoHunks), oursLabel: "HEAD", theirsLabel: "topic", theirs: "only theirs\n"},
		}, 0},
		// A lone ======= outside a hunk is text (a Markdown heading underline).
		{"======= outside a hunk", "Title\n=======\n", nil, 0},
		// Longer runs are text, not markers.
		{"eight-character run", "<<<<<<<< not a marker\n>>>>>>>>\n", nil, 0},
		{"marker glued to text", "<<<<<<<HEAD\n", nil, 0},
		// Malformed: refuse, naming the line.
		{"nested", "<<<<<<< a\nx\n<<<<<<< b\n", nil, 3},
		{"unterminated", "x\n<<<<<<< a\nours\n=======\ntheirs\n", nil, 2},
		{"stray >>>>>>>", "x\n>>>>>>> topic\n", nil, 2},
		{"stray |||||||", "||||||| base\n", nil, 1},
		{">>>>>>> before =======", "<<<<<<< a\nx\n>>>>>>> b\n", nil, 3},
		{"second =======", "<<<<<<< a\nx\n=======\ny\n=======\nz\n>>>>>>> b\n", nil, 5},
		{"||||||| after =======", "<<<<<<< a\nx\n=======\n||||||| b\ny\n>>>>>>> c\n", nil, 4},
		{"two ||||||| ", "<<<<<<< a\n||||||| b\n||||||| c\n=======\n>>>>>>> d\n", nil, 3},
	} {
		t.Run(c.name, func(t *testing.T) {
			got, err := parseConflictHunks([]byte(c.in))
			if c.errLine != 0 {
				var me *conflictMarkerError
				if !errors.As(err, &me) || me.line != c.errLine {
					t.Fatalf("err = %v, want a marker error on line %d", err, c.errLine)
				}
				if !strings.Contains(err.Error(), "line ") {
					t.Errorf("error %q does not name the line", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if len(got) != len(c.want) {
				t.Fatalf("got %d hunks, want %d: %+v", len(got), len(c.want), got)
			}
			for i := range got {
				if got[i] != c.want[i] {
					t.Errorf("hunk %d:\n got %+v\nwant %+v", i, got[i], c.want[i])
				}
				if span := c.in[got[i].startByte:got[i].endByte]; !strings.HasPrefix(span, "<<<<<<<") {
					t.Errorf("hunk %d's byte span does not start at its <<<<<<< line: %q", i, span)
				}
			}
		})
	}
}

func TestConflictHunkRanges(t *testing.T) {
	hunks, err := parseConflictHunks([]byte("<<<<<<< a\n=======\n>>>>>>> b\nx\n<<<<<<< a\ny\n=======\n>>>>>>> b\n"))
	if err != nil {
		t.Fatal(err)
	}
	if got, want := conflictHunkRanges(hunks), "2 hunks, lines 1-3, 5-8"; got != want {
		t.Errorf("conflictHunkRanges = %q, want %q", got, want)
	}
}
