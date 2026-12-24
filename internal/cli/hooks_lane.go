// hooks_lane.go — the lane hook: steer a Claude Code agent back to plumb when it
// reaches for a native tool plumb covers.
//
// Measured over 30 days of transcripts that used plumb, agents did about half
// of the work plumb covers with native tools, and the share grew through a
// session: guidance read once at the start fades. A hook fires on the call
// itself, so the steer arrives at the moment it applies.
//
// The policy is nudge, then deny. The first covered native call in a session
// is allowed and carries a one-line hint naming the plumb call. Later covered
// calls are refused with the same mapping as the reason. A refused call retried
// unchanged is let through — the agent's way of saying plumb cannot do this one
// — and a Bash command can carry a `# plumb-lane: <reason>` comment to the same
// effect. The hook never blocks anything it does not positively classify
// (hooks_lane_classify.go), and every failure fails open.

package cli

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/spf13/cobra"

	"github.com/plumbkit/plumb/internal/fsync"
	"github.com/plumbkit/plumb/internal/termout"
)

// laneKillSwitch disables the lane hook for a process environment.
const laneKillSwitch = "PLUMB_LANE_HOOK"

// hooksRunLaneCmd is the lane hook's own verb, installed on PreToolUse with the
// matcher Bash|Read|Grep|Glob|Edit|MultiEdit|Write. It must differ from
// claudeHookVerb: the installer treats a second handler running the same verb
// on one event as a duplicate of the first, and the identity hook already
// holds PreToolUse.
var hooksRunLaneCmd = &cobra.Command{
	Use:         "run-lane",
	Short:       "Run the Claude Code lane hook (steer covered native calls to plumb)",
	Hidden:      true,
	Annotations: map[string]string{termout.SkipLogo: "true"}, // stdout belongs to the client
	Args:        cobra.NoArgs,
	RunE: func(_ *cobra.Command, _ []string) error {
		var input claudeHookInput
		if err := json.NewDecoder(io.LimitReader(os.Stdin, claudeHookStdinCap)).Decode(&input); err != nil {
			return nil // a hook failure must never strand a turn
		}
		runLaneHook(input, os.Getenv, laneStateDir(), os.Stdout)
		return nil
	},
}

func init() {
	hooksCmd.AddCommand(hooksRunLaneCmd)
}

// laneState is what the hook remembers for one agent between calls.
//
// Concurrency: one small file per agent, rewritten atomically. Parallel tool
// calls can race and lose an update; the worst outcome is one extra nudge or
// one refusal that a retry clears, so no lock is taken.
type laneState struct {
	Nudged bool `json:"nudged"`
	// Denied holds the fingerprints of the most recent refused calls, oldest
	// first, at most laneDeniedKeep. A set, not one slot: with a single slot
	// any covered call between a refusal and its retry overwrote it, so
	// alternating or parallel retries were refused again and again (found in
	// review).
	Denied []string `json:"denied_recent,omitempty"`
}

// laneDeniedKeep bounds laneState.Denied: enough for a burst of parallel
// calls, small enough that the file stays a few hundred bytes.
const laneDeniedKeep = 16

// laneStateDir is where the hook keeps per-agent state, or "" when the cache
// directory cannot be found (the hook then only nudges, never refuses).
func laneStateDir() string {
	dir, err := os.UserCacheDir()
	if err != nil || dir == "" {
		return ""
	}
	return filepath.Join(dir, "plumb", "lane-hook")
}

// runLaneHook writes the hook's answer for one PreToolUse call to stdout, or
// nothing at all.
//
// A panic anywhere in it is swallowed: a Go panic exits 2, which Claude Code
// reads as a block, so an unseen bug would refuse every covered call instead
// of failing open (found in review).
func runLaneHook(input claudeHookInput, env func(string) string, stateDir string, stdout io.Writer) {
	defer func() { _ = recover() }()
	out := laneHookDecision(input, env, stateDir)
	if out != nil {
		_ = json.NewEncoder(stdout).Encode(out)
	}
}

// laneHookDecision is runLaneHook without the I/O on stdout.
func laneHookDecision(input claudeHookInput, env func(string) string, stateDir string) map[string]any {
	if input.Event != "PreToolUse" || strings.EqualFold(strings.TrimSpace(env(laneKillSwitch)), "off") {
		return nil
	}
	scope, ok := newLaneScope(input.CWD)
	if !ok {
		return nil
	}
	args := map[string]any{}
	if len(input.ToolInput) > 0 && json.Unmarshal(input.ToolInput, &args) != nil {
		return nil
	}
	m, covered := classifyLane(input.ToolName, args, scope)
	if !covered {
		return nil
	}
	agent := claudeIdentity(input.SessionID, input.AgentID)
	if agent == "" || stateDir == "" {
		return laneNudge(m)
	}
	path := filepath.Join(stateDir, laneFingerprint(agent)+".json")
	st := readLaneState(path)
	call := laneFingerprint(input.ToolName, string(input.ToolInput))
	switch {
	case !st.Nudged:
		st.Nudged = true
		writeLaneState(stateDir, path, st)
		return laneNudge(m)
	case slices.Contains(st.Denied, call):
		// Retried unchanged after a refusal: the agent judged plumb cannot do
		// this one. Let it through and forget the refusal.
		st.Denied = slices.DeleteFunc(st.Denied, func(d string) bool { return d == call })
		writeLaneState(stateDir, path, st)
		return nil
	default:
		st.Denied = append(st.Denied, call)
		if n := len(st.Denied); n > laneDeniedKeep {
			st.Denied = st.Denied[n-laneDeniedKeep:]
		}
		writeLaneState(stateDir, path, st)
		return laneDeny(m, input.ToolName == "Bash")
	}
}

func laneNudge(m laneMapping) map[string]any {
	return map[string]any{
		"hookSpecificOutput": map[string]any{
			"hookEventName": "PreToolUse",
			"additionalContext": fmt.Sprintf("plumb lane: this %s is work plumb covers. Use %s instead: plumb's "+
				"read tracking, write locks and diagnostics only see calls made through it. Later covered native "+
				"calls in this session will be refused with the plumb equivalent.", m.native, m.plumb),
		},
	}
}

func laneDeny(m laneMapping, bash bool) map[string]any {
	escape := "retry the identical call once"
	if bash {
		escape += " (or add a `# " + laneEscapeMarker + " <reason>` comment to the command)"
	}
	return map[string]any{
		"hookSpecificOutput": map[string]any{
			"hookEventName":      "PreToolUse",
			"permissionDecision": "deny",
			"permissionDecisionReason": fmt.Sprintf("plumb lane: use %s instead of this %s. If plumb genuinely cannot "+
				"do this one (it refused, or the file is not text), %s and it will run.", m.plumb, m.native, escape),
		},
	}
}

// laneFingerprint is a short stable digest of its parts.
func laneFingerprint(parts ...string) string {
	h := sha256.New()
	for _, p := range parts {
		h.Write([]byte(p))
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil)[:8])
}

func readLaneState(path string) laneState {
	var st laneState
	data, err := os.ReadFile(path)
	if err == nil {
		_ = json.Unmarshal(data, &st)
	}
	return st
}

func writeLaneState(dir, path string, st laneState) {
	data, err := json.Marshal(st)
	if err != nil {
		return
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return
	}
	_ = fsync.AtomicWrite(path, data, fsync.Options{Label: "lane hook"})
}
