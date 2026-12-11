package cli

// conn_repin.go — the deliberate workspace re-pin machinery and the sticky-pin
// guard (issue #182). Split from conn_attach.go by responsibility: that file
// owns first attach and language detection; this one owns how an already-
// attached connection switches (or refuses to switch) workspaces.

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"time"

	"github.com/plumbkit/plumb/internal/mcp"
	"github.com/plumbkit/plumb/internal/paths"
	"github.com/plumbkit/plumb/internal/session"
	"github.com/plumbkit/plumb/internal/sessionstate"
	"github.com/plumbkit/plumb/internal/tools"
	"github.com/plumbkit/plumb/internal/tools/txlog"
)

// repinStickyRemedy is the actionable next step for a refused sticky re-pin
// (issue #182). It is shared, word-for-word, between the refusal error
// returned to the caller and the HealthMessage recorded for the dashboard
// (issue #358) — extracted into one const so a future edit to either surface
// cannot silently leave the other stale.
// It is kept SHORT on purpose: it is rendered into the dashboard's alert
// widget, which elides the middle of a long message and keeps the tail — so a
// remedy that runs on loses its own advice and preserves only the force
// sentence, which is the one this wording exists to demote.
const repinStickyRemedy = "If agents share this connection, stamp each one's calls (Claude Code: `plumb hooks install claude-code`; else per-call _meta) to keep pins apart, or run one plumb serve per agent. Use force: true only if you are switching this connection deliberately, or the agent that set the pin has finished."

// repinContestedRemedy replaces repinStickyRemedy once this connection's pin has
// been force-taken between projects repeatedly (see conn_pin_contest.go).
//
// The ordinary remedy leads with force: true, and on a contested connection that
// sentence is the engine of the problem it is answering — both sides read it and
// both sides force, which is how a pin came to change hands fourteen times in
// thirty-five minutes. Here the caller is told what actually separates agents,
// and force is kept (the daemon cannot know which undeclared agent is entitled to
// the workspace, so refusing outright would strand real work) but demoted to a
// last resort with a condition on it.
const repinContestedRemedy = "This connection's pin has already been force-taken back and forth between projects, so forcing again would displace whichever agent holds it now. Stamp each agent's calls (Claude Code: `plumb hooks install claude-code`; else per-call _meta) or run one plumb serve per agent. Use force: true only if you are certain no other agent is using this connection."

// repinRemedy picks the next step a refused re-pin is given. One chooser, used
// by BOTH surfaces of the refusal — the error the caller reads and the health
// message the operator reads — so the two cannot drift into recommending
// different things (issue #358).
func (s *connSession) repinRemedy() string {
	if s.pinContested() {
		return repinContestedRemedy
	}
	return repinStickyRemedy
}

// errConnClosed reports a re-pin abandoned because the connection closed
// before it could take the mutation lane (issue #514).
var errConnClosed = errors.New("repin: the connection has closed")

// repinWorkspace deliberately switches the connection to a different workspace.
// Unlike attachWorkspace (idempotent, first-wins — the safe default for
// auto-resolution), this is driven only by an explicit session_start workspace
// argument: an unambiguous declaration of intent. It tears down the previous
// workspace's per-session subsystems (quality runner, topology store, LSP
// routing) and re-attaches the new root, so a connection reused across
// conversations (e.g. Claude Desktop) is no longer permanently welded to the
// first project it touched. The ad-hoc boundary guard on other path tools is
// unaffected — only this deliberate bootstrap call re-pins.
//
// folder may be any absolute path inside the target project. It is resolved to
// a workspace root via pool.Detect; when no marker is found the folder itself
// becomes the workspace (SynthesiseRoot), so an explicit pin always succeeds.
// It is session_start's re-pin callback (WithRepin), so it reports the resolved
// root together with which pin moved — see repinReport (issue #517).
//
// langOverride, when a non-empty active language, forces the primary language
// instead of the detected one — for an ambiguous project (e.g. an Xcode app with
// no SwiftPM Package.swift) where the agent knows the language detection cannot
// infer. An unknown, disabled or uninstalled override is now REFUSED rather
// than ignored: silently keeping the detected language told the caller its
// declaration had been honoured when it had not, and an agent that asked for
// Python and was answered with HTML had nothing to read that said otherwise.
// Only session_start supplies an override; the roots and reconnect paths pass
// "", so no automatic path can be broken by the refusal.
//
// force overrides the sticky-pin guard (issue #182): once this connection's pin
// was set by an explicit session_start, a conflicting re-pin to a DIFFERENT root
// is refused unless force is set — a multiplexed peer agent sharing this
// connection must not silently steal the pin the caller deliberately chose.
// The refusal error names the remediation (retry with force: true), so a new
// conversation deliberately switching projects still can, one round-trip later.
func (s *connSession) repinWorkspace(ctx context.Context, folder, langOverride string, force, connectionScope bool) (tools.RepinReport, error) {
	var (
		out repinOutcome
		err error
	)
	if connectionScope {
		out, err = s.repinConnection(ctx, folder, langOverride, force)
	} else {
		out, err = s.repinWorkspaceFrom(ctx, folder, langOverride, sessionstate.PinSourceSessionStart, pinTriggerLive, force)
	}
	if err != nil {
		return tools.RepinReport{}, err
	}
	// Which pin moved is decided here and nowhere the result's _meta can see it
	// afterwards, so say it now: toolResultMeta must tell the serve proxy whether
	// this call moved the CONNECTION's pin, which is the only one it replays (#527).
	mcp.NoteResultMeta(ctx, mcp.MetaPinScopeKey, string(out.scope))
	return s.repinReport(ctx, out), nil
}

// repinWorkspaceFrom is repinWorkspace with the pin origin made explicit.
// onRootsChanged shares this machinery but is NOT a session_start re-pin: the
// client moved its folder, which is a weaker signal than a workspace the caller
// named. Recording both as session_start would let a stale roots answer outrank
// a deliberate pin on the next reconnect — the bug this distinction exists to
// prevent.
//
// The returned root is the REQUESTED folder's resolved root. On the one path
// where the request is silently not honoured — a live roots-driven re-pin kept
// off an explicit pin — it therefore differs from the pin the connection still
// holds; the only such caller (onRootsChanged) discards the value.
//
// Besides the root, the outcome records which pin moved, that pin's previous
// root and which agents' shards followed it (issue #517). The choice between
// the caller's shard and the connection's pin is made here, so this is the
// only place that can report it.
func (s *connSession) repinWorkspaceFrom(ctx context.Context, folder, langOverride string, origin sessionstate.PinSource, trigger pinTrigger, force bool) (repinOutcome, error) {
	folder = paths.URIToPath(folder)
	if folder == "" || folder == "/" {
		return repinOutcome{}, fmt.Errorf("repin: empty workspace path %q", folder)
	}
	// A RELATIVE workspace is refused rather than resolved. The only anchor
	// available here is the daemon's working directory, and the daemon is a
	// singleton whose cwd belongs to whichever client happened to spawn it — so
	// "." from a client means that client's directory, which is not the one the
	// daemon would use. Resolving it produces a confidently wrong project (issue
	// #181's silent cross-repository write); refusing costs one corrected call.
	//
	// Without this, detection and the boundary policy disagreed: pool.detect
	// resolved the relative seed against the daemon cwd and the pin SUCCEEDED,
	// then NewPathPolicy dropped the non-absolute root it produced, leaving a
	// policy with no roots that refused every path including the workspace's own
	// files.
	//
	// Same reasoning as UnattachedWorkspaceError, one level up: a path argument is
	// refused when there is no workspace to anchor it to, and a workspace is
	// refused when there is nothing to anchor IT to.
	if !filepath.IsAbs(folder) {
		return repinOutcome{}, fmt.Errorf(
			"repin: workspace %q is relative, so it names no particular directory. "+
				"Pass an absolute path: the daemon is shared between clients and its working "+
				"directory belongs to whichever one started it, so resolving %q here would "+
				"pin a project you did not name",
			folder, folder,
		)
	}
	root, language, err := s.pool.Detect(folder)
	synthetic := err != nil
	if synthetic {
		// No .plumb/marker/.git found — the folder itself becomes the workspace.
		// Only a session_start-origin call is an explicit declaration; a
		// roots-driven re-pin (the client's reported folder set changed) is not,
		// so a client that starts reporting $HOME as a root cannot pin the whole
		// home directory — SynthesiseRoot refuses it and the pin stays put.
		root = s.pool.SynthesiseRoot(folder, origin == sessionstate.PinSourceSessionStart)
		if root == "" {
			return repinOutcome{}, fmt.Errorf("refusing to pin %s as a workspace from a non-explicit source (%s): it is the home directory, so pinning it would put every credential file under it inside the boundary. Call session_start({workspace: %q}) if you really mean it", folder, pinSourceLabel(origin), folder)
		}
		language = LanguageNone
	}
	// Drift guard (issue #347): on the restore path, `folder` here is exactly
	// the root restoreRootIntact already verified resolves to itself — but this
	// Detect/SynthesiseRoot call is a SECOND, uncached filesystem walk, run only
	// to recover the language and synthetic split restoreRootIntact does not
	// return. If a marker was added or removed above `folder` in the interval
	// between the two calls, `root` here can differ from what was verified, and
	// undeclaredWideRootErr below never catches it — it exempts
	// PinSourceSessionStart outright, which is exactly the origin every restore
	// carries. Refuse the drift here, before that exemption ever applies. A live
	// trigger is untouched: rung 1b's declared-wide-root restore still works.
	if err := restoreDriftErr(folder, root, trigger); err != nil {
		return repinOutcome{}, err
	}
	// Containment guard (issue #306): SynthesiseRoot above refuses a
	// home-IDENTITY root for a non-explicit origin, but a root CONTAINING a
	// home directory synthesises to itself — and a detected wide root (the
	// non-synthetic branch) never passes through that check at all. Both are
	// refused here, where the origin is in scope; an explicit session_start
	// still succeeds (issue #182).
	if err := undeclaredWideRootErr(root, origin); err != nil {
		return repinOutcome{}, err
	}
	// root is canonical here — both Detect and SynthesiseRoot resolve symlinks
	// (issue #263) — which is what lets the sticky-pin guard below recognise a
	// re-pin naming the SAME project by a different spelling as the no-op it is,
	// rather than refusing it as a peer trying to steal the pin.
	// A language override cannot be honoured per agent, so an agent with a shard
	// is refused BEFORE the override is validated. Validating first would send it
	// to `plumb enable-lsp` for a language no override on this connection can
	// ever apply — work done on the strength of an error, only to be refused on
	// the retry.
	if err := s.refuseShardLanguageOverride(ctx, langOverride); err != nil {
		return repinOutcome{}, err
	}
	langForced := false
	if langOverride != "" {
		if err := s.languageOverrideErr(root, langOverride); err != nil {
			return repinOutcome{}, err
		}
		language = langOverride
		langForced = true
	}
	// On a shared connection the re-pin is PER-AGENT: the agent identified in ctx
	// moves its own shard (pin, language, boundary policy, fresh trackers/undo),
	// leaving the connection-level pin and every peer agent untouched — the
	// actual issue #182 fix. The connection-level attachOrRepinTo below runs only
	// for an unattributed re-pin (roots, restore) or a non-shared connection.
	if s.repinShard(ctx) != nil {
		prev, _, refused := s.repinAgent(ctx, root, language, origin, force)
		if refused != nil {
			return repinOutcome{}, refused
		}
		// The agent's workspace question is settled, so drop any pending-refusal
		// marker an earlier attempt left. Both this branch and the connection
		// branch below are settling paths for the CALLER, whichever scope the
		// pin landed on.
		s.clearDeclarationRefused(mcp.LogicalAgentFromCtx(ctx))
		// The caller now resolves against the root its shard was just set to:
		// peers move only their own shards, and a connection move never drags a
		// shard its agent chose.
		return repinOutcome{root: root, scope: tools.PinScopeAgent, from: prev, effective: root}, nil
	}
	// The sticky-pin guard (issue #182) lives inside attachOrRepinTo's mutation
	// lane: after the root resolution above, so a requested path that resolves
	// to the current root is never falsely refused, and on the view under
	// mutation, so a concurrent re-pin can never land between the refusal
	// decision and the pin move. The previous root comes out of that same lane.
	prevConnRoot, changed, err := s.attachOrRepinTo(ctx, root, language, origin, trigger, force, synthetic, langForced)
	if err != nil {
		return repinOutcome{}, err
	}
	s.attributeConnectionPin(ctx, root, origin, trigger)
	// A pin nobody chose may now be the sole conversation's (conn_pin_chooser.go).
	s.adoptUnchosenPin()
	// A caller routed here resolves against the connection, which this move
	// left at root. repinConnection corrects it for an agent keeping its own pin.
	out := repinOutcome{root: root, scope: tools.PinScopeConnection, from: prevConnRoot, effective: root}
	if changed {
		s.applyProjectConfig(root)
		// Shards seeded from the old connection pin follow the move,
		// so a seeded agent is not left refusing its next legitimate call off a
		// stale sticky root.
		out.followed = s.followConnectionShards(prevConnRoot, connScopeMover(ctx))
	}
	s.clearDeclarationRefused(mcp.LogicalAgentFromCtx(ctx))
	return out, nil
}

// attributeConnectionPin records a pin that landed on the CONNECTION under the
// logical agent that asked for it, so that agent's shard — built later, once a
// peer turns the connection shared — restores the workspace it actually chose
// (issue #468).
//
// The pin lands on the connection whenever the caller is the only identity the
// connection has seen (sharedWith counts one, so repinShard declines), and
// persistPin then files it under the connection-level agent id alone: nothing
// remembers WHO made it. logicalAgentState.seen lives on the connection, so a
// proxy reconnect empties it while proxySessionID — and every persisted
// per-agent row — survives. The moment a peer declares itself, shardFor seeds
// this agent's new shard from loadPinForAgent: a row left from before the
// reconnect, naming a project the agent has since left, which overrides the
// connection's current pin. That stale row outranked the live pin the agent had
// just made, so every workspace-relative call silently resolved against the
// wrong checkout, and the re-pin back was refused as sticky with force: true —
// unsafe on exactly the pooled connection where this arises — as the only
// remedy.
//
// Only a LIVE EXPLICIT session_start is attributed: a roots notification or a
// reconnect replay carries no caller, and writing either into an agent's row
// would file the connection's own resolution as that agent's deliberate choice.
// An unidentified caller is a no-op inside persistPinForAgentID.
//
// The language recorded is the one actually ACQUIRED, not Detect's raw value —
// the rule the connection-level persist already follows, because the two differ
// on a failed acquire or a monorepo root electing a child primary, and a shard
// seeded from this row must not claim a server the connection never got.
func (s *connSession) attributeConnectionPin(ctx context.Context, root string, origin sessionstate.PinSource, trigger pinTrigger) {
	if trigger != pinTriggerLive || origin != sessionstate.PinSourceSessionStart {
		return
	}
	s.persistPinForAgentID(mcp.LogicalAgentFromCtx(ctx), root, s.view().acquiredLanguage, origin)
}

// attachOrRepinTo points the connection at root, tearing down any previous
// workspace's per-session subsystems first so the start* helpers (which no-op
// when already started) re-create them for the new root. Returns changed=true
// when the root actually changed (false on a no-op re-pin to the same root).
// language is the LSP language for root, or LanguageNone. The whole
// teardown-and-reattach runs under the one mutation lane so readers never see
// a half-switched view.
//
// The sticky-pin guard (issue #182) is enforced here, inside the mutation
// lane: a non-nil error means the re-pin was refused and the pin is untouched.
// A live roots-driven re-pin against an explicit pin is instead a silent keep
// (changed=false, refused=nil, pin untouched). Checking on the view under
// mutation (rather than a snapshot taken before the lane) closes the
// check-then-act window — two racing explicit re-pins serialise, the first
// lands and makes the pin sticky, and the second is refused rather than
// silently replacing it.
//
// synthetic records whether root was synthesised (no marker found), so the
// session record keeps its Synthetic flag truthful across re-pins and restore
// replays instead of hardcoding false. langForced marks language as an
// explicit, active session_start override — the only signal allowed to
// re-acquire on a same-root call (see the no-op branch).
//
// prevRoot is the connection's root as the lane found it, read under the same
// mutation that moves it. The caller reports it as the pin's previous root and
// re-seeds followers from it: a root read before the lane can be stale by then,
// so two racing re-pins to one target both reported moving the pin, and shards
// seeded at an intermediate root were neither followed nor counted (#517).
func (s *connSession) attachOrRepinTo(ctx context.Context, root, language string, origin sessionstate.PinSource, trigger pinTrigger, force, synthetic, langForced bool) (prevRoot string, changed bool, refused error) {
	live := s.mutateLive(func(v *sessionView) {
		prev := v.acquiredRoot
		prevRoot = prev
		if err := s.refuseAnonymousForcedMove(ctx, v, prev, root, trigger, force); err != nil {
			refused = err
			return
		}
		if handled, err := s.stickyPinHolds(ctx, v, origin, prev, root, trigger, force); handled {
			refused = err
			return
		}
		// No-op when the root does not change, UNLESS the caller explicitly
		// forced a different primary language (an active session_start
		// `language` arg) — only that declared intent re-acquires on the same
		// root. Detect-vs-acquired drift — a failed LSP acquire (acquired
		// none), a monorepo root electing a child primary, a content-sniffed
		// root — must never let a REDUNDANT same-root session_start take the
		// teardown path and reset the read/write/undo trackers.
		if root == prev && (!langForced || language == v.acquiredLanguage) {
			// Nothing to re-acquire — but an explicit session_start still UPGRADES
			// the pin's recorded origin. Without this, a session_start(workspace=B)
			// for a B already attached from client roots would leave the stored
			// origin as roots, and a later restart whose client roots point
			// elsewhere would beat the deliberate pin — so the persisted-pin channel
			// would not be correct on its own (independent of the proxy replay).
			// Promotion is one-way: a same-root roots notification (origin !=
			// session_start) is skipped here, so it can never demote a session_start
			// pin.
			if origin == sessionstate.PinSourceSessionStart {
				// Persist the language actually acquired, not Detect's raw value
				// — on this branch they can differ (drift cases above).
				s.persistPin(v.proxySessionID, root, v.acquiredLanguage, v.session.PersistState, origin)
				// The root did not move, so pinAt/pinPrev stand; only the provenance
				// origin/label is upgraded — making the pin sticky from here on.
				// Rebuild the policy so boundary errors quote the new label.
				v.pinVia = pinViaLabel(origin, trigger)
				v.pinOrigin = origin
				v.policy = s.buildPathPolicy(v)
				// Naming a pin nobody chose makes it the caller's; one a
				// conversation chose stays that conversation's.
				if v.pinChooser == "" {
					s.setPinChooserLocked(v, pinChooserFor(ctx, origin, trigger))
				}
				// A successful explicit session_start naming the CURRENT root is
				// the natural health probe: clear a "blocked" mark left by a
				// refused steal attempt (or a fumbled path), just as the
				// root-changed branch below does — the victim's own re-pin must
				// heal the session, not only a forced switch.
				session.Patch(s.sessionID(), func(info *session.Info) {
					info.Health = ""
					info.HealthMessage = ""
				})
				// A second caller declaring the same root now relies on it too, so
				// the pin is no longer one agent's own: a later forced move by its
				// first owner would otherwise count as displacing nobody.
				s.pinContest.share(mcp.LogicalAgentFromCtx(ctx))
			}
			return
		}
		changed = true
		// A forced move off a root someone deliberately pinned is a DISPLACEMENT,
		// not a switch. Recorded HERE, before the policy is rebuilt below, so this
		// very re-pin's policy already carries the contested verdict it may have
		// just produced — otherwise the displaced agent's next boundary error would
		// still quote the advice that caused the displacement. Announced at the END
		// of this closure, after the session.Patch that clears Health, which would
		// otherwise wipe the mark the displacement just earned. The "is this a
		// displacement at all?" question lives inside the helper, on the view it is
		// judging.
		by := mcp.LogicalAgentFromCtx(ctx)
		justContested := s.recordForcedDisplacement(v, prev, root, by, force)
		if root == prev {
			// Only the language changed: the pin stays where another caller may
			// have set it, so this is a join, not a claim.
			s.pinContest.share(by)
		} else {
			s.claimConnectionPin(origin, by)
		}
		s.logLanguageOverrideBreadcrumb(v, prev, root, language, langForced)
		// The pinned LS reference (if any) for the workspace we are leaving;
		// released at the end once the new root is acquired, so the pool can reclaim
		// the old server after its idle grace if no other session holds it.
		prevRef := v.lsRefRoot
		prevRefLang := v.lsRefLang
		v.lsRefRoot = ""
		v.lsRefLang = ""
		if v.qualityRunner != nil {
			v.qualityRunner.Stop()
			v.qualityRunner = nil
		}
		v.topologyStore = nil // pool stores are shared; just re-Acquire (the pool drains idle ones)
		// Per-session read/write tracking is workspace-relative: plumb has read and
		// written nothing in the new project yet, so the dirty-guard and strict-mode
		// read check must start clean rather than inherit the old root's paths. A
		// same-root language switch changes no file, so every read, write and undo
		// record is still valid and stays.
		if root != prev {
			tools.ResetForWorkspaceMove(s.readTracker, s.writeTracker, s.undoStore, s.owedDiag)
		}
		s.clearHintSeen()

		lang, adapter, discovered, adapters := s.resolvePrimaryLSP(ctx, v, root, language, true)
		language = lang
		// Acquire-before-release: the new root is pinned above before we drop the
		// old one, so even a re-pin back to a recently-left root never races teardown.
		if prevRef != "" {
			s.pool.release(prevRef, prevRefLang)
		}
		detectedLanguage := detectedLabel(root, language, discovered, s.store.Current())
		v.discoveredLangs = distinctLanguages(discovered)
		v.acquiredRoot = root
		v.acquiredLanguage = language
		recordPinProvenance(v, origin, trigger, prev, force)
		v.lastCfgMtime = time.Time{}
		// Rehydrate AFTER the Reset() above, keyed by the NEW root, so a re-pin to a
		// different workspace can never restore the old project's reads. Re-persist
		// the pin for the switched-to root.
		s.rehydrateReads(v.proxySessionID, root, v.session.PersistState)
		s.persistPin(v.proxySessionID, root, language, v.session.PersistState, origin)
		if root != prev { // a language change keeps the pin, and who chose it
			s.setPinChooserLocked(v, pinChooserFor(ctx, origin, trigger))
		}
		s.startQualityRunner(v, root)
		s.startTopologyIndexer(v, root)
		v.policy = s.buildPathPolicy(v)
		s.warmDepRoots(language)
		recoverWorkspaceTxlog(root, func(ws string) {
			txlog.ScanRecording(ws, s.daemonStartedAt, txlogReplayGuard(v.policy), s.txlogRecoverySink(ws))
		})
		cn, cv := v.clientName, v.clientVersion
		session.Patch(s.sessionID(), func(info *session.Info) {
			info.Folder = root
			info.Language = language
			info.DetectedLanguage = detectedLanguage
			info.Adapter = adapter
			info.Adapters = adapters
			info.Synthetic = synthetic
			info.Health = ""
			info.HealthMessage = ""
			if cn != "" {
				info.ClientName = cn
				info.ClientVersion = cv
			}
		})
		s.log().Info("daemon: session re-pinned", "from", prev, "to", root, "language", language, "adapter", adapter,
			"source", pinSourceLabel(origin), "trigger", string(trigger))
		// After the Patch above, which resets Health on a successful re-pin: this
		// re-pin succeeded AND revealed the connection is being fought over, and
		// the second fact outlives the first. A no-op unless this re-pin is the one
		// that flipped the signal.
		s.announceContestedPin(justContested)
	})
	if !live {
		// close() ran first: nothing was acquired, torn down or persisted.
		return "", false, errConnClosed
	}
	return prevRoot, changed, refused
}

// logLanguageOverrideBreadcrumb emits the distinguishing signal for a same-root
// language override on a sticky session_start pin (issue #182). The generic
// "session re-pinned" line below also covers a project switch and cannot tell
// the two apart, and this case tears down and re-acquires the language server
// under a peer on a multiplexed connection. The trackers are KEPT:
// switching a primary changes no file, so every recorded read, write and undo
// entry is still valid, and the line says so — an operator debugging a
// "has not been read" refusal must not be pointed at a reset that did not
// happen.
func (s *connSession) logLanguageOverrideBreadcrumb(v *sessionView, prev, root, language string, langForced bool) {
	if root == prev && langForced && v.pinOrigin == sessionstate.PinSourceSessionStart {
		s.log().Warn("daemon: primary language overridden on a sticky pin — language server re-acquired, read/write/undo trackers kept (issue #182)", "pinned", prev, "language", language, "previous", v.acquiredLanguage)
	}
}

// refuseShardLanguageOverride refuses a `language` argument from an agent that
// holds its own shard, because the primary language server is bound per
// CONNECTION — sessionProxy, the diagnostics invalidator and session.Info are
// all connection-scoped. Honouring it would retarget every peer agent's
// primary, the inverse of what the shards exist for; storing it on the shard
// alone (what plumb used to do) told the caller it had a server it
// did not have.
//
// A request that asks for the primary the connection ALREADY has is not
// refused: it changes nothing, and failing a no-op would make the guidance
// this repo now gives every agent — pass session_id, get a shard — turn a
// harmless re-orientation into an error.
//
// The wording claims only what is known. A shard exists as soon as a SECOND
// identity is counted, and that can be one conversation that cleared and
// minted a new id rather than two live agents, so the refusal says the
// connection is shared BY IDENTITY rather than asserting several agents are
// running.
func (s *connSession) refuseShardLanguageOverride(ctx context.Context, langOverride string) error {
	if langOverride == "" || s.repinShard(ctx) == nil {
		return nil
	}
	return shardLanguageOverrideErr(mcp.LogicalAgentFromCtx(ctx), langOverride, s.acquiredLanguageName())
}

// shardLanguageOverrideErr builds that refusal from the three facts it needs,
// so both of its branches are reachable from a test: a harness where no
// primary is acquired at all cannot otherwise exercise the no-op case, and an
// unexercised branch here is a refusal nobody notices firing on a request that
// changes nothing.
func shardLanguageOverrideErr(agent, langOverride, current string) error {
	if langOverride == current {
		return nil
	}
	return fmt.Errorf("session_start: language %q cannot be honoured for logical agent %q: a primary language server is bound per connection, and this agent works on a pin of its own on it (another identity has been seen, or the connection's pin is not its conversation's), so switching it would retarget every other agent on it. Omit the language argument to keep the connection's primary%s, or run a dedicated plumb serve for this agent and pass language there",
		langOverride, agent, parenthesisedLanguage(current))
}

// parenthesisedLanguage renders " (go)" for a refusal that names the primary
// the connection keeps, or "" when none is acquired.
func parenthesisedLanguage(name string) string {
	if name == "" {
		return ""
	}
	return " (" + name + ")"
}
