package memory

// audit_types.go — the vocabulary of `plumb memory audit` and the one pure rule
// that turns what the audit found into a verdict.
//
// The audit is read-only and stores nothing. It reads a memory's prose, takes
// the code things the prose names (files, directories, symbols, flags, make
// targets), checks each against the repository, and reports which memories look
// out of date. Every type here is plain data so that the CLI can render it as
// text or JSON and tests can build one without a repository.

import (
	"sort"
	"strconv"

	"github.com/plumbkit/plumb/internal/textfmt"
)

// AnchorKind is what an extracted anchor names.
type AnchorKind string

// The anchor kinds the audit extracts from prose.
const (
	AnchorFile   AnchorKind = "file"
	AnchorDir    AnchorKind = "dir"
	AnchorSymbol AnchorKind = "symbol"
	AnchorFlag   AnchorKind = "flag"
	AnchorMake   AnchorKind = "make"
)

// Role says whether an anchor can flag its memory. A subject anchor is the code
// the memory describes: when it changes, the memory may have gone wrong. An
// origin anchor is where a lesson was learnt: the lesson stays true when that
// code changes, so an origin anchor is reported but never flags.
type Role string

// The two roles.
const (
	RoleSubject Role = "subject"
	RoleOrigin  Role = "origin"
)

// AnchorState is what the audit found when it looked at one anchor.
type AnchorState string

// The states an anchor can be in.
const (
	// StateUnchanged: a file or directory that exists and has no commit since
	// the memory's baseline.
	StateUnchanged AnchorState = "unchanged"
	// StateChanged: a file or directory that exists and has at least one commit
	// since the memory's baseline.
	StateChanged AnchorState = "changed"
	// StateResolved: a symbol, flag or make target that exists exactly once. It
	// is checked by name only, so nothing is known about whether it changed.
	StateResolved AnchorState = "resolved"
	// StateUnresolved: the thing is not there (a deleted file, a symbol declared
	// nowhere, a flag no code registers).
	StateUnresolved AnchorState = "unresolved"
	// StateAmbiguous: the name is declared in two or more files, so the memory
	// does not say which one it means.
	StateAmbiguous AnchorState = "ambiguous"
	// StateUndetermined: the audit could not look (a submodule that is not
	// checked out, a repository with no Go sources to check a symbol against, a
	// token that may not be a path at all).
	StateUndetermined AnchorState = "undetermined"
)

// Verdict is the audit's judgement of one memory. It is never "current": the
// strongest claim is ok, meaning at least one anchor was checked and nothing
// found a reason to doubt the memory.
type Verdict string

// The verdicts, in the order the report lists them.
const (
	VerdictSuspect      Verdict = "suspect"
	VerdictUnresolved   Verdict = "unresolved"
	VerdictAmbiguous    Verdict = "ambiguous"
	VerdictUndetermined Verdict = "undetermined"
	VerdictOK           Verdict = "ok"
)

// Verdicts lists every verdict in report order.
var Verdicts = []Verdict{VerdictSuspect, VerdictUnresolved, VerdictAmbiguous, VerdictUndetermined, VerdictOK}

// Flagged reports whether the audit found a concrete reason to doubt a memory
// with this verdict. Undetermined is not flagged: it says the audit could not
// look, which is a different thing from having looked and found a problem.
func (v Verdict) Flagged() bool {
	return v == VerdictSuspect || v == VerdictUnresolved || v == VerdictAmbiguous
}

// rank orders verdicts for sorting; an unknown verdict sorts last.
func (v Verdict) rank() int {
	for i, w := range Verdicts {
		if v == w {
			return i
		}
	}
	return len(Verdicts)
}

// CommitRef names a commit in the report: enough to find it, nothing that moves
// between runs.
type CommitRef struct {
	Hash    string `json:"hash"`
	Date    string `json:"date"`
	Subject string `json:"subject"`
}

// AnchorResult is one anchor and what the audit found.
type AnchorResult struct {
	Kind       AnchorKind  `json:"kind"`
	Ref        string      `json:"ref"`
	Role       Role        `json:"role"`
	State      AnchorState `json:"state"`
	Path       string      `json:"path,omitempty"`    // where it resolved to, when it did
	Commits    int         `json:"commits,omitempty"` // commits since the baseline (changed anchors)
	Last       *CommitRef  `json:"last,omitempty"`    // newest of those commits
	Candidates []string    `json:"candidates,omitempty"`
	Note       string      `json:"note,omitempty"`
}

// RoutingIssue is a `paths:` glob that attaches the memory to nothing.
type RoutingIssue struct {
	Glob string `json:"glob"`
	// Cause is "matches nothing" or "wrong root". A wrong-root glob would match
	// if it carried the submodule prefix the workspace sees its files under.
	Cause   string `json:"cause"`
	Suggest string `json:"suggest,omitempty"` // the prefixed glob, verified to match
}

// The causes a RoutingIssue gives.
const (
	CauseMatchesNothing = "matches nothing"
	CauseWrongRoot      = "wrong root"
)

// AuditEntry is the report for one memory.
type AuditEntry struct {
	Name           string         `json:"name"`
	Source         string         `json:"source"`
	Verdict        Verdict        `json:"verdict"`
	Reason         string         `json:"reason,omitempty"`
	Kind           Kind           `json:"kind"`
	KindSource     string         `json:"kind_source"`
	Role           Role           `json:"role"`
	Baseline       string         `json:"baseline"`
	BaselineSource string         `json:"baseline_source"`
	Anchors        []AnchorResult `json:"anchors"`
	Routing        []RoutingIssue `json:"routing,omitempty"`
}

// AuditSource is one directory of memories the audit read.
type AuditSource struct {
	Label    string `json:"label"`
	Dir      string `json:"dir"`
	Memories int    `json:"memories"`
	// Skipped counts the files the audit left out because they do not describe
	// code: plumb's own episodic summaries and shared findings, and a client's
	// index file.
	Skipped int `json:"skipped"`
	// Unreadable counts the markdown files that could not be read (a dangling
	// symlink, a permission): they are left out and named in the report's limits.
	Unreadable int `json:"unreadable,omitempty"`
	// Missing is true when the directory does not exist.
	Missing bool `json:"missing,omitempty"`
}

// AuditReport is the whole result. It carries no clock reading and no
// duration, so two runs over the same files and history print the same bytes.
type AuditReport struct {
	Workspace string          `json:"workspace"`
	Git       string          `json:"git"` // "ok", or why the audit could not read history
	Sources   []AuditSource   `json:"sources"`
	Counts    map[Verdict]int `json:"counts"`
	Entries   []AuditEntry    `json:"entries"`
	// Limits says what the audit could not determine, so a clean report is not
	// read as more than it is.
	Limits []string `json:"limits"`
}

// SortEntries orders entries by verdict, then source, then name, so the report
// reads worst first and is the same every run. Suspects come busiest first: the
// memory whose anchor has seen the most commits since it was written is the one
// most likely to be wrong.
func SortEntries(entries []AuditEntry) {
	sort.SliceStable(entries, func(i, j int) bool {
		a, b := entries[i], entries[j]
		if ra, rb := a.Verdict.rank(), b.Verdict.rank(); ra != rb {
			return ra < rb
		}
		if a.Verdict == VerdictSuspect {
			if ca, cb := a.busiest(), b.busiest(); ca != cb {
				return ca > cb
			}
		}
		if a.Source != b.Source {
			return a.Source < b.Source
		}
		return a.Name < b.Name
	})
}

// busiest is the most commits any of the memory's own (subject) anchors has seen
// since the baseline.
func (e AuditEntry) busiest() int {
	most := 0
	for _, a := range e.Anchors {
		if a.Role == RoleSubject && a.State == StateChanged {
			most = max(most, a.Commits)
		}
	}
	return most
}

// Tally counts entries per verdict. Every verdict has a key, so the report's
// shape does not depend on what was found.
func Tally(entries []AuditEntry) map[Verdict]int {
	counts := make(map[Verdict]int, len(Verdicts))
	for _, v := range Verdicts {
		counts[v] = 0
	}
	for _, e := range entries {
		counts[e.Verdict]++
	}
	return counts
}

// JudgeInput is what Judge needs: why history could not be read (empty when it
// could), why the memory's date cannot support an ok (Baseline.Doubt, empty when
// it can) and the anchors with their roles and states.
type JudgeInput struct {
	Blind   string
	Doubt   string
	Anchors []AnchorResult
}

// Judge turns anchor results into one verdict and the reason for it.
//
// Precedence is suspect, unresolved, ambiguous, undetermined, ok, and only
// subject anchors count towards the first three: an origin anchor is
// information. Ok needs evidence. It takes a subject file or directory that was
// compared with history (a symbol checked by name cannot show change), or, for
// a memory whose anchors are all origin, any anchor that could be checked at
// all. A memory with nothing to check is undetermined, never ok: the audit must
// not say "fine" about something it could not see. So is one whose date cannot
// support it (in.Doubt): suspect, unresolved and ambiguous do not depend on the
// date and stand, but "nothing changed since" needs a date to be measured from.
func Judge(in JudgeInput) (Verdict, string) {
	if in.Blind != "" {
		return VerdictUndetermined, in.Blind
	}
	t := tallyAnchors(in.Anchors)
	switch {
	case t.changed > 0:
		return VerdictSuspect, strconv.Itoa(t.changed) + textfmt.Plural(t.changed, " anchored file or directory changed", " anchored files or directories changed") + " since the baseline"
	case t.unresolved > 0:
		return VerdictUnresolved, strconv.Itoa(t.unresolved) + textfmt.Plural(t.unresolved, " anchor no longer resolves", " anchors no longer resolve")
	case t.ambiguous > 0:
		return VerdictAmbiguous, strconv.Itoa(t.ambiguous) + textfmt.Plural(t.ambiguous, " anchor names", " anchors name") + " more than one declaration"
	case len(in.Anchors) == 0:
		return VerdictUndetermined, "no anchors found in the text"
	case in.Doubt != "":
		return VerdictUndetermined, in.Doubt
	case t.compared > 0 || (t.checked > 0 && allOrigin(in.Anchors)):
		return VerdictOK, ""
	default:
		return VerdictUndetermined, "no file or directory anchor to compare with history"
	}
}

// anchorTally is what Judge counts: the subject anchors in each bad state, the
// subject files and directories compared with history, and every anchor that
// could be looked at.
type anchorTally struct {
	changed, unresolved, ambiguous, compared, checked int
}

func tallyAnchors(anchors []AnchorResult) anchorTally {
	var t anchorTally
	for _, a := range anchors {
		if a.State == StateUndetermined {
			continue
		}
		t.checked++
		if a.Role == RoleOrigin {
			continue
		}
		switch a.State {
		case StateChanged:
			t.changed++
			t.compared++
		case StateUnchanged:
			t.compared++
		case StateUnresolved:
			t.unresolved++
		case StateAmbiguous:
			t.ambiguous++
		}
	}
	return t
}

func allOrigin(anchors []AnchorResult) bool {
	for _, a := range anchors {
		if a.Role != RoleOrigin {
			return false
		}
	}
	return true
}
