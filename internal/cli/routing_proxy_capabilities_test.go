package cli

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"github.com/plumbkit/plumb/internal/lsp/protocol"
)

// capsStubClient is a stubClient that reports capabilities.
type capsStubClient struct {
	stubClient
	caps *protocol.ServerCapabilities
}

func (c *capsStubClient) Capabilities() *protocol.ServerCapabilities { return c.caps }

// Capabilities answers for the connection's primary server, which is the wrong
// one for a file another server owns. CapabilitiesFor must answer for the server
// route picks for that file, so a tool reporting what "the server" declared names
// the server the file's request actually went to.
func TestRoutingProxy_CapabilitiesForFollowsTheFilesServer(t *testing.T) {
	rootA, rootB := setupTwoProjects(t)
	declaring := &protocol.ServerCapabilities{CallHierarchyProvider: &protocol.BoolOrOptions{Enabled: true}}
	silent := &protocol.ServerCapabilities{}

	pool := newTestPool()
	installEntry(pool, rootA, &capsStubClient{caps: declaring})
	installEntry(pool, rootB, &capsStubClient{caps: silent})
	rp := newRoutingProxy(pool)
	rp.setPrimary(rootA, "go", pool.entries[poolKey{rootA, "go"}].proxy)

	ctx := context.Background()
	if got := rp.Capabilities(); got != declaring {
		t.Fatalf("Capabilities() = %p, want the primary's %p", got, declaring)
	}
	primaryProxy := pool.entries[poolKey{rootA, "go"}].proxy
	if got := rp.CapabilitiesFor(ctx, "file://"+filepath.Join(rootA, "main.go")); got != declaring {
		t.Errorf("CapabilitiesFor(file in the primary's project) = %p, want the primary's %p", got, declaring)
	}
	// The lookup borrows the server for the length of the call only: a lease left
	// open would keep the server from ever being reaped as idle.
	if n := primaryProxy.inflight.Load(); n != 0 {
		t.Errorf("CapabilitiesFor left %d call lease(s) open on the primary's server", n)
	}
	// The control: a file in the other project reports THAT server, though the
	// primary's capabilities say something else.
	got := rp.CapabilitiesFor(ctx, "file://"+filepath.Join(rootB, "main.go"))
	if got != silent {
		t.Fatalf("CapabilitiesFor(file in the other project) = %p, want that server's %p", got, silent)
	}
	if got.CallHierarchyEnabled() {
		t.Error("the other project's server declared no call hierarchy")
	}
}

// With no server for the file and no primary pinned, the answer is nil: unknown,
// never a borrowed answer from somewhere else.
func TestRoutingProxy_CapabilitiesForIsNilWhenNoServerIsReady(t *testing.T) {
	pool := newTestPool()
	rp := newRoutingProxy(pool) // no primary pinned
	if got := rp.CapabilitiesFor(context.Background(), "file:///nowhere/main.go"); got != nil {
		t.Errorf("CapabilitiesFor with nothing started = %v, want nil", got)
	}
}

// A file the routing refuses (outside the workspace boundary) has no server to
// ask, and the answer is nil even though a primary server is ready and declares
// call hierarchy: borrowing the primary's declaration for a file it will never
// serve is the wrong-server answer CapabilitiesFor exists to avoid. The control
// is the same proxy with the guard lifted, which answers from the primary.
func TestRoutingProxy_CapabilitiesForIsNilWhenRoutingRefusesTheFile(t *testing.T) {
	rootA, _ := setupTwoProjects(t)
	declaring := &protocol.ServerCapabilities{CallHierarchyProvider: &protocol.BoolOrOptions{Enabled: true}}
	pool := newTestPool()
	installEntry(pool, rootA, &capsStubClient{caps: declaring})
	rp := newRoutingProxy(pool)
	rp.setPrimary(rootA, "go", pool.entries[poolKey{rootA, "go"}].proxy)
	uri := "file://" + filepath.Join(rootA, "main.go")

	rp.setBoundaryGuard(func(context.Context, string) error { return errors.New("outside the workspace") })
	if got := rp.CapabilitiesFor(context.Background(), uri); got != nil {
		t.Errorf("CapabilitiesFor for a refused file = %p, want nil, not the primary's %p", got, declaring)
	}

	rp.setBoundaryGuard(func(context.Context, string) error { return nil })
	if got := rp.CapabilitiesFor(context.Background(), uri); got != declaring {
		t.Errorf("CapabilitiesFor with the guard lifted = %p, want the primary's %p", got, declaring)
	}
}
