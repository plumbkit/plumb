package cli

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/plumbkit/plumb/internal/daemons"
	"github.com/plumbkit/plumb/internal/stats"
	"github.com/plumbkit/plumb/internal/toolerror"
)

// The two writers that take an io.Writer rather than going through outPrint
// must also strip styling when that writer is not a terminal: a bytes.Buffer is
// one. Without colourOut both emit lipgloss escapes (PLAN-607 review).
func TestColourOut_WriterTakingPrintersArePlainIntoAPipe(t *testing.T) {
	t.Setenv("NO_COLOR", "")
	t.Setenv("CLICOLOR_FORCE", "")

	var census bytes.Buffer
	report := daemons.Report{
		Authority: "/data/plumb/daemon.authority.lock",
		Daemons: []daemons.Daemon{{
			PID: 4242, PPID: 1, Start: time.Date(2026, 10, 12, 13, 32, 10, 0, time.UTC),
			Executable: "/opt/homebrew/bin/plumb", Argv: "plumb daemon",
			Identity: daemons.IdentityAuthority, HoldsAuthority: true,
		}},
	}
	printDaemonCensus(&census, report, report.Verdict(), nil)
	if !strings.Contains(census.String(), "4242") || strings.ContainsRune(census.String(), '\x1b') {
		t.Errorf("census into a pipe must be plain text with the table:\n%q", census.String())
	}

	db := failuresDB(t, stats.Call{
		Tool: "git", ClientName: "claude-code", ClientVersion: "1.0",
		ErrorKind: toolerror.KindGitPolicy, RemediationClass: toolerror.ClassEnablePolicy,
	})
	var failures bytes.Buffer
	if err := printStatsFailures(&failures, db, stats.Filter{Workspace: "/w"}, statsView{workspace: "/w"}); err != nil {
		t.Fatal(err)
	}
	if failures.Len() == 0 || strings.ContainsRune(failures.String(), '\x1b') {
		t.Errorf("stats failures into a pipe must be plain text:\n%q", failures.String())
	}
}
