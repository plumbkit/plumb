package cli

import (
	"context"
	"testing"

	"github.com/plumbkit/plumb/internal/config"
	"github.com/plumbkit/plumb/internal/sessionstate"
)

// Round-2 review of #535: the LEGACY-HEAL branch of the bounded retry (a v3
// record with a name and no session ID, whose name was held by a live session
// at reconnect) converges too, and must restore declarations the same way.
func TestDeclarationsRestoreWhenALegacyHealConverges(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	store := config.NewStore(config.Defaults())
	ss := openStateStore(t)
	// A live session holds the name; it persists nothing, so it reserves nothing.
	holder := newConnSession(context.Background(), detectTestPool(), nil, store, nil, nil, newSharedBudgets())
	t.Cleanup(holder.close)
	if _, err := holder.renameSession("legacy-stag"); err != nil {
		t.Fatalf("holder rename: %v", err)
	}
	const proxyID = "proxy-513-legacy"
	if err := ss.SaveIdentity(proxyID, sessionstate.Identity{Name: "legacy-stag"}); err != nil {
		t.Fatalf("save legacy record: %v", err)
	}

	s, retry := newPersistSessionGated(t, store, ss, proxyID)
	if s.recovery() != recoveryDegraded {
		t.Fatalf("precondition: the held legacy name must degrade the restore, got %q", s.recovery())
	}
	if err := ss.RecordDeclaredLinkage(proxyID, "conv-late"); err != nil {
		t.Fatalf("record declaration: %v", err)
	}
	holder.close()

	retry.awaitConverged(t)
	if got := s.recovery(); got != recoveryEstablished {
		t.Fatalf("the legacy heal converged to %q, want established", got)
	}
	s.recordLogicalAgentCall("conv-late")
	s.recordLogicalAgentCall("other")
	if err := s.refuseSharedStateChange(context.Background(), "write_file", "conv-late"); err != nil {
		t.Errorf("a declaration written while degraded was not restored by the legacy heal: %v", err)
	}
	if err := s.refuseSharedStateChange(context.Background(), "write_file", "other"); err == nil {
		t.Error("control: an undeclared identity must be refused")
	}
}
