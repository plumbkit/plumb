package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/plumbkit/plumb/internal/config"
	"github.com/plumbkit/plumb/internal/memory"
	"github.com/plumbkit/plumb/internal/paths"
	"github.com/plumbkit/plumb/internal/redact"
	"github.com/plumbkit/plumb/internal/stats"
	"github.com/plumbkit/plumb/internal/textfmt"
	"github.com/plumbkit/plumb/internal/tools"
)

// episodicWriteTools are the tools that unconditionally mutate files; a call to
// one counts as a write and contributes its target path(s) to the "touched
// files" list. find_replace is NOT here — it is a write only when it actually
// applies (apply==true); its default dry-run is a read (see isEpisodicWrite).
var episodicWriteTools = map[string]bool{
	"write_file": true, "edit_file": true, "delete_file": true,
	"rename_file": true, "copy_file": true, "transaction_apply": true,
	"rename_symbol": true, "replace_symbol_body": true,
	"insert_before_symbol": true, "insert_after_symbol": true,
	"safe_delete_symbol": true,
}

// episodicSymbolTools are LSP/navigation tools whose `name` argument is a symbol
// worth mentioning in the summary.
var episodicSymbolTools = map[string]bool{
	"find_references": true, "workspace_symbols": true, "get_definition": true,
	"call_hierarchy": true, "type_hierarchy": true, "read_symbol": true,
	"explain_symbol": true,
}

// generateEpisodicSummary builds and persists a rule-based summary of each
// agent's recent activity on this connection. Called when the connection goes
// idle. No-op when generated summaries are disabled for the workspace or there
// is no activity. One agent on the connection gets one summary, as it always
// did; agents sharing it get one each (see episodicBatches).
//
// An agent is summarised only if it has done something since its last summary
// (needsEpisodic): the window is the last 24 hours, so an agent that finished
// earlier is still in it at every later idle spell, and summarising it again each
// time would fill the store and the memory directory with copies of one summary.
func (s *connSession) generateEpisodicSummary() {
	ws := s.view().acquiredRoot
	if ws == "" {
		return
	}
	mcfg := s.memoryConfig()
	if !mcfg.GeneratedSummaries {
		return
	}
	ro, err := stats.SharedReadOnly()
	if err != nil || ro == nil {
		return
	}
	calls, err := ro.ToolCallsForSession(ws, s.sessionID(), time.Now().Add(-24*time.Hour))
	if err != nil || len(calls) == 0 {
		return
	}
	sharedSince, _, err := ro.FirstAgentCallAt(ws, s.sessionID())
	if err != nil {
		// Without it a call cannot be told from one nobody could attribute, and
		// guessing is the misattribution per-agent summaries exist to end.
		slog.Warn("episodic: reading when the connection turned shared failed; no summary written", "err", err)
		return
	}
	batches, err := s.episodicBatches(calls, sharedSince)
	if err != nil {
		slog.Warn("episodic: could not tell whose work this is; no summary written", "err", err)
		return
	}
	var wroteMemory bool
	for _, b := range batches {
		if s.needsEpisodic(ro, ws, b) {
			wroteMemory = s.recordEpisodicBatch(ws, mcfg, b) || wroteMemory
		}
	}
	if wroteMemory {
		s.pruneEpisodicMemories(ws, mcfg)
	}
}

// needsEpisodic reports whether b's author has made a call since the last summary
// recorded under its producer, or has no summary yet. Producers are compared, so a
// conversation that was restarted, evicted or only came back under its identity is
// still the same author, and the author nobody can claim (an empty producer) is
// compared against the workspace's last summary of work no agent could be named
// for, whichever connection left it.
//
// A summary that cannot be looked up is not written: the calls stay in the window,
// so the next idle spell summarises them, whereas writing blind is the copy this
// check exists to prevent.
func (s *connSession) needsEpisodic(ro *stats.DB, ws string, b episodicBatch) bool {
	last, ok, err := ro.LastEpisodicAt(ws, s.view().namespace, b.author.producer)
	if err != nil {
		slog.Warn("episodic: reading the author's last summary failed; none written", "err", err)
		return false
	}
	return !ok || b.newest().After(last)
}

// recordEpisodicBatch persists one agent's summary, in the stats table the
// "Last session" block reads and as a durable memory. A batch with nothing worth
// saying leaves no trace. It reports whether a memory was written.
func (s *connSession) recordEpisodicBatch(ws string, mcfg config.MemoryConfig, b episodicBatch) bool {
	detail := buildEpisodicDetail(b.calls, ws)
	if detail.Summary == "" {
		return false
	}
	summary, _ := redact.Redact(detail.Summary)
	summary = textfmt.ClampBytes(summary, episodicBudget(mcfg))
	s.statsStore.RecordEpisodic(stats.Episodic{
		Namespace:    s.view().namespace,
		Workspace:    ws,
		SessionID:    b.author.producer,
		SessionName:  b.author.name,
		GeneratedAt:  time.Now(),
		Summary:      summary,
		TouchedFiles: detail.Touched,
		ReadCount:    detail.ReadN,
		WriteCount:   detail.WriteN,
	})
	return s.writeGeneratedEpisodicMemory(ws, b.author, summary, detail)
}

// latestEpisodic returns the episodic summary for the workspace the
// session_start "Last session" block shows the caller in ctx: the caller's own
// newest if it has one, since each agent on a shared connection idles into a
// summary of its own and the newest overall is whichever agent idled last;
// otherwise the newest any session left, which is another's. It is the
// caller's own only when it was recorded under the caller's identity
// (ownsEpisodic). A name match is not enough: names are display labels and
// recur. ok=false when summaries are disabled or none exists.
func (s *connSession) latestEpisodic(ctx context.Context, ws string) (tools.EpisodicSummary, bool) {
	if !s.memoryConfig().GeneratedSummaries {
		return tools.EpisodicSummary{}, false
	}
	ro, err := stats.SharedReadOnly()
	if err != nil || ro == nil {
		return tools.EpisodicSummary{}, false
	}
	ns := s.view().namespace
	e, ok, err := ro.LatestEpisodicBy(ws, ns, s.mailboxIdentitiesFor(ctx))
	if err == nil && !ok {
		e, ok, err = ro.LatestEpisodic(ws, ns)
	}
	if err != nil || !ok || e.Summary == "" {
		return tools.EpisodicSummary{}, false
	}
	return tools.EpisodicSummary{
		Activity:    episodicActivity(e.Summary),
		SessionName: e.SessionName,
		At:          e.GeneratedAt,
		Mine:        s.ownsEpisodic(ctx, e.SessionID),
	}, true
}

// ownsEpisodic reports whether a summary recorded under producer is the caller's
// in ctx. A summary is recorded under the producing conversation's mailbox ID
// (agentAuthor), so the test is the caller's mailbox identity, which follows the
// same rule: the connection's ID for the owner wherever it is pinned (its roster
// row ID is only an alias), a conversation's own row ID, and nothing for an
// unattributable caller. The aliases add the predecessor the owner provably
// resumed, and nobody else's. A subagent's work is its conversation's, so the
// subagent is not handed its conversation's summary as its own, and an empty
// producer ID is nobody's.
func (s *connSession) ownsEpisodic(ctx context.Context, producer string) bool {
	return producer != "" && slices.Contains(s.mailboxIdentitiesFor(ctx), producer)
}

// writeGeneratedEpisodicMemory writes one author's summary as a generated memory
// of its own, and reports whether it did: a summary of reads alone leaves none.
// Pruning the oldest is left to the caller, which does it once for all the memories
// an idle spell wrote.
func (s *connSession) writeGeneratedEpisodicMemory(ws string, author episodicAuthor, summary string, detail episodicDetail) bool {
	if len(detail.SourcePaths) == 0 {
		return false
	}
	now := time.Now().UTC()
	name := episodicMemoryName(now, s.sessionID(), author.producer)
	description := "Generated session summary"
	// The memory is read later by any session in the workspace, so it names the
	// session that did the work rather than addressing the reader.
	body := episodicSubject(author.name) + " " + summary + "\n"
	ix := s.memoryIndexLive()
	err := memory.WriteGenerated(ix, ws, name, description, body, memory.Provenance{
		Confidence:    memory.ConfidenceGenerated,
		SourceSession: author.producer,
		SourcePaths:   detail.SourcePaths,
		SourceSymbols: detail.SourceSymbols,
		SourceCalls:   detail.SourceCalls,
		CreatedAt:     now,
	})
	if err != nil {
		slog.Warn("memory: generated episodic write failed", "name", name, "err", err)
		return false
	}
	return true
}

// pruneEpisodicMemories drops the oldest generated episodic memories past the
// configured keep.
func (s *connSession) pruneEpisodicMemories(ws string, mcfg config.MemoryConfig) {
	if _, err := memory.PruneGeneratedEpisodic(s.memoryIndexLive(), ws, mcfg.GeneratedMemoryKeep); err != nil {
		slog.Warn("memory: generated episodic prune failed", "err", err)
	}
}

func episodicBudget(m config.MemoryConfig) int {
	if m.EpisodicBudgetBytes > 0 {
		return m.EpisodicBudgetBytes
	}
	return 1024
}

type episodicDetail struct {
	Summary       string
	Touched       []string
	SourcePaths   []string
	SourceSymbols []string
	SourceCalls   []string
	ReadN         int
	WriteN        int
}

// buildEpisodicDetail derives a one-or-two sentence summary plus the touched-file
// list, read/write counts, and provenance trails from a session's calls. Pure and
// deterministic — no LLM. Single pass: each call's InputJSON is unmarshalled
// exactly once.
func buildEpisodicDetail(calls []stats.Call, workspace string) episodicDetail {
	d := tallyEpisodic(calls, workspace)
	if d.ReadN == 0 && d.WriteN == 0 && len(d.Touched) == 0 {
		return episodicDetail{}
	}
	sort.Strings(d.Touched)
	sort.Strings(d.SourcePaths)
	sort.Strings(d.SourceSymbols)
	sort.Strings(d.SourceCalls)
	d.Summary = renderEpisodic(d.Touched, d.SourceSymbols, d.ReadN, d.WriteN)
	return d
}

// tallyEpisodic does the single unmarshal pass: each call's InputJSON is decoded
// exactly once, classified read-vs-write, and mined for touched paths, source
// paths, called tools, and symbol names.
func tallyEpisodic(calls []stats.Call, workspace string) episodicDetail {
	d := episodicDetail{}
	seenFile := map[string]bool{}
	seenSourcePath := map[string]bool{}
	seenSym := map[string]bool{}
	seenCall := map[string]bool{}
	for _, c := range calls {
		var args map[string]any
		_ = json.Unmarshal([]byte(c.InputJSON), &args) // nil map on error; reads below are nil-safe
		if c.Tool != "" && !seenCall[c.Tool] {
			seenCall[c.Tool] = true
			d.SourceCalls = append(d.SourceCalls, c.Tool)
		}
		if isEpisodicWrite(c.Tool, args) {
			if !c.Success {
				// A failed mutation is not a modification — never report it as a
				// write or a touched/source path in the episodic summary.
				continue
			}
			d.WriteN++
			d.Touched = appendTouched(d.Touched, seenFile, args)
			d.SourcePaths = appendSourcePaths(d.SourcePaths, seenSourcePath, args, workspace)
		} else {
			d.ReadN++
		}
		if episodicSymbolTools[c.Tool] {
			if name, _ := args["name"].(string); name != "" && !seenSym[name] {
				seenSym[name] = true
				d.SourceSymbols = append(d.SourceSymbols, name)
			}
		}
	}
	return d
}

// appendTouched adds the deduped basenames of a write call's paths to touched.
func appendTouched(touched []string, seen map[string]bool, args map[string]any) []string {
	for _, p := range touchedPaths(args) {
		if rel := filepath.Base(paths.URIToPath(p)); rel != "." && rel != "/" && rel != "" && !seen[rel] {
			seen[rel] = true
			touched = append(touched, rel)
		}
	}
	return touched
}

func appendSourcePaths(out []string, seen map[string]bool, args map[string]any, workspace string) []string {
	for _, p := range touchedPaths(args) {
		rel := episodicRelPath(workspace, p)
		if rel == "" || seen[rel] {
			continue
		}
		seen[rel] = true
		out = append(out, rel)
	}
	return out
}

func episodicRelPath(workspace, raw string) string {
	raw = paths.URIToPath(raw)
	if raw == "" {
		return ""
	}
	if filepath.IsAbs(raw) {
		if workspace == "" {
			return filepath.ToSlash(filepath.Clean(raw))
		}
		rel, ok := paths.WorkspaceRel(workspace, raw)
		if !ok || rel == "." {
			return ""
		}
		return rel
	}
	rel := filepath.Clean(raw)
	if rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return ""
	}
	return filepath.ToSlash(rel)
}

// legacyEpisodicPrefix opened every summary stored before attribution: it was
// written into the row, so it addressed whoever read it as the session that did
// the work. Read paths strip it (episodicActivity).
const legacyEpisodicPrefix = "In your last session you "

// episodicActivity is a stored summary as a subject-less predicate, whether the
// row was written before attribution (prefix stripped) or after.
func episodicActivity(summary string) string {
	return strings.TrimPrefix(summary, legacyEpisodicPrefix)
}

// episodicSubject names the session a generated memory describes.
func episodicSubject(name string) string {
	if name == "" {
		return "A session"
	}
	return "Session " + name
}

// renderEpisodic formats the summary from the tallies as a predicate with no
// subject ("modified `a.go` (1 write)."): who did it is decided where it is
// read, against the reader's identity, not baked in here.
func renderEpisodic(touched, symbols []string, readN, writeN int) string {
	var sb strings.Builder
	if len(touched) > 0 {
		fmt.Fprintf(&sb, "modified %s", joinBackticked(touched, 4))
		if writeN > 0 {
			fmt.Fprintf(&sb, " (%d write%s)", writeN, textfmt.Plural(writeN, "", "s"))
		}
	} else {
		fmt.Fprintf(&sb, "ran %d read tool call%s", readN, textfmt.Plural(readN, "", "s"))
	}
	if len(symbols) > 0 {
		fmt.Fprintf(&sb, " and looked at %s", joinBackticked(symbols, 3))
	}
	sb.WriteString(".")
	return sb.String()
}

// isEpisodicWrite reports whether a call mutated files. find_replace is a write
// only when dry_run is explicitly false; its default dry-run is a read.
func isEpisodicWrite(tool string, args map[string]any) bool {
	if tool == "find_replace" {
		dryRun, ok := args["dry_run"].(bool)
		return ok && !dryRun
	}
	return episodicWriteTools[tool]
}

// touchedPaths extracts file paths from a write tool's args: the top-level
// file_path/path/from/to, plus each entry of a transaction_apply's operations[]
// array (whose paths are nested, not top-level).
func touchedPaths(args map[string]any) []string {
	out := stringPaths(args)
	if ops, ok := args["operations"].([]any); ok {
		for _, op := range ops {
			if m, ok := op.(map[string]any); ok {
				out = append(out, stringPaths(m)...)
			}
		}
	}
	return out
}

// stringPaths pulls the file_path/path/from/to/uri string values from one arg map.
func stringPaths(m map[string]any) []string {
	var out []string
	for _, key := range []string{"file_path", "path", "from", "to", "uri"} {
		if v, ok := m[key].(string); ok && v != "" {
			out = append(out, v)
		}
	}
	return out
}

func joinBackticked(items []string, limit int) string {
	if len(items) > limit {
		items = items[:limit]
	}
	quoted := make([]string, len(items))
	for i, it := range items {
		quoted[i] = "`" + it + "`"
	}
	return strings.Join(quoted, ", ")
}
