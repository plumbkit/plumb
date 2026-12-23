package cli

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/plumbkit/plumb/internal/history"
	"github.com/plumbkit/plumb/internal/mcp"
	"github.com/plumbkit/plumb/internal/stats"
	"github.com/plumbkit/plumb/internal/tools"
)

// fileWritesLookback bounds how many recorded writes to one path a commit of the
// caller's own changes follows back. A file written more often since its last commit is
// refused there, not guessed at.
const fileWritesLookback = 512

// fileWrites is WriteDeps.FileWrites. Unlike writersSince it keeps a row whose writer is
// unclear, marked so: one such row in a file's past must not make every later commit of
// it impossible, and the marked row counts as another agent's.
func (s *connSession) fileWrites(ctx context.Context, paths []string) (map[string][]tools.RecordedWrite, error) {
	if len(paths) == 0 {
		return nil, nil
	}
	switch {
	case s.historyStore == nil || !s.historyConfigFor(s.historyRootFor(ctx, paths[0])).Enabled:
		return nil, errors.New("the write history is off ([history] enabled)")
	case !s.flushHistory(ctx):
		return nil, errors.New("a write is still being recorded; retry in a moment")
	}
	r, err := history.OpenReadOnly()
	if err != nil {
		return nil, err
	}
	defer r.Close()
	reader, err := s.historyReader(ctx, r)
	if err != nil {
		return nil, fmt.Errorf("reading it failed: %w", err)
	}
	rows, err := r.FileWrites(paths, fileWritesLookback)
	if err != nil {
		return nil, fmt.Errorf("reading it failed: %w", err)
	}
	out := make(map[string][]tools.RecordedWrite, len(rows))
	for path, writes := range rows {
		for _, w := range writes {
			out[path] = append(out[path], reader.recorded(w))
		}
	}
	return out, nil
}

// rowReader tells whose a history row is, for one caller.
//
// A row carries an agent's id only once its connection has two agents (attributedAgent),
// so a row without one, on the caller's connection, is by the agent that was alone there
// at the time (blankRow). After that it is by a call that carried no identity, and nobody
// can say whose.
type rowReader struct {
	sessionID string
	ids       []string // the caller's own agent ids as history stores them
	blank     func(at time.Time) (mine, unclear bool)
}

func (s *connSession) historyReader(ctx context.Context, r *history.Reader) (rowReader, error) {
	out := rowReader{sessionID: s.sessionID()}
	owner := s.knownIdentityFor(ctx).owner
	add := func(id string) {
		if id = stats.SanitiseAgentID(id); id != "" {
			out.ids = append(out.ids, id)
		}
	}
	add(mcp.LogicalAgentFromCtx(ctx))
	if owner {
		add(s.externalID())
	}
	first, err := r.FirstIdentified(out.sessionID)
	out.blank = func(at time.Time) (bool, bool) { return s.logicalAgents.blankRow(at, first, out.ids, owner) }
	return out, err
}

func (r rowReader) mine(e history.Entry) (mine, unclear bool) {
	switch {
	case e.LogicalAgent != "":
		return slices.Contains(r.ids, e.LogicalAgent), false
	case e.SessionID != r.sessionID || r.sessionID == "":
		return false, false
	}
	return r.blank(e.At)
}

func (r rowReader) recorded(w history.FileWrite) tools.RecordedWrite {
	out := tools.RecordedWrite{
		Writer:  writerOf(w.Entry, "", ""),
		Who:     cmp.Or(w.LogicalAgent, "session "+w.SessionID),
		Created: !w.BeforeExists,
		Removed: !w.AfterExists,
		Diff:    w.Diff,
	}
	out.Self, out.Unclear = r.mine(w.Entry)
	out.SameConnection = !out.Self && r.sessionID != "" && w.SessionID == r.sessionID
	switch {
	case w.MovedAway:
		out.Removed, out.AfterSHA = true, ""
	case w.Op == history.OpRename:
		// The row's before side is the source's content; at this path there was nothing,
		// or a file whose deletion has a row of its own.
		out.Created, out.BeforeSHA, out.MovedFrom = true, "", w.SourcePath()
	case w.Op == history.OpCopy:
		out.CopiedFrom = w.SourcePath()
	}
	return out
}
