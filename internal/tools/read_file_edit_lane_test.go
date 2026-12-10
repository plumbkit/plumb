package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

// The edit-lane hint a read carries for a client that conflicts with it, and the
// header block it sits in. Split from read_file_test.go to keep that file under
// the size limit; the hint and the truncation notice share the block, which is
// why they are tested together.

// headerBlock is the comment lines a read opens with: everything up to the first
// blank line. Tests look inside it for the line they care about instead of
// counting lines, because a cut read adds a notice line to the block and an
// index that assumed otherwise read the notice as the hint.
func headerBlock(out string) []string {
	var block []string
	for line := range strings.SplitSeq(out, "\n") {
		if line == "" {
			break
		}
		block = append(block, line)
	}
	return block
}

// findLineContaining returns the first line holding every one of subs, or "".
func findLineContaining(lines []string, subs ...string) string {
next:
	for _, l := range lines {
		for _, sub := range subs {
			if !strings.Contains(l, sub) {
				continue next
			}
		}
		return l
	}
	return ""
}

// cutRead is a file one line over the read cap, so a read of it is cut.
func cutRead() string {
	var sb strings.Builder
	for i := 1; sb.Len() <= maxReadFileBytes+1024; i++ {
		fmt.Fprintf(&sb, "line %d of a file longer than the read cap\n", i)
	}
	return sb.String()
}

// TestReadFile_EditLaneHint_ClaudeCode verifies that a Claude Code client gets
// the edit_file call-to-action in the header block, carrying the exact mtime so
// the follow-up edit is copy-paste ready. The plumb-read header must remain the
// first line (other tooling parses it).
//
// The hint is looked for by content, not by position, and the second case is the
// control for that: a cut read puts a truncation notice in the same block, which
// the old positional check would have taken for the hint.
func TestReadFile_EditLaneHint_ClaudeCode(t *testing.T) {
	for _, tc := range []struct {
		name    string
		content string
		cut     bool
		want    string
	}{
		{"whole file", "hello\nworld\n", false, "world"},
		{"cut read", cutRead(), true, "line 1 of a file"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := writeTextFile(t, tc.content)
			raw, _ := json.Marshal(map[string]any{"file_path": path})
			tool := NewReadFile(nil).WithClient(func() string { return "claude-code" })
			out, err := tool.Execute(context.Background(), raw)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if !strings.HasPrefix(out, "# plumb-read mtime=") {
				t.Fatalf("plumb-read header must remain the first line, got: %q", out[:min(len(out), 120)])
			}
			block := headerBlock(out)
			if got := findLineContaining(block, truncationMarker) != ""; got != tc.cut {
				t.Fatalf("a notice in the header block = %v, want %v (the case must exercise what it names):\n%v", got, tc.cut, block)
			}
			if tc.cut && !strings.HasPrefix(block[1], truncationMarker) {
				// What the old positional check tripped over: on a cut read the second
				// line is the notice, so the hint is not where an index would look.
				t.Fatalf("the notice must be the second line of a cut read:\n%v", block)
			}
			hintLine := findLineContaining(block, "edit_file", "native Edit", "expected_mtime")
			if hintLine == "" || !strings.HasPrefix(hintLine, "# ") {
				t.Fatalf("expected the edit-lane hint as a comment line in the header block, got: %v", block)
			}
			// The mtime in the hint must equal the mtime in the header (copy-paste ready).
			headerMtime := extractMtime(t, block[0])
			if headerMtime != "" && !strings.Contains(hintLine, headerMtime) {
				t.Errorf("hint mtime should match header mtime %q: %q", headerMtime, hintLine)
			}
			// Content must still be present after the header block.
			if !strings.Contains(out, tc.want) {
				t.Errorf("file content missing from output (want %q)", tc.want)
			}
		})
	}
}

// TestReadFile_NoEditLaneHint_OtherClients verifies the hint is suppressed for
// clients without the native-edit conflict (and when no client is wired), so
// their read output stays lean: the header block is the header line alone for a
// whole file, or the header and the cut notice for a cut one, then a blank line,
// then content. The block is searched, not indexed, for the reason the test
// above gives.
func TestReadFile_NoEditLaneHint_OtherClients(t *testing.T) {
	cases := []struct {
		name   string
		client func() string
	}{
		{"nil client", nil},
		{"claude desktop", func() string { return "claude-ai" }},
		{"vscode", func() string { return "vscode" }},
	}
	for _, c := range cases {
		for _, content := range []struct {
			name, text string
			cut        bool
		}{{"whole file", "hello\n", false}, {"cut read", cutRead(), true}} {
			t.Run(c.name+"/"+content.name, func(t *testing.T) {
				path := writeTextFile(t, content.text)
				raw, _ := json.Marshal(map[string]any{"file_path": path})
				tool := NewReadFile(nil)
				if c.client != nil {
					tool = tool.WithClient(c.client)
				}
				out, err := tool.Execute(context.Background(), raw)
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				block := headerBlock(out)
				if got := findLineContaining(block, "edit_file") != "" || findLineContaining(block, "native Edit") != ""; got {
					t.Errorf("non-conflict client must not get the edit-lane hint:\n%v", block)
				}
				if got := findLineContaining(block, truncationMarker) != ""; got != content.cut {
					t.Errorf("a notice in the header block = %v, want %v:\n%v", got, content.cut, block)
				}
				// Lean format: the header, then for a cut read the notice and the line
				// saying what the header's counts describe, then a blank line.
				want := 1
				if content.cut {
					want = 3
				}
				if len(block) != want || !strings.HasPrefix(block[0], "# plumb-read mtime=") {
					t.Errorf("expected a %d-line header block then a blank line, got %d lines: %v", want, len(block), block)
				}
				if content.cut && (len(block) < 3 || !strings.HasPrefix(block[1], truncationMarker) || !strings.HasPrefix(block[2], "# plumb-note:")) {
					t.Errorf("a cut read puts the notice second and the count note third:\n%v", block)
				}
			})
		}
	}
}
