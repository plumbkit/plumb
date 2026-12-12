package cli

import (
	"testing"

	"github.com/plumbkit/plumb/internal/tools"
)

// TestDocumentObserverWiring is the registration guard for the diagnostics cache's
// view of the documents find_references opens and closes. Leaving the observer out
// of find_references' registration compiles, passes every tool test (they wire their
// own), and shows nothing until a server that clears a closed document (pyright) is
// asked about a file with an error in it, which it then calls clean.
//
// It probes the tool the REAL registration produced, and checks the observer is the
// session's routing invalidator: the same one the diagnostics tool reads, so what the
// observer is told is what the reader sees. (The diagnostics tool needs no such check:
// it requires the observer in its constructor's type.)
func TestDocumentObserverWiring(t *testing.T) {
	s, srv := buildTestConnSession(t)

	tool, ok := srv.Lookup("find_references")
	if !ok {
		t.Fatal("find_references is not registered")
	}
	refs, ok := tool.(interface{ Documents() tools.DocumentObserver })
	if !ok {
		t.Fatalf("find_references (%T) does not expose the observer it announces documents to", tool)
	}

	got := refs.Documents()
	if got == nil {
		t.Fatal("find_references is registered without a document observer: a server that clears a " +
			"document when it is closed makes the next diagnostics call read the file as clean")
	}
	if want := tools.DocumentObserver(s.sessionInv); got != want {
		t.Errorf("find_references announces documents to %T (%p), want the session's routing "+
			"invalidator %p, which diagnostics reads", got, got, want)
	}
}
