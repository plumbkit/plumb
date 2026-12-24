package lsppool

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"sync"
	"time"

	"github.com/plumbkit/plumb/internal/config"
	"github.com/plumbkit/plumb/internal/paths"
	"github.com/plumbkit/plumb/internal/tools"
	"github.com/plumbkit/plumb/internal/xcodebsp"
)

type poolXcodeState struct {
	mu      sync.Mutex
	states  map[string]xcodebsp.Status
	running map[string]bool
	runner  xcodebsp.Runner
	restart func(string) error // nil in production; deterministic coordinator test seam
}

func newPoolXcodeState() poolXcodeState {
	return poolXcodeState{
		states:  make(map[string]xcodebsp.Status),
		running: make(map[string]bool),
		runner:  xcodeArgvRunner{},
	}
}

type xcodeArgvRunner struct{}

func (xcodeArgvRunner) Run(ctx context.Context, workdir string, argv []string, timeout time.Duration) (xcodebsp.ExecResult, error) {
	result, err := tools.RunArgv(ctx, workdir, argv, timeout)
	return xcodebsp.ExecResult{
		ExitCode: result.ExitCode,
		Stdout:   result.Stdout,
		Stderr:   result.Stderr,
		TimedOut: result.TimedOut,
	}, err
}

// CanonicalXcodeRoot is the key under which one Xcode build-server flow is
// tracked per project. It ANCHORS a possibly-relative root and delegates the
// resolution to paths.Canonical rather than doing its own.
//
// It used to be Abs + Clean, with no symlink resolution, which made it a
// duplicate answer to "are these two paths the same place" that disagreed with
// paths.Canonical. Because the result is a MAP KEY for the "one flow per root"
// singleflight, disagreeing meant two spellings of one project — a checkout
// reached through a symlinked parent, or /tmp versus /private/tmp on macOS —
// started two concurrent xcodebuild flows against the same directory.
//
// The Abs anchor stays: paths.Canonical returns a relative path unchanged for a
// relative input, so dropping it would reintroduce the divergence for any caller
// that passes one. Same division as internal/fsguard.canonical — anchor here,
// resolve there.
//
// paths.Canonical normalises SYMLINKS only. Two spellings differing just in CASE
// still key separately on a case-insensitive filesystem; resolving that needs a
// per-component directory read and would be wrong on the case-sensitive
// filesystems plumb also runs on.
func CanonicalXcodeRoot(root string) string {
	if abs, err := filepath.Abs(root); err == nil {
		root = abs
	}
	return paths.Canonical(root)
}

// EnsureXcodeBuildServer starts one background configuration flow per canonical
// root. Concurrent sessions observe the same state and never generate/restart twice.
//
// trusted is passed IN rather than looked up here. Configuring the build server
// runs xcodebuild, which runs this repository's own build, so the decision must
// be bound to the [xcode] content the user actually approved. The session
// resolves it at config apply from the same bytes that produced cfg
// (config.ExecTrustedFor); a lookup inside this goroutine would authorise
// against whatever the file said by the time it got scheduled, which is not the
// same question.
func (p *Pool) EnsureXcodeBuildServer(root string, cfg config.XcodeConfig, trusted bool) {
	if root == "" {
		return
	}
	root = CanonicalXcodeRoot(root)
	if !xcodebsp.Inspect(root).IsBareXcode() {
		return
	}
	p.xcode.mu.Lock()
	if p.xcode.running == nil {
		p.xcode.running = make(map[string]bool)
	}
	if p.xcode.states == nil {
		p.xcode.states = make(map[string]xcodebsp.Status)
	}
	if p.xcode.running[root] {
		p.xcode.mu.Unlock()
		return
	}
	p.xcode.running[root] = true
	p.xcode.states[root] = xcodebsp.Status{State: xcodebsp.StateConfiguring}
	p.xcode.mu.Unlock()
	slog.Info("xcode: build-server lifecycle", "workspace", root, "state", xcodebsp.StateConfiguring)

	go func() {
		ctx := p.baseCtx
		if ctx == nil {
			ctx = context.Background()
		}
		status := xcodebsp.Configure(ctx, xcodebsp.ConfigureRequest{
			Root: root, Scheme: cfg.Scheme, Timeout: cfg.Timeout.Duration,
			Enabled: cfg.AutoBuildServer, Trusted: trusted,
		}, p.xcode.runner)
		if status.State == xcodebsp.StateConfiguredNeedsBuildData {
			p.setXcodeStatus(root, status)
			p.setXcodeStatus(root, xcodebsp.Status{State: xcodebsp.StateRestarting, Detail: status.Detail, Selection: status.Selection})
			restart := p.restartSwift
			if p.xcode.restart != nil {
				restart = p.xcode.restart
			}
			if err := restart(root); err != nil {
				status = xcodebsp.Status{State: xcodebsp.StateFailed, Detail: err.Error(), Selection: status.Selection}
			} else {
				status.State = xcodebsp.StateWarming
				status.Detail = "SourceKit-LSP restarted with buildServer.json; build data may still be required"
			}
		}
		p.xcode.mu.Lock()
		p.xcode.states[root] = status
		delete(p.xcode.running, root)
		p.xcode.mu.Unlock()
		slog.Info("xcode: build-server lifecycle", "workspace", root, "state", status.State, "detail", status.Detail)
	}()
}

func (p *Pool) setXcodeStatus(root string, status xcodebsp.Status) {
	root = CanonicalXcodeRoot(root)
	p.xcode.mu.Lock()
	if p.xcode.states == nil {
		p.xcode.states = make(map[string]xcodebsp.Status)
	}
	p.xcode.states[root] = status
	p.xcode.mu.Unlock()
	slog.Info("xcode: build-server lifecycle", "workspace", root, "state", status.State, "detail", status.Detail)
}

// XcodeStatus is the state of root's Xcode build server.
func (p *Pool) XcodeStatus(root string) xcodebsp.Status {
	root = CanonicalXcodeRoot(root)
	p.xcode.mu.Lock()
	defer p.xcode.mu.Unlock()
	return p.xcode.states[root]
}

// XcodeStatusJSON is XcodeStatus for the control socket.
func (p *Pool) XcodeStatusJSON(root string) string {
	status := p.XcodeStatus(root)
	data, err := json.Marshal(status)
	if err != nil {
		return ""
	}
	return string(data) + "\n"
}

// MarkXcodeSemanticProven is called only after a non-empty SourceKit-LSP
// definition, reference, or workspace-symbol response.
func (p *Pool) MarkXcodeSemanticProven(root string) {
	root = CanonicalXcodeRoot(root)
	if !xcodebsp.Inspect(root).BuildServerOK {
		return
	}
	p.setXcodeStatus(root, xcodebsp.Status{
		State:  xcodebsp.StateSemanticProven,
		Detail: "SourceKit-LSP returned a non-empty semantic result",
	})
}

// restartSwift reuses the pool's hibernate/wake lifecycle so refs, the proxy,
// supervisor hooks, and the watcher remain coherent for every attached session.
//
// A call in progress holds a call lease, which hibernation refuses to cut short,
// so the restart waits for running calls to finish — retrying the
// hibernation every restartSwiftLeasePoll, up to restartSwiftLeaseWait — rather
// than failing the moment a query happens to be in flight.
//
// Like awaitReady, this has a SLOW-failure hazard: wakeLocked marks the entry
// waking and returns before the woken Supervisor's first
// OnStart has actually completed. If that OnStart then fails AFTER we stop
// waiting (grace or ctx expiry, below), nobody is left reading readyCh unless
// we hand it to reapOnLateStartFailure — otherwise the entry is left
// waking with a dead proxy (proxy.get() == nil) and gets reused forever.
// removeFailed is the correct healing here too, not a narrower "mark for
// re-restart": wakeLocked reuses the SAME Entry/Supervisor rather than
// building a new one, and the Supervisor's loop already exited on the failed
// first start (no retry), so there is no live process left to keep — only
// eviction lets the NEXT acquire build a genuinely fresh entry. removeFailed is
// idempotent (map-identity guard + closeOnce), so it is safe even if a
// concurrent reapEntry/hibernate already touched this entry.
// restartSwiftLeaseWait bounds how long an explicit Swift restart waits for the
// calls in progress to finish; restartSwiftLeasePoll is how often it retries.
const (
	restartSwiftLeaseWait = 30 * time.Second
	restartSwiftLeasePoll = 20 * time.Millisecond
)

// shutdownCtx is the pool's daemon-lifetime context, or Background outside a
// daemon (tests that build the pool directly).
func (p *Pool) shutdownCtx() context.Context {
	if p.baseCtx == nil {
		return context.Background()
	}
	return p.baseCtx
}

// hibernateForRestart hibernates e for an explicit restart, waiting for calls in
// progress to end. On success it returns with p.mu HELD and e hibernated.
//
// Whether a call lease is what refused the attempt is decided under the same
// p.mu section that refused it. Reading inflight afterwards raced the call's
// end: a call that finished between the refusal and the read made a refusal
// for a lease look like a refusal for some other reason, and the restart
// failed with "entry did not hibernate" when the next attempt would have
// succeeded (a -race CI flake).
func (p *Pool) hibernateForRestart(e *Entry) error {
	deadline := time.Now().Add(restartSwiftLeaseWait)
	for {
		p.mu.Lock()
		teardown := p.beginHibernateLocked(e)
		// beginHibernateLocked refuses a running entry only for a call lease.
		leased := teardown == nil && e.state.running()
		p.mu.Unlock()
		if teardown != nil {
			teardown()
		}
		if p.afterHibernateAttempt != nil {
			p.afterHibernateAttempt()
		}
		p.mu.Lock()
		if e.state == poolHibernated {
			return nil // still holding p.mu
		}
		p.mu.Unlock()
		if !leased || !time.Now().Before(deadline) {
			return errors.New("restarting SourceKit-LSP: entry did not hibernate")
		}
		select {
		case <-p.shutdownCtx().Done():
			return errors.New("restarting SourceKit-LSP: the daemon is shutting down")
		case <-time.After(restartSwiftLeasePoll):
		}
	}
}

func (p *Pool) restartSwift(root string) error {
	e := p.lookup(root, "swift")
	if e == nil {
		return fmt.Errorf("restarting SourceKit-LSP: no Swift pool entry for %s", root)
	}
	if err := p.hibernateForRestart(e); err != nil {
		return err
	}
	if e.cache != nil {
		e.cache.Clear()
	}
	if e.Diagnostics != nil {
		e.Diagnostics.ClearPullState()
	}
	// An explicit restart is a genuine re-negotiation point (possibly a new server
	// build): drop any sticky -32601 downgrade so resolveDiagMode resolves from
	// config again, unlike a hibernation wake which preserves it.
	e.diagDowngraded = false
	ready, err := p.wakeLocked(e)
	p.mu.Unlock()
	if err != nil {
		return fmt.Errorf("restarting SourceKit-LSP: %w", err)
	}
	p.attachWatcher(e)
	ctx := p.baseCtx
	if ctx == nil {
		ctx = context.Background()
	}
	grace := p.startGrace
	if grace <= 0 {
		grace = firstStartGrace
	}
	select {
	case err := <-ready:
		if err != nil {
			return fmt.Errorf("restarting SourceKit-LSP: %w", err)
		}
		return nil
	case <-time.After(grace):
		go p.reapOnLateStartFailure(e, ready)
		return nil
	case <-ctx.Done():
		go p.reapOnLateStartFailure(e, ready)
		return ctx.Err()
	}
}
