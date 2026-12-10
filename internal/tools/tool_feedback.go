package tools

// tool_feedback.go — tool_feedback: an agent's short note on what a plumb answer
// lacked or carried needlessly. The tool itself stores nothing: plumb's call
// record keeps every call's arguments, and `plumb stats --context` reads these
// notes back as leads. That makes the note exactly as durable, as private and as
// bounded as the rest of the call record, with no second store to secure.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// toolFeedbackMaxBytes is the size each text field is asked to stay within: a
// sentence or two, not a log. toolFeedbackHardMaxBytes is where a field is
// refused. They differ because a hard 500 refused 6 of 48 recorded notes, every
// one between 524 and 593 bytes, so the agent spent a second call trimming a
// note that was already short; one over the guide is kept, with a nudge.
const (
	toolFeedbackMaxBytes     = 500
	toolFeedbackHardMaxBytes = 1000
)

var toolFeedbackSchema = json.RawMessage(`{
  "type": "object",
  "properties": {
    "tool": {"type": "string", "description": "The plumb tool the note is about."},
    "missing": {"type": "string", "description": "What you needed and had to find another way."},
    "noise": {"type": "string", "description": "What it gave you that you did not need."},
    "note": {"type": "string", "description": "Anything else."}
  },
  "required": ["tool"],
  "additionalProperties": false
}`)

// ToolFeedback is the tool_feedback MCP tool. Stateless and safe for concurrent
// use.
type ToolFeedback struct{}

// NewToolFeedback returns the tool.
func NewToolFeedback() *ToolFeedback { return &ToolFeedback{} }

func (*ToolFeedback) Name() string                 { return "tool_feedback" }
func (*ToolFeedback) InputSchema() json.RawMessage { return toolFeedbackSchema }
func (*ToolFeedback) Description() string {
	return "Tell plumb's maintainers, in a sentence, what a plumb answer lacked (missing) or carried needlessly (noise), " +
		"e.g. after context_for_task. Kept with plumb's local call record; `plumb stats --context` lists the notes. " +
		"Read-only; no network. Never include secrets or source. Keep each of missing, noise and note to about " +
		strconv.Itoa(toolFeedbackMaxBytes) + " bytes; over " + strconv.Itoa(toolFeedbackHardMaxBytes) + " is refused."
}

type toolFeedbackArgs struct {
	Tool    string `json:"tool"`
	Missing string `json:"missing"`
	Noise   string `json:"noise"`
	Note    string `json:"note"`
}

func (t *ToolFeedback) Execute(_ context.Context, raw json.RawMessage) (string, error) {
	var a toolFeedbackArgs
	if err := json.Unmarshal(raw, &a); err != nil {
		return "", badArgument(fmt.Errorf("tool_feedback: invalid arguments: %w", err))
	}
	if err := a.validate(); err != nil {
		return "", err
	}
	out := "Noted for " + a.Tool + ". It stays with plumb's local call record, and `plumb stats --context` lists it."
	if long := a.overGuide(); long != "" {
		out += fmt.Sprintf(" (%s ran past the %d-byte guide; a sentence or two is enough next time.)", long, toolFeedbackMaxBytes)
	}
	return out, nil
}

// overGuide names every text field longer than toolFeedbackMaxBytes ("missing
// and note"), or "".
func (a toolFeedbackArgs) overGuide() string {
	var long []string
	for _, f := range [][2]string{{"missing", a.Missing}, {"noise", a.Noise}, {"note", a.Note}} {
		if len(f[1]) > toolFeedbackMaxBytes {
			long = append(long, f[0])
		}
	}
	return strings.Join(long, " and ")
}

func (a toolFeedbackArgs) validate() error {
	if strings.TrimSpace(a.Tool) == "" {
		return badArgument(errors.New("tool_feedback: tool is required: name the plumb tool the note is about"))
	}
	if strings.TrimSpace(a.Missing+a.Noise+a.Note) == "" {
		return badArgument(errors.New("tool_feedback: say what was missing, what was noise, or add a note"))
	}
	if len(a.Tool) > toolFeedbackMaxBytes {
		return badArgument(fmt.Errorf("tool_feedback: tool is %d bytes; name one plumb tool", len(a.Tool)))
	}
	for _, f := range [][2]string{{"missing", a.Missing}, {"noise", a.Noise}, {"note", a.Note}} {
		if len(f[1]) > toolFeedbackHardMaxBytes {
			return badArgument(fmt.Errorf("tool_feedback: %s is %d bytes, over the %d-byte limit; keep it to a sentence or two",
				f[0], len(f[1]), toolFeedbackHardMaxBytes))
		}
	}
	return nil
}
