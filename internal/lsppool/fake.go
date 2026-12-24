package lsppool

import (
	"context"
	"encoding/json"
	"time"

	"github.com/plumbkit/plumb/internal/cache"
	"github.com/plumbkit/plumb/internal/config"
	"github.com/plumbkit/plumb/internal/lsp"
	"github.com/plumbkit/plumb/internal/lsp/protocol"
	"github.com/plumbkit/plumb/internal/xcodebsp"
)

// This file is for the tests of packages that use a pool: it assembles one whose
// servers are fakes, which no other package can do from outside. Production code
// calls New.

// FakeOptions describes a pool built by NewFake.
type FakeOptions struct {
	// Languages are active, whatever is installed on this machine.
	Languages []Language
	// Base is the global config. Left zero, no project config is read and every
	// root has exactly Languages.
	Base config.Config
	// IdleGrace is how long a server outlives its last lease.
	IdleGrace time.Duration
	// XcodeRunner replaces the commands that set up an Xcode build server, and
	// makes restarting sourcekit-lsp do nothing.
	XcodeRunner xcodebsp.Runner
}

// NewFake builds a pool of fakes. A language whose Command is a real
// executable is still started when a test acquires it on a root that has no
// AddFakeServer.
func NewFake(o FakeOptions) *Pool {
	p := &Pool{
		entries:    make(map[poolKey]*Entry),
		baseCtx:    context.Background(),
		cacheTTL:   time.Minute, // mirrors production: a zero TTL would panic cache.New's ticker
		langs:      o.Languages,
		baseConfig: o.Base,
		idleGrace:  o.IdleGrace,
	}
	if o.XcodeRunner != nil {
		p.xcode = poolXcodeState{runner: o.XcodeRunner, restart: func(string) error { return nil }}
	}
	return p
}

// FakeServer is a language server that never ran.
type FakeServer struct {
	Client      lsp.Client // nil: the server is still warming
	Diagnostics *cache.Invalidator
	DiagMode    string
	GoWorkOff   string
	StartedAt   time.Time
	Progress    []json.RawMessage // $/progress notifications the server has sent
}

// AddFakeServer makes s the server of root for language and returns its entry.
func (p *Pool) AddFakeServer(root, language string, s FakeServer) *Entry {
	cfg, _ := p.cfgFor(language)
	e := &Entry{
		root: root, language: language, lspCfg: cfg, Client: &clientProxy{}, Diagnostics: s.Diagnostics,
		diagMode: s.DiagMode, goWorkOff: s.GoWorkOff, startedAt: s.StartedAt,
	}
	if s.Client != nil {
		e.Client.set(s.Client)
	}
	for _, raw := range s.Progress {
		e.progress.Handle(protocol.MethodProgress, raw)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.entries[poolKey{root, language}] = e
	return e
}

// ServerState reads the entry of root for language: the leases held on it and
// the config its server was started with. ok is false when there is none.
func (p *Pool) ServerState(root, language string) (leases int, cfg config.LSPConfig, ok bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	e, ok := p.entries[poolKey{root, language}]
	if !ok {
		return 0, config.LSPConfig{}, false
	}
	return e.refs, e.lspCfg, true
}
