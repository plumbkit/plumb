package cli

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/plumbkit/plumb/internal/cache"
	"github.com/plumbkit/plumb/internal/lsp/protocol"
)

// capsClient is a stubClient that reports a fixed set of server capabilities,
// so the resolved-mode negotiation can be exercised without a real server.
type capsClient struct {
	*stubClient
	caps *protocol.ServerCapabilities
}

func (c *capsClient) Capabilities() *protocol.ServerCapabilities { return c.caps }

func pullCaps() *protocol.ServerCapabilities {
	return &protocol.ServerCapabilities{
		DiagnosticProvider: &protocol.BoolOrOptions{Enabled: true},
	}
}

// resolveRequestedDiagnosticsMode maps the config value to the mode plumb
// REQUESTS at initialize: empty/auto defer to the adapter policy, explicit
// push/pull are honoured verbatim, Go's pull default included.
func TestResolveRequestedDiagnosticsMode(t *testing.T) {
	cases := []struct {
		configured string
		language   string
		want       string
	}{
		{"", "python", diagModePush},
		{"auto", "python", diagModePush},
		{"push", "python", diagModePush},
		{"pull", "python", diagModePull},
		{"", "go", diagModePull},
		{"auto", "go", diagModePull},
		{"push", "go", diagModePush},
	}
	for _, c := range cases {
		if got := resolveRequestedDiagnosticsMode(c.configured, c.language); got != c.want {
			t.Errorf("resolveRequestedDiagnosticsMode(%q, %s) = %q, want %q", c.configured, c.language, got, c.want)
		}
	}
}

// autoDiagnosticsMode returns push for every language without evidence that its
// server is better pulled (evidence-gated changes live in this one function).
func TestAutoDiagnosticsMode_PushWithoutEvidenceForPull(t *testing.T) {
	for _, lang := range []string{"python", "rust", "swift", "zig", "typescript", "html", "java"} {
		if got := autoDiagnosticsMode(lang); got != diagModePush {
			t.Errorf("autoDiagnosticsMode(%q) = %q, want push", lang, got)
		}
	}
}

// TestAutoDiagnosticsMode_KotlinIsPull pins an exception, and it is load
// bearing rather than cosmetic: kotlin-lsp never sends publishDiagnostics, so a
// push default means every diagnostics call on a Kotlin file waits out the push
// timeout and returns nothing — with the adapter still advertising itself as
// validated. Promoting an adapter to pull without flipping this leaves the
// promotion true on paper and false in the product.
func TestAutoDiagnosticsMode_KotlinIsPull(t *testing.T) {
	if got := autoDiagnosticsMode("kotlin"); got != diagModePull {
		t.Fatalf("autoDiagnosticsMode(kotlin) = %q, want pull — kotlin-lsp does not push at all, "+
			"so the default config would negotiate a model the server never speaks", got)
	}
	// And through the knob resolution the pool actually calls, with the config
	// left at its default: unset must reach pull, not just the raw helper.
	if got := resolveRequestedDiagnosticsMode("", "kotlin"); got != diagModePull {
		t.Fatalf("resolveRequestedDiagnosticsMode(\"\", kotlin) = %q, want pull", got)
	}
	if got := resolveRequestedDiagnosticsMode("auto", "kotlin"); got != diagModePull {
		t.Fatalf("resolveRequestedDiagnosticsMode(auto, kotlin) = %q, want pull", got)
	}
	// An explicit push override is still honoured — the exception is a default,
	// not a lock.
	if got := resolveRequestedDiagnosticsMode("push", "kotlin"); got != diagModePush {
		t.Fatalf("resolveRequestedDiagnosticsMode(push, kotlin) = %q, want push", got)
	}
}

// resolveDiagMode covers three of the four vocabulary outcomes at Initialize
// time; the fourth ("hybrid") is a later transition covered separately.
func TestResolveDiagMode_Outcomes(t *testing.T) {
	cases := []struct {
		name      string
		language  string
		requested string
		caps      *protocol.ServerCapabilities
		want      string
	}{
		{"push requested stays push regardless of caps", "go", diagModePush, pullCaps(), diagModePush},
		{"pull requested + server advertises provider", "kotlin", diagModePull, pullCaps(), diagModePull},
		{"pull requested + a server known to push as well", "go", diagModePull, pullCaps(), diagModeHybrid},
		{"pull requested + no provider degrades", "go", diagModePull, &protocol.ServerCapabilities{}, diagModePullUnavailable},
		{"pull requested + nil caps degrades", "go", diagModePull, nil, diagModePullUnavailable},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			p := &workspacePool{entries: make(map[poolKey]*poolEntry)}
			e := &poolEntry{root: "/x", language: c.language}
			ad := &capsClient{stubClient: &stubClient{}, caps: c.caps}
			p.resolveDiagMode(e, ad, c.requested)
			if e.diagMode != c.want {
				t.Errorf("diagMode = %q, want %q", e.diagMode, c.want)
			}
		})
	}
}

// A -32601 downgrade is sticky across a hibernation wake: poolOnStart re-runs
// resolveDiagMode on every wake with the same surviving poolEntry, and the
// downgrade must keep it in push mode rather than resolving back to pull,
// re-pulling, failing with -32601 again, and re-warning once per wake. A genuine
// restart builds a fresh entry, which re-negotiates from config.
func TestResolveDiagMode_DowngradeStickyAcrossWake(t *testing.T) {
	p := &workspacePool{entries: make(map[poolKey]*poolEntry)}
	root, lang := "/x", "kotlin"
	e := &poolEntry{root: root, language: lang}
	p.entries[poolKey{root, lang}] = e
	ad := &capsClient{stubClient: &stubClient{}, caps: pullCaps()}

	// Initial negotiation: pull requested + server advertises provider → pull.
	p.resolveDiagMode(e, ad, diagModePull)
	if e.diagMode != diagModePull {
		t.Fatalf("initial diagMode = %q, want pull", e.diagMode)
	}

	// A pull returns -32601 → sticky downgrade to push.
	p.downgradeDiagMode(root, lang)
	if e.diagMode != diagModePush || !e.diagDowngraded {
		t.Fatalf("after downgrade: diagMode=%q downgraded=%v, want push/true", e.diagMode, e.diagDowngraded)
	}

	// Simulate a hibernation wake: poolOnStart re-runs resolveDiagMode with the
	// same (surviving) entry and the same config-derived pull request. It must
	// stay push and NOT resolve back to pull.
	p.resolveDiagMode(e, ad, diagModePull)
	if e.diagMode != diagModePush {
		t.Errorf("after wake: diagMode = %q, want push (downgrade must be sticky)", e.diagMode)
	}
	if !e.diagDowngraded {
		t.Errorf("the sticky-downgrade flag must survive a wake")
	}

	// A genuine restart builds a fresh poolEntry (daemon restart / reap+reacquire,
	// or an explicit server restart that clears the flag): negotiation resolves
	// pull again from config.
	fresh := &poolEntry{root: root, language: lang}
	p.resolveDiagMode(fresh, ad, diagModePull)
	if fresh.diagMode != diagModePull {
		t.Errorf("fresh entry diagMode = %q, want pull (a genuine restart re-negotiates)", fresh.diagMode)
	}
}

// diagnosticsHybridFlip flips a "pull" connection to "hybrid" the first time a
// pushed publishDiagnostics is observed, and leaves every other mode untouched.
func TestDiagnosticsHybridFlip(t *testing.T) {
	t.Run("pull flips to hybrid on push", func(t *testing.T) {
		p := &workspacePool{entries: make(map[poolKey]*poolEntry)}
		e := &poolEntry{root: "/x", language: "go", diagMode: diagModePull}
		flip := p.diagnosticsHybridFlip(e)
		flip(protocol.MethodPublishDiagnostics, nil)
		if e.diagMode != diagModeHybrid {
			t.Fatalf("diagMode = %q, want hybrid", e.diagMode)
		}
		// Idempotent: a second push keeps hybrid.
		flip(protocol.MethodPublishDiagnostics, nil)
		if e.diagMode != diagModeHybrid {
			t.Errorf("diagMode = %q, want hybrid after second push", e.diagMode)
		}
	})

	t.Run("push mode is not disturbed by push notifications", func(t *testing.T) {
		p := &workspacePool{entries: make(map[poolKey]*poolEntry)}
		e := &poolEntry{root: "/x", language: "go", diagMode: diagModePush}
		p.diagnosticsHybridFlip(e)(protocol.MethodPublishDiagnostics, nil)
		if e.diagMode != diagModePush {
			t.Errorf("diagMode = %q, want push (a push server in push mode is not hybrid)", e.diagMode)
		}
	})

	t.Run("a non-diagnostics notification never flips", func(t *testing.T) {
		p := &workspacePool{entries: make(map[poolKey]*poolEntry)}
		e := &poolEntry{root: "/x", language: "go", diagMode: diagModePull}
		p.diagnosticsHybridFlip(e)("window/logMessage", nil)
		if e.diagMode != diagModePull {
			t.Errorf("diagMode = %q, want pull (unrelated notification must not flip)", e.diagMode)
		}
	})
}

// clearEntryPullState drops a pool entry's pull-diagnostics result IDs and
// snapshots (the seam poolOnStart runs when a server process (re)starts), and is
// nil-safe for an entry that never attached an Invalidator.
func TestClearEntryPullState(t *testing.T) {
	c := cache.New(time.Hour, 0)
	defer c.Close()
	inv := cache.NewInvalidator(c)
	uri := "file:///x/a.go"
	inv.RecordPullFull(uri, "rid-1", []protocol.Diagnostic{{Message: "boom"}})
	if _, ok := inv.PullResultID(uri); !ok {
		t.Fatal("precondition: expected a stored pull result ID")
	}

	e := &poolEntry{root: "/x", language: "go", inv: inv}
	clearEntryPullState(e)

	if _, ok := inv.PullResultID(uri); ok {
		t.Error("clearEntryPullState must drop the pull result ID")
	}
	if ok := inv.RecordPullUnchanged(uri, "rid-1"); ok {
		t.Error("after clear, a formerly-known result ID must no longer match")
	}

	// Nil-safe: an entry with no Invalidator must not panic.
	clearEntryPullState(&poolEntry{root: "/y", language: "go"})
}

// A server process that is restarted owes no answer to a close sent to its
// predecessor: the new one's first publish for the document is its own analysis,
// not a reply to be swallowed. The close reaches the invalidator the way an adapter's
// own announcements do, through its Handle.
func TestClearEntryPullState_ForgetsTheClosesTheOldServerOwed(t *testing.T) {
	c := cache.New(time.Hour, 0)
	defer c.Close()
	inv := cache.NewInvalidator(c)
	uri := "file:///x/a.go"
	payload, _ := json.Marshal(protocol.DocumentEventParams{URI: uri})
	inv.Handle(protocol.MethodPlumbDocumentClosed, payload) // the old process never answered it

	clearEntryPullState(&poolEntry{root: "/x", language: "go", inv: inv})

	pushDiag(t, inv, uri, nil) // the new process: nothing found
	if !inv.Tracked(uri) {
		t.Error("the restarted server's first publish was swallowed as the answer to a close it was never sent")
	}
}

// diagModeFor reads the resolved mode of a pooled entry under the pool lock,
// and returns "" for an entry that is not pooled.
func TestDiagModeFor(t *testing.T) {
	p := &workspacePool{entries: make(map[poolKey]*poolEntry)}
	p.entries[poolKey{"/x", "go"}] = &poolEntry{root: "/x", language: "go", diagMode: diagModePull}
	if got := p.diagModeFor("/x", "go"); got != diagModePull {
		t.Errorf("diagModeFor(/x, go) = %q, want pull", got)
	}
	if got := p.diagModeFor("/nope", "go"); got != "" {
		t.Errorf("diagModeFor(absent) = %q, want empty", got)
	}
}
