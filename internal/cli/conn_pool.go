package cli

// invalidatePoolLanguages is applyProjectConfig's nil-safe entry to
// InvalidateLanguageConfig. A method rather than an inline guard because
// applyProjectConfig sits at the gocyclo limit, and "this session has no pool
// wired" is a degraded-start fact, not a decision belonging in a reload sequence.
func (s *connSession) invalidatePoolLanguages(workspace string) {
	if s.pool == nil {
		return
	}
	s.pool.InvalidateLanguageConfig(workspace)
	// The project's [lsp.<lang>] overrides may have changed what the running
	// servers under it should be: restart exactly those.
	s.pool.ReconfigureRoot(workspace)
}

// lspPoolSummary is daemon_info's pool row; "" when no pool is wired.
func (s *connSession) lspPoolSummary() string {
	if s.pool == nil {
		return ""
	}
	return s.pool.BudgetSummary()
}
