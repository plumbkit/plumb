package tools

import (
	"strings"
	"testing"
)

// The inherited source and the narrowed keys are named in the full packet,
// so a tier that is on (or off) with nothing in this checkout's config to
// explain it can be traced (PLAN-575).
func TestFormatProjectGitNotice_NamesTheInheritedSourceAndNarrowing(t *testing.T) {
	ws := "/repo/super/wt"
	st := ProjectGitStatus{
		Workspace:   ws,
		Keys:        []ProjectGitKey{{Key: "git.allow_push", Value: false}, {Key: "git.allow_destructive", Value: true}},
		GitFrom:     "/repo/super",
		GitNarrowed: []string{"git.allow_push"},
	}
	got := formatProjectGitNotice(ws, st, GitPolicy{AllowWrites: true})
	for _, want := range []string{
		"INHERITED", "trusted project config of /repo/super",
		"NARROWED", "tightens git.allow_push",
		// The ignored widening is explained against the inherited policy, not
		// the global one.
		"The policy above is inherited from the trusted config of /repo/super",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("want %q in:\n%s", want, got)
		}
	}

	// Nothing inherited, nothing narrowed, nothing dropped: no notice at all.
	if got := formatProjectGitNotice(ws, ProjectGitStatus{Workspace: ws}, GitPolicy{AllowWrites: true}); got != "" {
		t.Errorf("want no notice, got:\n%s", got)
	}
}

// An untrusted protected_branches that narrowed the list is in force, so it is
// reported as NARROWED and never also as IGNORED (PR #740 review SF2). Names
// it asks for that are missing would be a real drop and are still reported.
func TestFormatProjectGitNotice_ANarrowingListIsNotAlsoIgnored(t *testing.T) {
	ws := "/repo/wt"
	st := ProjectGitStatus{
		Workspace:   ws,
		Keys:        []ProjectGitKey{{Key: "git.protected_branches", Value: []any{"release"}}},
		GitNarrowed: []string{"git.protected_branches"},
	}
	got := formatProjectGitNotice(ws, st, GitPolicy{AllowWrites: true, ProtectedBranches: []string{"main", "master", "release"}})
	if !strings.Contains(got, "NARROWED") || strings.Contains(got, "IGNORED") {
		t.Errorf("a list that narrowed must read NARROWED and not IGNORED:\n%s", got)
	}
	got = formatProjectGitNotice(ws, st, GitPolicy{AllowWrites: true, ProtectedBranches: []string{"main", "master"}})
	if !strings.Contains(got, "IGNORED") {
		t.Errorf("a list whose names are not in force must still be reported as ignored:\n%s", got)
	}
}

func TestBriefGitSource(t *testing.T) {
	st := &SessionStart{}
	if got := st.briefGitSource(); got != "" {
		t.Errorf("no project status: got %q", got)
	}
	st.projectGitFn = func() ProjectGitStatus { return ProjectGitStatus{GitFrom: "/repo/super"} }
	if got := st.briefGitSource(); got != " (inherited from /repo/super)" {
		t.Errorf("briefGitSource = %q", got)
	}
}
