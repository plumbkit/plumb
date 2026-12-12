package tools

import (
	"strings"
	"testing"
)

// headerLine is the first line of a read_file response: the plumb-read header.
func headerLine(out string) string {
	head, _, _ := strings.Cut(out, "\n")
	return head
}

// A slice must say how long the file is. lines=41 alone read as the whole file's
// length, and agents ran wc -l to find out whether a file was near the line cap.
func TestReadFile_HeaderNamesTheFileLengthOfAWindow(t *testing.T) {
	path := writeTextFile(t, numberedLines(153))
	cases := []struct {
		name string
		args map[string]any
		want string
	}{
		{"window", map[string]any{"start_line": 10, "end_line": 50}, "lines=41 of 153 "},
		{"offset and limit", map[string]any{"offset": 100, "limit": 5}, "lines=5 of 153 "},
		{"window past the end", map[string]any{"start_line": 150, "end_line": 400}, "lines=4 of 153 "},
		{"whole file stays bare", map[string]any{}, "lines=153 "},
		{"window covering the whole file stays bare", map[string]any{"start_line": 1, "end_line": 153}, "lines=153 "},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			c.args["file_path"] = path
			out, err := callReadFile(t, c.args)
			if err != nil {
				t.Fatalf("read_file: %v", err)
			}
			if head := headerLine(out); !strings.Contains(head, c.want) {
				t.Errorf("header %q does not carry %q", head, c.want)
			}
		})
	}
}

// A file with no final newline still counts its last line, as an editor does.
func TestReadFile_HeaderLengthCountsAnUnterminatedLastLine(t *testing.T) {
	path := writeTextFile(t, "a\nb\nc")
	out, err := callReadFile(t, map[string]any{"file_path": path, "start_line": 2, "end_line": 2})
	if err != nil {
		t.Fatalf("read_file: %v", err)
	}
	if head := headerLine(out); !strings.Contains(head, "lines=1 of 3 ") {
		t.Errorf("header %q should say lines=1 of 3", head)
	}
}

// Pattern mode returns only the matching lines, so its lines= is the same
// ambiguity: the file's length goes beside it.
func TestReadFile_SearchHeaderNamesTheFileLength(t *testing.T) {
	path := writeTextFile(t, numberedLines(153))
	out, err := callReadFile(t, map[string]any{"file_path": path, "pattern": "L7"})
	if err != nil {
		t.Fatalf("read_file: %v", err)
	}
	if head := headerLine(out); !strings.Contains(head, " of 153 ") {
		t.Errorf("a search header %q should carry the file's length", head)
	}
}

// read_multiple_files restates each file's header from read_file's own text; a
// header it cannot parse would drop the per-file facts it exists to keep.
func TestReadMultipleFiles_KeepsTheFileLengthOfAWindow(t *testing.T) {
	p := parseReadFileHeader(headerLine(mustRead(t, writeTextFile(t, numberedLines(153)), 10, 50)) + "\n")
	if !p.ok || p.lines != "41 of 153" {
		t.Fatalf("parseReadFileHeader = %+v, want lines %q", p, "41 of 153")
	}
}

func mustRead(t *testing.T, path string, start, end int) string {
	t.Helper()
	out, err := callReadFile(t, map[string]any{"file_path": path, "start_line": start, "end_line": end})
	if err != nil {
		t.Fatalf("read_file: %v", err)
	}
	return out
}
