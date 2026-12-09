package stats

import "testing"

// The git tool reads `status -s` as status plus args (PLAN-600), so the trace
// detector counts it as the read it was.
func TestReadOnlyGit_ReadsTheVerb(t *testing.T) {
	for in, want := range map[string]bool{
		`{"subcommand":"status"}`:          true,
		`{"subcommand":"status -s"}`:       true,
		`{"subcommand":"git diff --stat"}`: true,
		`{"subcommand":"worktree add"}`:    false,
		`{"subcommand":"commit"}`:          false,
		`{"subcommand":"git"}`:             false,
		`{"subcommand":""}`:                false,
		`not json`:                         false,
	} {
		if got := readOnlyGit(TraceCall{Tool: "git", InputJSON: in}); got != want {
			t.Errorf("%s: %v, want %v", in, got, want)
		}
	}
}
