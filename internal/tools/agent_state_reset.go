package tools

// ResetForWorkspaceMove clears the per-agent state a workspace move
// invalidates: what the agent read, its undo history, and the files whose
// diagnostics it is still owed. Every move site calls this one function, so a new
// kind of per-agent state is added here once rather than at each site (the
// owed-diagnostics ledger was first missed at all four).
//
// The record of what the agent WROTE is narrowed to newRoot rather than cleared:
// writes beneath the new root are still its own, and forgetting them made the
// dirty-guard refuse files plumb had just produced (see WriteTracker.RetainUnder).
func ResetForWorkspaceMove(newRoot string, reads *ReadTracker, writes *WriteTracker, undo *UndoStore, owed *DiagLedger) {
	reads.Reset()
	writes.RetainUnder(newRoot)
	undo.Reset()
	owed.Reset()
}
