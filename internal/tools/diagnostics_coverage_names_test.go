package tools

import "testing"

// The verdict names the files of a label that sits in both lists. Whatever order
// the caller hands them in, the first three by name are the ones named, so the same
// tracked set always reads the same.
func TestDescribeFiles_NamesFilesInNameOrder(t *testing.T) {
	own := fileGroups{"c": {"/p/d.c", "/p/c.c", "/p/b.c", "/p/a.c"}}
	other := fileGroups{"c": {"/p/swift/x.c"}}
	if got, want := describeFiles(own, other), "c (4 files: a.c, b.c, c.c and 1 more)"; got != want {
		t.Errorf("describeFiles = %q, want %q", got, want)
	}
	// The control: a label the other list does not hold is a count and no names.
	if got, want := describeFiles(own, fileGroups{"cpp": {"/p/x.cpp"}}), "c (4 files)"; got != want {
		t.Errorf("describeFiles without a repeated label = %q, want %q", got, want)
	}
}

// commonDir is the deepest directory holding every path, down to the filesystem
// root when they share nothing deeper.
func TestCommonDir(t *testing.T) {
	for _, tt := range []struct {
		name  string
		paths []string
		want  string
	}{
		{"siblings share their directory", []string{"/p/a.c", "/p/b.c"}, "/p"},
		{"a nested file shares the outer directory", []string{"/p/a.c", "/p/swift/Sources/x.c"}, "/p"},
		{"two subtrees share their parent", []string{"/p/svc/go/a.c", "/p/svc/swift/b.c"}, "/p/svc"},
		{"nothing deeper than the root", []string{"/a/x.c", "/b/y.c"}, "/"},
		{"a directory name that is only a prefix is not shared", []string{"/p/svc/a.c", "/p/svcs/b.c"}, "/p"},
		{"a directory whose name begins with dots is inside, not above", []string{"/p/a.c", "/p/..x/b.c"}, "/p"},
		// Tracked paths are absolute, so this cannot happen from a verdict; the walk
		// still ends rather than climbing a relative path forever.
		{"a relative and an absolute path share nothing, and the walk ends", []string{"a/x.c", "/b/y.c"}, "."},
	} {
		if got := commonDir(tt.paths); got != tt.want {
			t.Errorf("%s: commonDir(%v) = %q, want %q", tt.name, tt.paths, got, tt.want)
		}
	}
}
