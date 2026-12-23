package history

import (
	"database/sql"
	"fmt"
	"strings"
	"time"

	"github.com/plumbkit/plumb/internal/paths"
)

// FileWrite is one recorded change to a file with its diff ("" when the content was
// withheld).
type FileWrite struct {
	Entry
	Diff string
	// MovedAway marks a rename that took the file somewhere else. The row is filed under
	// the new path; for this file it is a deletion.
	MovedAway bool
}

// absPath is a row's path as an absolute one: rows keep a path inside their workspace
// relative to its root.
func absPath(root, path string) string {
	if path == "" || path[0] == '/' {
		return path
	}
	return root + "/" + path
}

// SourcePath is the absolute path a rename or copy took the content from, or "".
func (e Entry) SourcePath() string { return absPath(e.Workspace, e.From) }

// FileWrites returns, for each absolute path in files, its newest limit changes, newest
// first and from every workspace that recorded it, renames away from it included. A path
// without any is left out.
//
// GapBefore is not computed: a caller that follows the versions compares the hashes.
func (r *Reader) FileWrites(files []string, limit int) (map[string][]FileWrite, error) {
	if r == nil || r.v == 0 {
		return nil, nil
	}
	ids, err := r.pathIDs(files)
	if err != nil {
		return nil, fmt.Errorf("history: file writes: %w", err)
	}
	out := make(map[string][]FileWrite, len(ids))
	for file, of := range ids {
		if out[file], err = r.writesTo(of, limit); err != nil {
			return nil, fmt.Errorf("history: file writes: %w", err)
		}
	}
	return out, nil
}

// pathIDs maps each file to its ids, one per workspace that recorded it. One pass over
// the path table serves all files, however many of them history has never seen.
func (r *Reader) pathIDs(files []string) (map[string][]any, error) {
	wanted := make(map[string][]string, len(files)) // canonical → as given
	for _, f := range files {
		c := paths.Canonical(f)
		wanted[c] = append(wanted[c], f)
	}
	rows, err := r.db.Query(`SELECT p.id, w.root, p.path FROM paths p JOIN workspaces w ON w.id=p.workspace_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	ids := map[string][]any{}
	for rows.Next() {
		var id int64
		var root, path string
		if err := rows.Scan(&id, &root, &path); err != nil {
			return nil, err
		}
		for _, f := range wanted[absPath(root, path)] {
			ids[f] = append(ids[f], id)
		}
	}
	return ids, rows.Err()
}

func (r *Reader) writesTo(ids []any, limit int) ([]FileWrite, error) {
	in := "(?" + strings.Repeat(",?", len(ids)-1) + ")"
	//nolint:gosec // G202: in is only placeholders, one per id
	query := listSelect + ` WHERE c.path_id IN ` + in + ` OR (c.op='rename' AND c.from_path_id IN ` + in + `)
	ORDER BY c.ts_ms DESC, c.seq DESC LIMIT ?`
	args := append(append(append([]any{}, ids...), ids...), limit)
	rows, err := r.db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []FileWrite
	for rows.Next() {
		e, pathID, err := scanListEntry(rows)
		if err != nil {
			return nil, err
		}
		w := FileWrite{Entry: e, MovedAway: true}
		for _, id := range ids {
			w.MovedAway = w.MovedAway && id != any(pathID)
		}
		out = append(out, w)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	rows.Close() // the diffs need the connection
	for i := range out {
		var raw []byte
		if err := r.db.QueryRow(`SELECT diff FROM changes WHERE seq=?`, out[i].Seq).Scan(&raw); err != nil {
			return nil, err
		}
		if out[i].Diff, err = r.diffText(out[i].Content, raw); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// FirstIdentified is when the first change carrying an agent's id was recorded on a
// session, or the zero time. The ids begin when a second agent joins the connection.
func (r *Reader) FirstIdentified(sessionID string) (time.Time, error) {
	if r == nil || r.v == 0 {
		return time.Time{}, nil
	}
	var ms sql.NullInt64
	err := r.db.QueryRow(`SELECT MIN(ts_ms) FROM changes WHERE session_id=? AND logical_agent<>''`, sessionID).Scan(&ms)
	if err != nil || !ms.Valid {
		return time.Time{}, err
	}
	return time.UnixMilli(ms.Int64), nil
}
