package cli

import (
	"encoding/json"
	"path/filepath"
	"testing"
	"time"

	"github.com/plumbkit/plumb/internal/cache"
	"github.com/plumbkit/plumb/internal/lsp/protocol"
)

// TestRoutingInvProxy_DocumentEventsReachTheOwningInvalidator pins the wiring the
// find_references and diagnostics tools rely on to keep a server's answer to a
// close out of the cache: the event goes to the invalidator of the language that
// owns the file, and to no other. The unit tests drive a bare Invalidator; in the
// daemon the tools only ever hold this proxy.
func TestRoutingInvProxy_DocumentEventsReachTheOwningInvalidator(t *testing.T) {
	root := freshTempDir(t)
	mustWrite(t, filepath.Join(root, "go.mod"), "module x\n")
	mustWrite(t, filepath.Join(root, "index.html"), "<html></html>\n")

	pool := newTestPoolMulti("go", "html")
	newInv := func() *cache.Invalidator {
		c := cache.New(time.Hour, 0)
		t.Cleanup(c.Close)
		return cache.NewInvalidator(c)
	}
	goInv, htmlInv := newInv(), newInv()
	pool.entries[poolKey{root, "go"}] = &poolEntry{root: root, language: "go", inv: goInv}
	pool.entries[poolKey{root, "html"}] = &poolEntry{root: root, language: "html", inv: htmlInv}
	ri := newRoutingInvProxy(pool)
	ri.setPrimary(root, "go", goInv)

	goURI := "file://" + filepath.Join(root, "main.go")
	htmlURI := "file://" + filepath.Join(root, "index.html")
	finding := []protocol.Diagnostic{{Severity: protocol.SevError, Message: "boom"}}
	for _, inv := range []*cache.Invalidator{goInv, htmlInv} {
		pushDiag(t, inv, goURI, finding)
		pushDiag(t, inv, htmlURI, finding)
	}

	ri.DocumentClosed(htmlURI)

	if htmlInv.Tracked(htmlURI) {
		t.Error("the html server's invalidator still tracks the closed html file")
	}
	if !goInv.Tracked(htmlURI) || !goInv.Tracked(goURI) || !htmlInv.Tracked(goURI) {
		t.Error("a close reached an invalidator that does not own the file")
	}

	// And the other half of the pair: once the owner has been told the document is
	// open again, the reopened document's own analysis (an empty publish carrying a
	// version) is believed, while the close's answer (one without) is not.
	ri.DocumentClosed(goURI)
	ri.DocumentOpened(goURI)
	pushDiag(t, goInv, goURI, nil)
	if goInv.Tracked(goURI) {
		t.Error("the close's answer, arriving after the reopen, was recorded as the reopened document's analysis")
	}
	version := int32(1)
	raw, err := json.Marshal(protocol.PublishDiagnosticsParams{URI: goURI, Version: &version})
	if err != nil {
		t.Fatal(err)
	}
	goInv.Handle(protocol.MethodPublishDiagnostics, raw)
	if !goInv.Tracked(goURI) {
		t.Error("the reopened document's versioned analysis was discarded as a close's answer")
	}
}

// A URI no acquired workspace owns has nothing to tell and must not panic.
func TestRoutingInvProxy_DocumentEventsForAnUnownedURIAreIgnored(t *testing.T) {
	ri := newRoutingInvProxy(newTestPoolMulti("go"))
	ri.DocumentOpened("file:///nowhere/x.go")
	ri.DocumentClosed("file:///nowhere/x.go")
}
