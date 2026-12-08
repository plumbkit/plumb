package stats

// db_session_outcomes.go — the outcome half of the context-hint holdout
// (PLAN-573): what a conversation's own tool calls say about how its work went,
// so `plumb hooks uptake` can put the hint arm's sessions beside the holdout
// arm's on more than "did it name the hinted file".
//
// Three things are measured per conversation, over the calls plumb can
// attribute to it (the same attribution the follow-through proxy uses, see
// agentInputsSQL), from the start of the window onwards:
//
//   - the read-type calls before its first successful edit,
//   - its edit attempts and how many of them ended in an error,
//   - the wall time from its first call to its first successful edit.
//
// A "successful edit" is an edit-type call that succeeded and was not a
// preview: find_replace and the symbol-edit tools default dry_run to true, so a
// call to one that did not say dry_run:false changed nothing and is not an
// edit. A call that errored is an edit attempt whether or not it was a preview:
// the error is the signal. Everything below is read-only.

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"slices"
	"time"
)

// outcomeReadTools are the read-type calls the "reads before the first edit"
// measure counts: every call that reads code to find out what to change.
// context_for_task counts like any other. The question is whether a hint
// lowers the cost of getting to an edit, and a hint that swaps four reads for
// one context_for_task saved three reads, not four. Leaving it out would score
// that session at zero and bias the measure toward the hint arm.
var outcomeReadTools = []string{
	"read_file", "read_multiple_files", "read_symbol", "search_in_files",
	"find_files", "file_outline", "workspace_search", "topology_search",
	"context_for_task", "find_references", "get_definition", "explain_symbol",
	"lsp_query", "topology_explore",
}

// outcomeEditTools are the edit-type calls: every tool that changes source
// text. The symbol tools count too, because a session whose first change was
// an insert_after_symbol or a rename_symbol did make its first edit there.
// rename_file and delete_file move or remove whole files and are left out;
// run_command can change files too but says nothing about which, so it is not
// counted either.
// Kept here, not imported, because stats sits below internal/tools; the tools
// package pins these names against its registry, so a rename cannot silently
// zero a measure.
var outcomeEditTools = []string{
	"edit_file", "write_file", "find_replace", "transaction_apply", "replace_symbol_body",
	"insert_before_symbol", "insert_after_symbol", "rename_symbol", "move_symbol",
	"safe_delete_symbol",
}

// OutcomeTools returns the read-type and edit-type tool names the session
// outcome measures count, for the tools package's registry pin.
func OutcomeTools() (reads, edits []string) {
	return slices.Clone(outcomeReadTools), slices.Clone(outcomeEditTools)
}

// SessionOutcome is what one conversation's attributable calls say about how
// its work went. A plain value: safe to copy, never shared. A conversation with no attributable call has no entry at all.
type SessionOutcome struct {
	// FirstCall is the conversation's first attributable call of any tool.
	FirstCall time.Time
	// FirstEdit is its first successful, non-preview edit; the zero time when
	// it never made one. ReadsBeforeEdit is meaningful only when it is set.
	FirstEdit       time.Time
	ReadsBeforeEdit int
	// EditAttempts counts edit-type calls that errored or really edited;
	// FailedEdits is the errored ones.
	EditAttempts int
	FailedEdits  int
}

// sessionOutcomesSQL attributes calls to conversations exactly as agentInputsSQL
// does (its doc comment is the rule), for every conversation in ?1 at once: ?1 is
// a JSON array of conversation ids, ?2 the window's start in milliseconds, ?3 the
// read-type tools, ?4 the edit-type tools and ?5 the tools whose dry_run defaults
// to true, each a JSON array. The differences are that it looks at every call
// from ?2 onwards rather than one agent's window, and that a conversation owns
// its subagents' stamped calls too: the holdout arm is a property of the
// conversation, so its outcome is the conversation's, whoever did the work.
//
// Query plan (EXPLAIN QUERY PLAN, pinned by TestSessionOutcomes_QueryPlanIsKeyed):
// every access to tool_calls is a keyed search — the window and the two stamped
// branches through idx_tc_called_at, a connection's declarations, stamps and
// unstamped calls through idx_tc_session — and conversation ids are matched
// through an automatic covering index on `convs`. That makes the cost one pass
// over the window however many conversations ask (about a second for 120k
// attributable calls), not a query per conversation. Four spellings are
// load-bearing and none of them changes a result, so none would be noticed:
//
//   - convs and starts are MATERIALIZED. Inlined, json_each is rescanned for
//     every call row, and `starts`, which declared_by joins to itself, is
//     evaluated twice and each time probed per connection: five times slower
//     over 120k calls. The other CTEs are used once; measured, a hint on them
//     changes nothing.
//   - win says INDEXED BY idx_tc_called_at. Unaided, the planner walks all of
//     idx_tc_session to get its DISTINCT without a sort, and so reads the whole
//     table for a window of it.
//   - starts compares +sd.tool. Unaided, it probes idx_tc_tool_dur for every
//     connection, so each one is matched against every session_start there is.
//   - There is no index on logical_agent, so the stamped branches filter inside
//     the called_at range; they cannot search by it.
const sessionOutcomesSQL = `
WITH convs AS MATERIALIZED (SELECT value AS conv FROM json_each(?1)),
reads_t AS (SELECT value AS tool FROM json_each(?3)),
edits_t AS (SELECT value AS tool FROM json_each(?4)),
previews_t AS (SELECT value AS tool FROM json_each(?5)),
win AS (
  SELECT DISTINCT session_id FROM tool_calls INDEXED BY idx_tc_called_at
   WHERE called_at >= ?2 AND logical_agent = ''
),
starts AS MATERIALIZED (
  SELECT sd.session_id,
         CASE WHEN json_valid(sd.input_json) THEN json_extract(sd.input_json, '$.session_id') END AS declared
    FROM win CROSS JOIN tool_calls sd ON sd.session_id = win.session_id
   WHERE +sd.tool = 'session_start'
),
declared_by AS (
  SELECT k.session_id, k.conv
    FROM (SELECT DISTINCT st.session_id, v.conv FROM starts st JOIN convs v ON v.conv = st.declared) k
    JOIN starts st ON st.session_id = k.session_id
   GROUP BY k.session_id, k.conv
  HAVING COUNT(*) = COUNT(st.declared)
     AND SUM(st.declared <> k.conv AND substr(st.declared, 1, length(k.conv) + 1) <> k.conv || '/') = 0
),
held AS (
  SELECT b.session_id, b.conv FROM declared_by b
   WHERE NOT EXISTS (SELECT 1 FROM tool_calls sk
                      WHERE sk.session_id = b.session_id AND sk.logical_agent <> ''
                        AND sk.logical_agent <> b.conv
                        AND substr(sk.logical_agent, 1, length(b.conv) + 1) <> b.conv || '/')
),
mine AS (
  SELECT v.conv, tc.id, tc.called_at, tc.tool, tc.success, tc.input_json
    FROM tool_calls tc JOIN convs v ON v.conv = tc.logical_agent
   WHERE tc.called_at >= ?2
  UNION ALL
  -- A subagent's stamped id is '<conversation>/<agent>'; the agent part holds no
  -- '/', so the conversation is everything before the LAST one.
  SELECT v.conv, tc.id, tc.called_at, tc.tool, tc.success, tc.input_json
    FROM tool_calls tc
    JOIN convs v ON v.conv = substr(tc.logical_agent, 1, length(rtrim(tc.logical_agent, replace(tc.logical_agent, '/', ''))) - 1)
   WHERE tc.called_at >= ?2 AND instr(tc.logical_agent, '/') > 0
  UNION ALL
  SELECT h.conv, tc.id, tc.called_at, tc.tool, tc.success, tc.input_json
    FROM held h JOIN tool_calls tc ON tc.session_id = h.session_id AND tc.logical_agent = ''
   WHERE tc.called_at >= ?2
),
typed AS (
  SELECT m.conv, m.id, m.called_at, m.success,
         m.tool IN (SELECT tool FROM reads_t) AS is_read,
         m.tool IN (SELECT tool FROM edits_t) AS is_edit,
         -- Only an edit call's input is parsed. An input cut at the storage cap is
         -- not valid JSON and falls back to the tool's own default.
         CASE WHEN m.tool NOT IN (SELECT tool FROM edits_t) THEN 0
              WHEN json_valid(m.input_json) THEN
                   CASE json_type(m.input_json, '$.dry_run')
                        WHEN 'true' THEN 1 WHEN 'false' THEN 0
                        ELSE m.tool IN (SELECT tool FROM previews_t) END
              ELSE m.tool IN (SELECT tool FROM previews_t) END AS preview
    FROM mine m
),
ranked AS (
  SELECT t.*,
         ROW_NUMBER() OVER (PARTITION BY conv ORDER BY called_at, id) AS n,
         (is_edit AND (success = 0 OR preview = 0)) AS attempt,
         (is_edit AND success = 1 AND preview = 0) AS good
    FROM typed t
),
marked AS (
  SELECT r.*, MIN(CASE WHEN good THEN n END) OVER (PARTITION BY conv) AS first_edit_n FROM ranked r
)
SELECT conv,
       MIN(called_at),
       MIN(CASE WHEN n = first_edit_n THEN called_at END),
       COALESCE(SUM(is_read AND n < first_edit_n), 0),
       COALESCE(SUM(attempt), 0),
       COALESCE(SUM(attempt AND success = 0), 0)
  FROM marked
 GROUP BY conv`

// SessionOutcomes measures every conversation in sessions from the window's
// start onwards, keyed by conversation id. A conversation with no attributable
// call is absent from the result, never a zero entry: no evidence is not a
// session that did nothing. nil-safe.
func (d *DB) SessionOutcomes(sessions []string, from time.Time) (map[string]SessionOutcome, error) {
	if d == nil || len(sessions) == 0 {
		return nil, nil
	}
	ids, err := json.Marshal(sessions)
	if err != nil {
		return nil, fmt.Errorf("stats: session outcomes: %w", err)
	}
	readsJSON, _ := json.Marshal(outcomeReadTools)
	editsJSON, _ := json.Marshal(outcomeEditTools)
	previewsJSON, _ := json.Marshal(previewByDefaultAmong(outcomeEditTools))
	rows, err := d.db.Query(sessionOutcomesSQL, string(ids), from.UnixMilli(), string(readsJSON), string(editsJSON), string(previewsJSON))
	if err != nil {
		return nil, fmt.Errorf("stats: session outcomes: %w", err)
	}
	defer rows.Close()
	out := map[string]SessionOutcome{}
	for rows.Next() {
		var (
			conv                      string
			first                     int64
			firstEdit                 sql.NullInt64
			reads, attempts, failures int
		)
		if err := rows.Scan(&conv, &first, &firstEdit, &reads, &attempts, &failures); err != nil {
			return nil, fmt.Errorf("stats: session outcomes: %w", err)
		}
		o := SessionOutcome{FirstCall: time.UnixMilli(first), EditAttempts: attempts, FailedEdits: failures}
		if firstEdit.Valid {
			o.FirstEdit, o.ReadsBeforeEdit = time.UnixMilli(firstEdit.Int64), reads
		}
		out[conv] = o
	}
	return out, rows.Err()
}

// previewByDefaultAmong are the tools in names whose dry_run defaults to true,
// read from the one list the context report keeps pinned to the tool schemas.
func previewByDefaultAmong(names []string) []string {
	var out []string
	for _, n := range names {
		if previewByDefault[n] {
			out = append(out, n)
		}
	}
	return out
}
