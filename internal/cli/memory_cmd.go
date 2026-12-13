package cli

// memory_cmd.go — `plumb memory`: commands that look at a project's memories
// without the daemon. Today that is `plumb memory audit`, a read-only report of
// which memories are most likely out of date.

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/spf13/cobra"

	"github.com/plumbkit/plumb/internal/config"
	"github.com/plumbkit/plumb/internal/memory"
	"github.com/plumbkit/plumb/internal/tools"
)

// clientClaudeCode is the --client value that adds Claude Code's own memory
// directory for the project.
const clientClaudeCode = "claude-code"

// newMemoryCmd builds the `plumb memory` group.
func newMemoryCmd() *cobra.Command {
	return newMemoryCmdWithClock(time.Now)
}

// newMemoryCmdWithClock is newMemoryCmd with the clock the audit reads, so a test
// can pin the date a memory's own dates are measured against.
func newMemoryCmdWithClock(now func() time.Time) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "memory",
		Short: "Inspect a project's memories without the daemon",
	}
	cmd.AddCommand(newMemoryAuditCmd(now))
	return cmd
}

// memoryAuditOptions are the flags of `plumb memory audit`.
type memoryAuditOptions struct {
	workspace string
	dirs      []string
	client    string
	since     string
	asJSON    bool
	brief     bool
}

func newMemoryAuditCmd(now func() time.Time) *cobra.Command {
	var o memoryAuditOptions
	cmd := &cobra.Command{
		Use:   "audit",
		Short: "Report which memories are most likely out of date (read-only)",
		Long: "Read each memory's prose, take the files, directories, symbols, flags and make targets it names, " +
			"and check them against the repository's history: a memory written before a commit that changed " +
			"what it describes is suspect, and one naming something that is gone or declared twice is unresolved " +
			"or ambiguous. Nothing is stored and no file is written. A memory the audit cannot check is " +
			"undetermined, never ok.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error { return runMemoryAuditCmd(cmd, o, now()) },
	}
	f := cmd.Flags()
	f.StringVar(&o.workspace, "workspace", "", "workspace path to audit (default: current workspace)")
	f.StringArrayVar(&o.dirs, "dir", nil, "directory of markdown memories to audit, repeatable (default: <workspace>/.plumb/memories)")
	f.StringVar(&o.client, "client", "", "also audit this client's own memory directory for the project (claude-code)")
	f.StringVar(&o.since, "since", "", "ignore code changes before T (RFC 3339, YYYY-MM-DD, or an age like 30d)")
	f.BoolVar(&o.asJSON, "json", false, "render as JSON")
	f.BoolVar(&o.brief, "brief", false, "print only the names of the flagged memories, one per line")
	cmd.MarkFlagsMutuallyExclusive("json", "brief")
	return cmd
}

func runMemoryAuditCmd(cmd *cobra.Command, o memoryAuditOptions, now time.Time) error {
	ws, err := resolveMemoryAuditWorkspace(o.workspace)
	if err != nil {
		return err
	}
	req, err := o.request(ws, now)
	if err != nil {
		return err
	}
	ctx := cmd.Context()
	if ctx == nil {
		ctx = context.Background()
	}
	rep, err := tools.RunMemoryAudit(ctx, req)
	if err != nil {
		return err
	}
	return writeMemoryAudit(cmd.OutOrStdout(), cmd.ErrOrStderr(), rep, o)
}

func resolveMemoryAuditWorkspace(flag string) (string, error) {
	if flag != "" {
		return cliPath(flag), nil
	}
	cfg, err := config.Load()
	if err != nil {
		return "", fmt.Errorf("loading config: %w", err)
	}
	return resolveCLIWorkspace(".", cfg)
}

// request turns the flags into an audit request for workspace ws.
func (o memoryAuditOptions) request(ws string, now time.Time) (tools.MemoryAuditRequest, error) {
	req := tools.MemoryAuditRequest{Workspace: ws, Now: func() time.Time { return now }}
	if o.since != "" {
		since, err := parseWhen(o.since, now)
		if err != nil {
			return req, fmt.Errorf("--since: %w", err)
		}
		req.Since = since
	}
	if len(o.dirs) == 0 {
		req.Sources = append(req.Sources, tools.MemoryAuditSource{Label: "workspace", Dir: memory.Dir(ws)})
	}
	for _, d := range o.dirs {
		dir := cliPath(d)
		if info, err := os.Stat(dir); err != nil || !info.IsDir() {
			return req, fmt.Errorf("--dir %s is not a directory", d)
		}
		req.Sources = append(req.Sources, tools.MemoryAuditSource{Label: d, Dir: dir})
	}
	switch o.client {
	case "":
	case clientClaudeCode:
		dir, err := claudeCodeMemoryDir(ws)
		if err != nil {
			return req, err
		}
		req.Sources = append(req.Sources, tools.MemoryAuditSource{Label: clientClaudeCode, Dir: dir})
	default:
		return req, fmt.Errorf("--client %q is not supported (only %s)", o.client, clientClaudeCode)
	}
	return req, nil
}

// claudeCodeMemoryDir is where Claude Code keeps the memories of the project at
// workspace: <config dir>/projects/<slug>/memory, the config dir being
// $CLAUDE_CONFIG_DIR or ~/.claude.
func claudeCodeMemoryDir(workspace string) (string, error) {
	base := os.Getenv("CLAUDE_CONFIG_DIR")
	if base == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("finding the home directory for --client %s: %w", clientClaudeCode, err)
		}
		base = filepath.Join(home, ".claude")
	}
	return filepath.Join(base, "projects", memory.ClaudeProjectSlug(workspace), "memory"), nil
}

// writeMemoryAudit renders the report in the form the flags ask for.
func writeMemoryAudit(out, errOut io.Writer, rep memory.AuditReport, o memoryAuditOptions) error {
	switch {
	case o.asJSON:
		enc := json.NewEncoder(out)
		enc.SetIndent("", "  ")
		return enc.Encode(rep)
	case o.brief:
		return renderMemoryAuditBrief(out, errOut, rep)
	}
	return renderMemoryAuditText(out, rep)
}
