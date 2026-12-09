package cli

import (
	"context"

	"github.com/plumbkit/plumb/internal/tools"
)

// owedDiagFor returns the owed-diagnostics ledger (PLAN-590,
// internal/tools/post_write_diag_ledger.go) for the logical agent in ctx,
// falling back to the connection's ledger when not shared. Like the read and
// write trackers, a shard's ledger is the agent's own: one agent's unconfirmed
// writes are never reported to a peer.
func (s *connSession) owedDiagFor(ctx context.Context) *tools.DiagLedger {
	if sh := s.shardFor(ctx); sh != nil {
		return sh.owedDiag
	}
	return s.owedDiag
}
