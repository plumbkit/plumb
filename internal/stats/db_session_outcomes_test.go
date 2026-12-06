package stats

import (
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"
)

// outcomesFixture records, in one database, a conversation for every shape the
// three outcome measures must tell apart. Each conversation's calls are offsets
// from t0; from is an hour earlier, so the window holds all of them unless a
// case says otherwise.
func outcomesFixture(t *testing.T) (db *DB, t0, from time.Time) {
	t.Helper()
	db = openFailuresDB(t)
	t0 = time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	from = t0.Add(-time.Hour)
	rec := func(sid, agent, tool, in string, ok bool, at time.Duration) {
		t.Helper()
		if err := db.Record(Call{Workspace: "/w", SessionID: sid, LogicalAgent: agent, Tool: tool, InputJSON: in, Success: ok, CalledAt: t0.Add(at)}); err != nil {
			t.Fatalf("Record: %v", err)
		}
	}
	declare := func(sid, conv string, at time.Duration) {
		rec(sid, "", "session_start", `{"detail":"brief","session_id":"`+conv+`"}`, true, at)
	}
	const s = time.Second

	// plain: an unshared connection its conversation alone declared. Three reads,
	// context_for_task among them, a failed edit, then the first good edit.
	// What follows the edit is not "before" it.
	declare("c-plain", "plain", 0)
	rec("c-plain", "", "read_file", `{}`, true, 5*s)
	rec("c-plain", "", "search_in_files", `{}`, false, 10*s) // a failed read is still a read-type call
	rec("c-plain", "", "context_for_task", `{}`, true, 15*s)
	rec("c-plain", "", "edit_file", `{}`, false, 20*s)
	rec("c-plain", "", "edit_file", `{}`, true, 30*s)
	rec("c-plain", "", "read_file", `{}`, true, 40*s)
	rec("c-plain", "", "edit_file", `{}`, true, 50*s)

	// preview: find_replace and replace_symbol_body default dry_run to true, so a
	// success that never said dry_run:false changed nothing and is no edit and no
	// attempt; edit_file with dry_run:true is a preview too.
	declare("c-preview", "preview", 0)
	rec("c-preview", "", "read_symbol", `{}`, true, 5*s)
	rec("c-preview", "", "find_replace", `{"pattern":"a"}`, true, 10*s)
	rec("c-preview", "", "edit_file", `{"dry_run":true}`, true, 12*s)
	rec("c-preview", "", "read_symbol", `{}`, true, 15*s)
	rec("c-preview", "", "replace_symbol_body", `{"dry_run":false}`, true, 20*s)
	rec("c-preview", "", "find_replace", `{"dry_run":true}`, false, 30*s) // a failed preview is a failed attempt

	// symbol: the symbol-edit tools are edits too, and preview by default. A
	// rename_symbol that never said dry_run:false changed nothing; the
	// insert_after_symbol that did is the first edit.
	declare("c-symbol", "symbol", 0)
	rec("c-symbol", "", "read_file", `{}`, true, 5*s)
	rec("c-symbol", "", "rename_symbol", `{"new_name":"X"}`, true, 10*s)
	rec("c-symbol", "", "read_symbol", `{}`, true, 12*s)
	rec("c-symbol", "", "insert_after_symbol", `{"dry_run":false}`, true, 20*s)

	// truncated: an input cut at the storage cap is not JSON, so the tool's own
	// default decides: find_replace stays a preview, edit_file really edits.
	declare("c-truncated", "truncated", 0)
	rec("c-truncated", "", "find_replace", `{"pattern":"unterminated`, true, 5*s)
	rec("c-truncated", "", "edit_file", `{"new_string":"unterminated`, true, 10*s)

	// readonly: reads only, so no edit and no edit measure.
	declare("c-readonly", "readonly", 0)
	rec("c-readonly", "", "workspace_search", `{}`, true, 5*s)
	rec("c-readonly", "", "read_multiple_files", `{}`, true, 9*s)

	// failing: edits that never succeeded; the failures still count.
	declare("c-failing", "failing", 0)
	rec("c-failing", "", "write_file", `{}`, false, 5*s)
	rec("c-failing", "", "transaction_apply", `{}`, false, 8*s)

	// shared: one connection several conversations stamp, so only stamped calls
	// are anyone's: fam's own declaration, being unstamped, is not credited to it
	// here. fam owns its subagent's calls ('fam/sub1'); rival's are its own.
	rec("c-shared", "fam", "read_file", `{}`, true, 2*s)
	rec("c-shared", "fam/sub1", "topology_search", `{}`, true, 4*s)
	rec("c-shared", "fam/sub1", "edit_file", `{}`, true, 6*s)
	rec("c-shared", "rival", "edit_file", `{}`, true, 7*s)
	rec("c-shared", "fam", "edit_file", `{}`, false, 8*s)
	rec("c-shared", "", "edit_file", `{}`, true, 9*s) // unstamped on a shared connection: nobody's
	declare("c-shared", "fam", -time.Minute)
	rec("c-shared", "famous", "edit_file", `{}`, true, 3*s) // shares fam's prefix, not its family
	// Stamped calls before the window's start are outside it, in either branch
	// that finds them.
	rec("c-shared", "fam", "read_file", `{}`, true, -2*time.Hour)
	rec("c-shared", "fam/sub1", "read_file", `{}`, true, -2*time.Hour)

	// slash: a conversation id with a slash in it, and its subagent.
	rec("c-slash", "ws/conv", "file_outline", `{}`, true, 1*s)
	rec("c-slash", "ws/conv/sub", "find_files", `{}`, true, 2*s)
	rec("c-slash", "ws/conv", "edit_file", `{}`, true, 3*s)

	// early: calls before the window's start are outside it; the first call is the
	// first one inside.
	declare("c-early", "early", -3*time.Hour)
	rec("c-early", "", "read_file", `{}`, true, -2*time.Hour)
	rec("c-early", "", "read_file", `{}`, true, -30*time.Minute) // the window starts at -1h: inside
	rec("c-early", "", "edit_file", `{}`, true, -29*time.Minute)

	// tie: a read and an edit in the same millisecond order by their row ids.
	declare("c-tie", "tie", 0)
	rec("c-tie", "", "read_file", `{}`, true, 5*s)
	rec("c-tie", "", "read_file", `{}`, true, 5*s)
	rec("c-tie", "", "edit_file", `{}`, true, 5*s)
	rec("c-tie", "", "read_file", `{}`, true, 5*s) // recorded after the edit: not before it

	// famheld: a connection a conversation shares with its own subagent and still
	// alone holds. The subagent's stamped read counts once, as the family's stamped
	// call, and not again as one of the connection's.
	declare("c-famheld", "famheld", 0)
	declare("c-famheld", "famheld/sub", 1*s)
	rec("c-famheld", "famheld/sub", "read_file", `{}`, true, 2*s)
	rec("c-famheld", "", "edit_file", `{}`, true, 3*s)
	// undeclared and garbage: a session_start that named no one, or whose input is
	// not JSON, may be somebody unannounced holding the connection too, so neither
	// connection is held and neither conversation is measured.
	declare("c-undeclared", "undeclared", 0)
	rec("c-undeclared", "", "session_start", `{"detail":"brief"}`, true, 1*s)
	rec("c-undeclared", "", "edit_file", `{}`, true, 5*s)
	declare("c-garbage", "garbage", 0)
	rec("c-garbage", "", "session_start", `not json`, true, 1*s)
	rec("c-garbage", "", "edit_file", `{}`, true, 5*s)
	// contested: a connection two conversations declared; its unstamped calls are
	// neither's, so neither is measured.
	declare("c-contested", "contested-1", 0)
	declare("c-contested", "contested-2", 1*s)
	rec("c-contested", "", "edit_file", `{}`, true, 5*s)
	return db, t0, from
}

// sameOutcome compares by instant: the database hands back local times, which
// a struct comparison would tell apart from the same instant in UTC.
func sameOutcome(a, b SessionOutcome) bool {
	return a.FirstCall.Equal(b.FirstCall) && a.FirstEdit.Equal(b.FirstEdit) &&
		a.ReadsBeforeEdit == b.ReadsBeforeEdit && a.EditAttempts == b.EditAttempts && a.FailedEdits == b.FailedEdits
}

func TestSessionOutcomes(t *testing.T) {
	db, t0, from := outcomesFixture(t)
	convs := []string{"plain", "preview", "symbol", "truncated", "readonly", "failing", "fam", "rival", "ws/conv", "early", "tie", "famheld", "contested-1", "undeclared", "garbage", "absent"}
	got, err := db.SessionOutcomes(convs, from)
	if err != nil {
		t.Fatalf("SessionOutcomes: %v", err)
	}
	at := func(d time.Duration) time.Time { return t0.Add(d) }
	const s = time.Second
	for _, c := range []struct {
		name string
		conv string
		want SessionOutcome
	}{
		{"reads before the first good edit; failed attempts counted", "plain", SessionOutcome{
			FirstCall: at(0), FirstEdit: at(30 * s), ReadsBeforeEdit: 3, EditAttempts: 3, FailedEdits: 1,
		}},
		{"a successful preview is no edit and no attempt", "preview", SessionOutcome{
			FirstCall: at(0), FirstEdit: at(20 * s), ReadsBeforeEdit: 2, EditAttempts: 2, FailedEdits: 1,
		}},
		{"a symbol-edit tool's real edit counts, its default preview does not", "symbol", SessionOutcome{
			FirstCall: at(0), FirstEdit: at(20 * s), ReadsBeforeEdit: 2, EditAttempts: 1,
		}},
		{"an input cut at the storage cap takes the tool's default", "truncated", SessionOutcome{
			FirstCall: at(0), FirstEdit: at(10 * s), ReadsBeforeEdit: 0, EditAttempts: 1,
		}},
		{"a conversation that only read has no first edit", "readonly", SessionOutcome{FirstCall: at(0)}},
		{"failures count with no success", "failing", SessionOutcome{FirstCall: at(0), EditAttempts: 2, FailedEdits: 2}},
		{"a conversation owns its subagents' stamped calls, and nobody else's", "fam", SessionOutcome{
			FirstCall: at(2 * s), FirstEdit: at(6 * s), ReadsBeforeEdit: 2, EditAttempts: 2, FailedEdits: 1,
		}},
		{"another conversation on the same connection keeps its own", "rival", SessionOutcome{
			FirstCall: at(7 * s), FirstEdit: at(7 * s), EditAttempts: 1,
		}},
		{"a conversation id with a slash and its subagent", "ws/conv", SessionOutcome{
			FirstCall: at(1 * s), FirstEdit: at(3 * s), ReadsBeforeEdit: 2, EditAttempts: 1,
		}},
		{"calls before the window are outside it", "early", SessionOutcome{
			FirstCall: at(-30 * time.Minute), FirstEdit: at(-29 * time.Minute), ReadsBeforeEdit: 1, EditAttempts: 1,
		}},
		{"a tie in time orders by row id", "tie", SessionOutcome{
			FirstCall: at(0), FirstEdit: at(5 * s), ReadsBeforeEdit: 2, EditAttempts: 1,
		}},
		{"a subagent's stamped call on a held connection counts once", "famheld", SessionOutcome{
			FirstCall: at(0), FirstEdit: at(3 * s), ReadsBeforeEdit: 1, EditAttempts: 1,
		}},
	} {
		if g, ok := got[c.conv]; !ok || !sameOutcome(g, c.want) {
			t.Errorf("%s (%s):\n got %+v (present %v)\nwant %+v", c.name, c.conv, g, ok, c.want)
		}
	}
	// No attributable call is no entry, never a zero one: "absent" made no call at
	// all, "contested-1" shared its connection with a second declared conversation,
	// and "undeclared" and "garbage" held connections somebody unannounced may have
	// shared; plumb cannot tell their unstamped calls apart.
	absent := []string{"absent", "contested-1", "undeclared", "garbage"}
	for _, conv := range absent {
		if o, ok := got[conv]; ok {
			t.Errorf("%s has no attributable call but an entry: %+v", conv, o)
		}
	}
	if len(got) != len(convs)-len(absent) {
		t.Errorf("got %d conversations, want %d (every one but the absent)", len(got), len(convs)-len(absent))
	}
}

// A conversation is only measured from the window's start; moving the start
// past its calls leaves it absent, not zero.
func TestSessionOutcomes_WindowStart(t *testing.T) {
	db, t0, _ := outcomesFixture(t)
	got, err := db.SessionOutcomes([]string{"plain", "tie"}, t0.Add(25*time.Second))
	if err != nil {
		t.Fatalf("SessionOutcomes: %v", err)
	}
	// plain's declaration and first reads precede the window; its connection's
	// unstamped calls are still attributable through the declaration, and what
	// is left starts at the first edit that succeeded inside it.
	if o := got["plain"]; !o.FirstCall.Equal(t0.Add(30*time.Second)) || o.ReadsBeforeEdit != 0 || o.EditAttempts != 2 {
		t.Errorf("plain from +25s = %+v", o)
	}
	if _, ok := got["tie"]; ok {
		t.Error("a conversation whose calls all precede the window was measured")
	}
}

func TestSessionOutcomes_NilAndEmpty(t *testing.T) {
	var nilDB *DB
	if got, err := nilDB.SessionOutcomes([]string{"a"}, time.Time{}); got != nil || err != nil {
		t.Errorf("nil db = %v, %v", got, err)
	}
	db := openFailuresDB(t)
	if got, err := db.SessionOutcomes(nil, time.Time{}); got != nil || err != nil {
		t.Errorf("no sessions = %v, %v", got, err)
	}
}

// OutcomeTools hands out copies, so a caller cannot widen the set the SQL counts.
func TestOutcomeTools_ReturnsCopies(t *testing.T) {
	reads, edits := OutcomeTools()
	reads[0], edits[0] = "tampered", "tampered"
	r2, e2 := OutcomeTools()
	if r2[0] == "tampered" || e2[0] == "tampered" {
		t.Error("OutcomeTools exposed the package's own slices")
	}
	// context_for_task is a read like any other: a hint that swaps four reads
	// for one saved three, not four (PR #741 review).
	if !slices.Contains(r2, "context_for_task") {
		t.Error("context_for_task must count as a read")
	}
}

// scanOfCalls matches a plan line that reads tool_calls whole, as itself or
// through the aliases the query gives it.
var scanOfCalls = regexp.MustCompile(`^SCAN (tool_calls|tc|sd|sk)\b`)

// Every tool_calls access in the query must be a keyed search: the window by
// idx_tc_called_at and a connection by idx_tc_session. Two edits would each turn
// the pass over the window into a pass over the database without changing a
// result, so nothing else would notice: dropping INDEXED BY from `win` (the
// planner then walks idx_tc_session whole, to get its DISTINCT for free), and
// dropping the unary plus on `sd.tool` (it then probes every session_start by
// idx_tc_tool_dur for each connection, instead of the connection's own rows). A
// `convs` or `starts` left unmaterialised shows as the loss of its automatic index.
func TestSessionOutcomes_QueryPlanIsKeyed(t *testing.T) {
	db, _, from := outcomesFixture(t)
	rows, err := db.db.Query("EXPLAIN QUERY PLAN "+sessionOutcomesSQL, `["a"]`, from.UnixMilli(), `["read_file"]`, `["edit_file"]`, `["find_replace"]`)
	if err != nil {
		t.Fatalf("explain: %v", err)
	}
	defer rows.Close()
	var plan []string
	for rows.Next() {
		var id, parent, unused int
		var detail string
		if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
			t.Fatal(err)
		}
		plan = append(plan, detail)
	}
	all := strings.Join(plan, "\n")
	for _, d := range plan {
		if scanOfCalls.MatchString(d) {
			t.Errorf("a scan of tool_calls in the plan: %q\n%s", d, all)
		}
	}
	// The conversation ids are matched through an automatic index on the
	// materialised `convs` (unmaterialised, json_each is rescanned for every call),
	// and declared_by probes the materialised `starts` by connection through
	// another (unmaterialised, it evaluates `starts` twice).
	for _, want := range []string{"idx_tc_called_at (called_at>?)", "idx_tc_session (session_id=?)", "AUTOMATIC COVERING INDEX (conv=?)", "st USING AUTOMATIC COVERING INDEX (session_id=?)"} {
		if !strings.Contains(all, want) {
			t.Errorf("the plan never searches by %s:\n%s", want, all)
		}
	}
	if strings.Contains(all, "idx_tc_tool") {
		t.Errorf("the plan probes by tool, not by connection:\n%s", all)
	}
}
