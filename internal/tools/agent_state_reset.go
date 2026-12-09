package tools

// ResetForWorkspaceMove clears the per-agent state a workspace move
// invalidates: what the agent read and wrote, its undo history, and the files
// whose diagnostics it is still owed. Every move site calls this one function,
// so a new kind of per-agent state is added here once rather than at each site
// (the owed-diagnostics ledger was first missed at all four).
func ResetForWorkspaceMove(reads *ReadTracker, writes *WriteTracker, undo *UndoStore, owed *DiagLedger) {
	reads.Reset()
	writes.Reset()
	undo.Reset()
	owed.Reset()
}
