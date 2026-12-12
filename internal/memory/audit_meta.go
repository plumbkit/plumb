package memory

// audit_meta.go — what `plumb memory audit` reads from a memory file besides its
// prose: the dates it can take a baseline from, the Claude Code `type:` it can
// take a role from, and the routing globs it checks.
//
// Memory files come from two writers with different headers. Plumb writes a flat
// `description:` / `paths:` block. Claude Code writes `name:` and `description:`
// plus a nested `metadata:` block holding `type:` and `modified:`. Both are read
// here, tolerantly: a header the audit cannot read costs it a baseline or a
// role, never the run.

import (
	"regexp"
	"strings"
	"time"
)

// Kind is the audit's guess at what a memory is, which decides its default role.
type Kind string

// The kinds. A lesson (a rule, an incident, a decision) stays true when the code
// it came from changes; state (how something works today) does not.
const (
	KindState  Kind = "state"
	KindLesson Kind = "lesson"
)

// AuditMeta is the part of a memory file the audit reads from its header.
type AuditMeta struct {
	Description string
	// Type is Claude Code's memory type (feedback, project, reference, user), or
	// "" when the header has none.
	Type string
	// Modified is `metadata.modified` (Claude Code). Created is `created_at`
	// (plumb's generated memories). Either is zero when absent or unparseable.
	Modified, Created time.Time
	// Paths are the `paths:` routing globs.
	Paths []string
	// Skip is true for a file that does not describe code, so the audit leaves
	// it out: a memory plumb wrote itself (an `episodic-` summary, a shared
	// finding, or anything with a confidence marker other than user), which
	// records what a session did, and a client's `MEMORY` index, which only links
	// to the other memories.
	Skip bool
}

// clientIndexName is the memory name Claude Code gives the index it keeps beside
// a project's memories.
const clientIndexName = "MEMORY"

// ParseAuditMeta reads the header of a memory file and returns it with the body
// that follows. name is the file's memory name.
func ParseAuditMeta(name string, data []byte) (AuditMeta, string) {
	fm := parseFrontmatterFull(data)
	meta := AuditMeta{
		Description: fm.description,
		Paths:       fm.paths,
		Created:     fm.createdAt,
		Skip:        name == clientIndexName || isGeneratedMemoryName(name) || (fm.confidence != "" && fm.confidence != ConfidenceUser),
	}
	head, body := splitFrontmatter(data)
	fields := headerFields(string(head))
	meta.Type = strings.ToLower(fields["type"])
	meta.Modified = parseAuditTime(fields["modified"])
	if meta.Created.IsZero() {
		meta.Created = parseAuditTime(fields["created_at"])
	}
	return meta, string(body)
}

// headerFields flattens a header into key -> value. A key under a `metadata:`
// block (indented, or in a `{a: b, c: d}` flow map on the same line) is read as
// though it were top level; the first value for a key wins, so a top-level key
// beats a nested one of the same name.
func headerFields(head string) map[string]string {
	out := map[string]string{}
	set := func(k, v string) {
		k = strings.TrimSpace(k)
		v = strings.Trim(strings.TrimSpace(v), `"'`)
		if _, dup := out[k]; !dup && k != "" && v != "" {
			out[k] = v
		}
	}
	for line := range strings.SplitSeq(head, "\n") {
		k, v, ok := strings.Cut(strings.TrimSpace(line), ":")
		if !ok {
			continue
		}
		if v = strings.TrimSpace(v); strings.HasPrefix(v, "{") {
			for pair := range strings.SplitSeq(strings.Trim(v, "{}"), ",") {
				pk, pv, _ := strings.Cut(pair, ":")
				set(pk, pv)
			}
			continue
		}
		set(k, v)
	}
	return out
}

// parseAuditTime reads the timestamp shapes the two writers use: RFC 3339 with or
// without fractional seconds, a bare local-time stamp, and a date. A bare stamp or
// date carries no zone and is read as UTC, which is the writer's own midnight
// only in UTC. West of UTC the baseline falls before the writer's midnight, so a
// commit from the evening before can count as after the memory and be flagged
// though the memory covered it. East of UTC it falls after the writer's midnight
// (by eleven hours at UTC+11), so a commit made in the first hours of that day
// is before the baseline and is not counted: a same-day change can be missed.
// For the same reason a zoneless date of today, east of UTC, can lie after the
// clock (it is still yesterday in UTC) and is then passed over as a date in the
// future: the safe direction, since the memory falls to its next source or to
// undetermined, never to a false ok. A timestamp with a zone has no such error.
func parseAuditTime(s string) time.Time {
	s = strings.TrimSpace(s)
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339, "2006-01-02T15:04:05", "2006-01-02 15:04:05", "2006-01-02"} {
		if t, err := time.Parse(layout, s); err == nil {
			return t.UTC()
		}
	}
	return time.Time{}
}

// lessonMarkers are words that, in a memory's name or opening lines, say it
// records a lesson, an incident or a decision. The list is short on purpose: a
// memory taken for a lesson never flags, so a wrong guess hides a stale memory,
// and "footgun" or "gotcha" describe a defect in code that may since have been
// fixed, which is exactly the kind of memory that goes wrong.
var lessonMarkers = regexp.MustCompile(`(?i)\b(lessons?|post-?mortem|retrospective|incident|decision|declined|rejected)\b`)

// GuessKind decides what a memory is and so the role its anchors default to.
// Claude Code's `type:` wins: feedback is a lesson, project and reference are
// state. Without one the guess comes from the name and the first lines, and the
// default is state, because the cost of calling a lesson state is one extra
// flag and the cost of the reverse is a missed stale memory. source says which
// evidence decided it.
func GuessKind(meta AuditMeta, name, body string) (kind Kind, source string) {
	switch meta.Type {
	case "feedback":
		return KindLesson, "type: feedback"
	case "project", "reference":
		return KindState, "type: " + meta.Type
	}
	opening := firstLines(body, 3)
	if lessonMarkers.MatchString(strings.ReplaceAll(name, "-", " ")) || lessonMarkers.MatchString(meta.Description+" "+opening) {
		return KindLesson, "name or opening lines"
	}
	return KindState, "default"
}

// DefaultRole is the role anchors extracted from prose take: a lesson's anchors
// are origin (where it was learnt), everything else's are subject.
func DefaultRole(k Kind) Role {
	if k == KindLesson {
		return RoleOrigin
	}
	return RoleSubject
}

// firstLines returns up to n non-blank lines of s joined by a space.
func firstLines(s string, n int) string {
	var out []string
	for line := range strings.SplitSeq(s, "\n") {
		if line = strings.TrimSpace(line); line != "" {
			out = append(out, line)
		}
		if len(out) == n {
			break
		}
	}
	return strings.Join(out, " ")
}

// ClaudeProjectSlug is the directory name Claude Code keeps a project's memory
// under (`~/.claude/projects/<slug>/memory`): the workspace path with every
// character that is not an ASCII letter or digit replaced by a hyphen, so
// `/Users/a/my.app` is `-Users-a-my-app` and a dot directory such as
// `.claude` becomes `-claude` behind its slash's hyphen.
func ClaudeProjectSlug(workspace string) string {
	var b strings.Builder
	for _, r := range workspace {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
			b.WriteRune(r)
		default:
			b.WriteByte('-')
		}
	}
	return b.String()
}

// GlobMatches reports whether a `paths:` glob attaches a memory to path (slash
// separated, relative to the workspace). It is the matcher the memory hints use,
// so the audit's routing check cannot disagree with what the hints do.
func GlobMatches(glob, path string) bool {
	return matchGlob(glob, path)
}
