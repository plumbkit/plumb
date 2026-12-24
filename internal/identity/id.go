package identity

import "strings"

// Linkage returns the conversation half of a logical-agent id. A Claude
// Code subagent is stamped `<conversation>/<agent>` by the PreToolUse hook;
// the session RECORD (external id, name inheritance, `plumb mail
// --external-id`, the Stop-hook wake) is linked to the conversation, so a
// subagent declaring itself never rewrites the linkage its parent owns, while
// the shard machinery keeps the full id. A plain id is its own linkage.
func Linkage(id string) string {
	if i := strings.IndexByte(id, '/'); i >= 0 {
		return id[:i]
	}
	return id
}

// Label renders a logical-agent id for logs and status lines:
// the first eight characters of the conversation half, plus `/agent-<first
// eight of the agent half>` for a hook-stamped subagent. Nothing is stored;
// the label is derived from the id's shape on every render.
func Label(id string) string {
	conv, agent := id, ""
	if i := strings.IndexByte(id, '/'); i >= 0 {
		conv, agent = id[:i], id[i+1:]
	}
	label := ShortPrefix(conv)
	if agent != "" {
		label += "/agent-" + ShortPrefix(agent)
	}
	return label
}

// ShortPrefix is the first eight characters of an id, enough to tell two apart in
// a log line.
func ShortPrefix(s string) string {
	if len(s) > 8 {
		return s[:8]
	}
	return s
}
