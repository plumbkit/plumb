package cli

// conn_attach_oninit.go — the OnInit workspace attach ladder.
//
// Split from conn_attach.go: that file owns the individual attach primitives,
// this one owns the ORDER they are tried in. The order is the security-relevant
// part — getting it wrong sent a relative-path write into the wrong repository —
// so it lives on its own, next to its own tests (conn_attachoninit_test.go).

import (
	"context"
	"fmt"

	"github.com/plumbkit/plumb/internal/lsppool"
	"github.com/plumbkit/plumb/internal/mcp"
	"github.com/plumbkit/plumb/internal/paths"
	"github.com/plumbkit/plumb/internal/sessionstate"
)

// attachOnInit runs the workspace attach ladder for a newly-initialised
// connection — a fresh client, or the same `plumb serve` proxy reconnecting to a
// restarted daemon. Every rung is first-wins, so the first that resolves a root
// wins and the rest no-op. The order is the contract; see conn_attach_hint.go.
//
// A pin whose origin is session_start deliberately outranks the client's roots.
// Ranking roots first meant a daemon restart silently undid an explicit re-pin —
// and the roots attach then overwrote the stored pin, so a later relative-path
// write resolved against the client's launch directory and landed in the wrong
// repository. Roots is where the client happened to start; a session_start
// workspace is one the caller actually chose.
//
// A roots-origin pin does not outrank roots: there the client is the newer
// authority (it may have switched folders while the daemon was down). A legacy
// row carries no origin and is treated the same way, so upgrading an existing
// database changes nothing until the next deliberate re-pin.
func (s *connSession) attachOnInit(ctx context.Context, request mcp.RequestFn) {
	pin, pinOK := s.loadConnectionPinRow()

	// Rung 1: the persisted session_start pin. The connection's rows are the
	// record a restart routes from, so the row outranks the serve's replayed pin
	// below: the daemon wrote it on an accepted call, where the replay is a claim
	// any MCP client can make. A row recorded FROM such a claim stays one
	// (unverifiedClaim), so restoring it grants no more than the claim did.
	if pinOK && pin.Source == sessionstate.PinSourceSessionStart {
		rctx := ctx
		if pin.Unverified {
			rctx = withUnverifiedClaim(ctx)
		}
		s.attachReplayedPin(rctx, pin.Workspace, pin.Source)
	}

	// Rung 1b: the proxy replayed the caller's session_start workspace, used only
	// when the database holds no pin for this connection at all: [session]
	// persist_state off, or a serve whose rows retention reclaimed after it had
	// been gone for the whole TTL.
	//
	// It arrives in the initialize `_meta` of whatever process spoke to the
	// daemon, and the daemon CANNOT tell a `plumb serve` proxy replaying an
	// accepted session_start from any other MCP client that simply set the key
	// (issue #318). The rung therefore keeps its RANK over client roots, which is
	// the whole point of the restart fix, but not the one power genuinely unique
	// to a declaration: #306's exemption letting session_start pin the home
	// directory, or a directory CONTAINING one, and so admit every credential
	// under it to the boundary. Asking the containment guard with an unprivileged
	// origin is how that exemption is withheld at attach, and attaching it as an
	// unverified claim withholds it from every policy rebuild too, and from the
	// row it is recorded in.
	//
	// Where the row was reclaimed, every lower rung refuses a wide root as well
	// (roots and the workspace pre-pin are weaker origins), so the caller must
	// declare the workspace again. Never WIDER, and with serve starting unattached
	// unless --workspace/PLUMB_WORKSPACE is given, the only rung left below the
	// pre-pin is first-tool-call path seeding, which needs an ABSOLUTE tool path.
	// It is pinned by TestOnInit_UndeclaredFallbackLeavesWideRootUnattached (no
	// hint set) and by the workspace-hint tests beside it.
	var refusedReplay string
	if replayed := s.view().replayedPin; replayed != "" && !pinOK && s.workspace() == "" {
		if err := lsppool.WideRootErr(replayed, sessionstate.PinSourceUnknown); err != nil {
			refusedReplay = replayed
			s.log().Info("daemon: replayed _meta pin not honoured over the unauthenticated proxy channel (issue #318)",
				"root", replayed, "reason", err)
		} else {
			s.attachReplayedPin(withUnverifiedClaim(ctx), replayed, sessionstate.PinSourceSessionStart)
		}
	}
	if s.workspace() == "" {
		// Only ask the client for roots when nothing stronger has pinned us —
		// roots/list is a synchronous round-trip that can block.
		s.attachWorkspace(ctx, rootFromRoots(ctx, request, s.log()))
	}
	if s.workspace() == "" && pinOK {
		// A roots-origin or legacy pin: the rung that keeps a roots-less client
		// (e.g. Claude Desktop) from coming back unpinned after a restart.
		s.attachReplayedPin(ctx, pin.Workspace, pin.Source)
	}
	if s.workspace() == "" {
		// Last resort: the explicit serve workspace pre-pin
		// (--workspace/PLUMB_WORKSPACE; Detect-validated, never persisted as the
		// sticky pin). A serve started without one stores no hint and stays
		// unattached here — session_start pins it — before first-tool-call path
		// seeding, which needs an absolute tool path.
		s.attachFromHint(ctx)
	}
	s.reportUnbackedReplay(refusedReplay)
}

// loadConnectionPinRow returns the connection-level pin row recorded under this
// proxy session, with who chose it and whether it was an unverified claim.
// Gated like persistPin; a store that cannot be read reports none.
func (s *connSession) loadConnectionPinRow() (sessionstate.PinRow, bool) {
	v := s.view()
	if !s.namePersistEnabled(v) {
		return sessionstate.PinRow{}, false
	}
	st, err := s.sessionState.LoadRoutingState(v.proxySessionID)
	if err != nil || st.ConnectionPin == nil || st.ConnectionPin.Workspace == "" {
		if err != nil {
			s.log().Debug("daemon: load pin failed", "err", err)
		}
		return sessionstate.PinRow{}, false
	}
	return *st.ConnectionPin, true
}

// reportUnbackedReplay surfaces a refused wide replayed pin that nothing else
// restored, so the operator learns the session is not attached where its client
// asked — and can act on it.
//
// It deliberately does NOT accuse the client of forgery, because the daemon
// cannot tell. A wide claim is left uncorroborated by at least four routes, and
// three of them are plumb's own doing:
//
//   - the client forged the `_meta` key and never ran session_start;
//   - the caller DID declare it, but the one-time #318 sweep removed the row
//     (sweepLegacyWidePins) — this release causes exactly that, once;
//   - the caller DID declare it, but the startup TTL prune removed the row
//     (it runs with no live exemption, default 1440 minutes);
//   - the row survived but restoreRootIntact declined it, or the re-pin failed.
//
// An earlier draft asserted "no persisted session_start pin names that root",
// which is false in the last case and blames the caller in the middle two. The
// message now states what was observed and what to do about it; the remedy is
// the same either way, so nothing is lost by not guessing.
//
// Comparison is canonical, not textual: the proxy replays the workspace ARGUMENT
// it observed, while the persisted row holds the resolved root, so two spellings
// of one directory would otherwise read as "uncorroborated".
func (s *connSession) reportUnbackedReplay(refused string) {
	if refused == "" {
		return
	}
	if ws := s.workspace(); ws != "" && paths.Canonical(ws) == paths.Canonical(refused) {
		return // something restored the same root; the claim needs no attention
	}
	s.log().Warn("daemon: a home-containing workspace was claimed over the unauthenticated initialize _meta channel and refused, and no persisted pin restored it — re-declare it with session_start if it is yours, or treat it as a client claiming a workspace nobody asked for (issue #318)",
		"claimed", refused, "attached", s.workspace())
	// The remedy names force: a peer on a multiplexed connection may already hold
	// an explicit pin, in which case the plain call is refused by the sticky-pin
	// guard (issue #182) AND that refusal overwrites this message — so the reader
	// would lose the explanation before learning the next step.
	s.markBoundaryViolation(fmt.Sprintf(
		"the home-containing workspace %s was claimed over the initialize _meta channel and refused, and no persisted pin restored it; call session_start({workspace: %q}) to declare it deliberately (add force: true if this connection already holds another explicit pin) — issue #318", refused, refused))
}

// attachReplayedPin attaches a workspace restored from a persisted pin, keeping
// the origin the pin was stored with so the attach cannot demote it.
//
// It resolves through repinWorkspaceFrom, not attachWorkspacePin, because that
// path synthesises a root when pool.Detect finds no marker. attachWorkspacePin
// would instead give up and leave the connection unattached, dropping through to
// the roots rung and silently reinstating the very bug this ladder exists to
// prevent — for every project without a .git or .plumb marker.
//
// The pin is verified first (restoreRootIntact): both a deleted root and one
// whose resolution drifted (a subdirectory arg replayed raw by an older proxy,
// an alias spelling, markers removed since the pin was taken) would otherwise
// attach whatever ancestor the detect walk climbs to — silently WIDER than the
// workspace the caller chose. A failed verification drops the pin instead and
// lets the ladder fall through to its lower rungs.
func (s *connSession) attachReplayedPin(ctx context.Context, root string, origin sessionstate.PinSource) {
	if root == "" {
		return
	}
	if _, _, intact := s.restoreRootIntact(root); !intact {
		s.dropPin(root, origin)
		return
	}
	if _, err := s.repinWorkspaceFrom(ctx, root, "", origin, pinTriggerRestore, false); err != nil {
		s.log().Warn("daemon: restoring persisted pin failed", "root", root, "err", err)
		return
	}
	s.log().Info("daemon: workspace restored from persisted pin", "root", root, "source", string(origin))
}
