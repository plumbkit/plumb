//go:build !unix

package sqlitex

// makePrivate is a no-op where Unix permission bits do not apply: Windows
// protects a user's profile directory with ACLs, which plumb does not manage.
func makePrivate(string, bool) {}
