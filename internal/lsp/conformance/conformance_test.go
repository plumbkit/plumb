package conformance_test

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/plumbkit/plumb/internal/lsp"
	"github.com/plumbkit/plumb/internal/lsp/adapters/gopls"
	"github.com/plumbkit/plumb/internal/lsp/conformance"
	"github.com/plumbkit/plumb/internal/lsp/jsonrpc"
	"github.com/plumbkit/plumb/internal/lsp/lsptest"
	"github.com/plumbkit/plumb/internal/lsp/protocol"
)

// rogueClient wraps a real adapter and additionally emits one notification
// method the lsptest fake does not recognise as part of the standard LSP
// client lifecycle, immediately after Initialized — simulating an adapter
// bug where plumb starts sending a server something it never should. The
// strictness contract says RunConformance must FAIL such an exchange after
// the fact (notifications have no error return a fake could reject with).
type rogueClient struct {
	*gopls.Adapter
	caller jsonrpc.Caller
}

func (r *rogueClient) Initialized(ctx context.Context) error {
	if err := r.Adapter.Initialized(ctx); err != nil {
		return err
	}
	return r.caller.Notify(ctx, "$/rogueNotification", nil)
}

func metaScenario() lsptest.Scenario {
	return lsptest.Scenario{
		Name: "strictness meta scenario", RootURI: "file:///workspace/meta",
		DocumentURI: "file:///workspace/meta/main.go", LanguageID: "go",
		Source: "package main", Mode: lsptest.Push,
		Diagnostic: protocol.Diagnostic{Severity: protocol.SevError, Message: "boom"},
	}
}

// runIsolated executes fn as its own top-level test in a private runner and
// reports whether it passed, WITHOUT the inner verdict propagating to the
// calling test — the stdlib way to assert that a test helper's t.Errorf
// wiring actually fails a test (an ordinary nested t.Run cannot: a failing
// subtest always fails its parent). A failing inner run prints its
// "--- FAIL: …" lines into this package's output; that is expected and does
// not affect the outer verdict.
func runIsolated(name string, fn func(t *testing.T)) (ok bool) {
	return testing.RunTests(
		func(_, _ string) (bool, error) { return true, nil },
		[]testing.InternalTest{{Name: name, F: fn}},
	)
}

// TestRunConformance_FailsOnUnexpectedNotification proves the strictness
// wiring in RunConformance's newAdapter — the t.Cleanup that t.Errorf's when
// the fake recorded an unexpected notification — actually fails a test. A
// future refactor that downgrades the Errorf to a log (or drops the cleanup)
// turns the doomed inner run green and this meta-test red.
func TestRunConformance_FailsOnUnexpectedNotification(t *testing.T) {
	// Positive control first: the identical scenario through the plain
	// adapter passes, so a failure below is attributable ONLY to the rogue
	// notification.
	clean := runIsolated("control-clean-adapter", func(t *testing.T) {
		conformance.RunConformance(t, func(c jsonrpc.Caller) lsp.Client { return gopls.New(c) }, gopls.DefaultInitParams, metaScenario())
	})
	if !clean {
		t.Fatal("control run with a well-behaved adapter failed — cannot attribute the doomed run's failure to the rogue notification")
	}

	doomed := runIsolated("doomed-rogue-notification", func(t *testing.T) {
		conformance.RunConformance(t, func(c jsonrpc.Caller) lsp.Client {
			return &rogueClient{Adapter: gopls.New(c), caller: c}
		}, gopls.DefaultInitParams, metaScenario())
	})
	if doomed {
		t.Fatal("RunConformance passed although the adapter sent a disallowed notification — the unexpected-notification cleanup no longer fails the test")
	}
}

// capsStrippingClient is an adapter whose handshake leaves out one of the two
// client capabilities plumb advertises to every server. strip edits the params it
// is about to send, the way an adapter that builds its own capabilities would get
// them wrong.
type capsStrippingClient struct {
	*gopls.Adapter
	strip func(*protocol.InitializeParams)
}

func (c *capsStrippingClient) Initialize(ctx context.Context, p protocol.InitializeParams) (*protocol.InitializeResult, error) {
	c.strip(&p)
	return c.Adapter.Initialize(ctx, p)
}

// requestHandlerReplacingClient is an adapter that installs its own server-request
// handler over the shared one, as an adapter that forgot lsp.HandleServerRequest
// (or wrapped it badly) would.
type requestHandlerReplacingClient struct{ *gopls.Adapter }

// TestRunConformance_FailsWhenTheHandshakeOrTheCreateRequestIsWrong proves the two
// rows added for work-done progress fail a test: the one that reads the
// initialize request off the wire, and the one that makes the server's
// window/workDoneProgress/create request and waits for the answer. Each doomed run
// is a gopls adapter broken in exactly one way, and the control (the unbroken
// adapter on the same scenario) must pass, so a failure is attributable to that one
// defect.
func TestRunConformance_FailsWhenTheHandshakeOrTheCreateRequestIsWrong(t *testing.T) {
	run := func(name string, factory conformance.Factory) bool {
		return runIsolated(name, func(t *testing.T) {
			conformance.RunConformance(t, factory, gopls.DefaultInitParams, metaScenario())
		})
	}
	if !run("control-clean-adapter", func(c jsonrpc.Caller) lsp.Client { return gopls.New(c) }) {
		t.Fatal("control run with a well-behaved adapter failed: a failure below cannot be attributed to the one defect each run adds")
	}

	for name, factory := range map[string]conformance.Factory{
		"no callHierarchy capability": func(c jsonrpc.Caller) lsp.Client {
			return &capsStrippingClient{Adapter: gopls.New(c), strip: func(p *protocol.InitializeParams) { p.Capabilities.TextDocument.CallHierarchy = nil }}
		},
		"callHierarchy dynamicRegistration true": func(c jsonrpc.Caller) lsp.Client {
			return &capsStrippingClient{Adapter: gopls.New(c), strip: func(p *protocol.InitializeParams) {
				p.Capabilities.TextDocument.CallHierarchy = &protocol.CallHierarchyClientCapabilities{DynamicRegistration: true}
			}}
		},
		"no workDoneProgress capability": func(c jsonrpc.Caller) lsp.Client {
			return &capsStrippingClient{Adapter: gopls.New(c), strip: func(p *protocol.InitializeParams) { p.Capabilities.Window = nil }}
		},
		"create refused with method-not-found": func(c jsonrpc.Caller) lsp.Client {
			a := &requestHandlerReplacingClient{Adapter: gopls.New(c)}
			c.SetRequestHandler(func(_ context.Context, method string, _ json.RawMessage) (any, error) {
				return nil, &jsonrpc.MethodNotFoundError{Method: method}
			})
			return a
		},
		"create never answered": func(c jsonrpc.Caller) lsp.Client {
			a := &requestHandlerReplacingClient{Adapter: gopls.New(c)}
			// Only the create hangs, so no other row can be what fails this run.
			c.SetRequestHandler(func(ctx context.Context, method string, _ json.RawMessage) (any, error) {
				if method != protocol.MethodWorkDoneProgressCreate {
					return nil, &jsonrpc.MethodNotFoundError{Method: method}
				}
				<-ctx.Done()
				return nil, ctx.Err()
			})
			return a
		},
	} {
		if run(name, factory) {
			t.Errorf("%s: RunConformance passed an adapter broken in just that way", name)
		}
	}
}
