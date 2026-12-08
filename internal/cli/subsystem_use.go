package cli

// subsystem_use.go — counting the parts of plumb that are not MCP tools
// (PLAN-580). The daemon owns the stats database, so a use observed in another
// process (the terminal dashboard is its own `plumb` process) reaches it as one
// control-socket line, `subsystem-use <name>`, and the daemon's stats writer
// records it like every other row. A use the daemon observes itself (a web UI
// start, a quality runner) is recorded directly.

import (
	"bufio"
	"fmt"
	"log/slog"
	"net"
	"strings"
	"time"

	"github.com/plumbkit/plumb/internal/stats"
)

const subsystemUseCommand = "subsystem-use "

// subsystemUseNoteTimeout bounds the whole exchange, so a wedged daemon can
// cost a launch at most this much, and only in the background.
const subsystemUseNoteTimeout = 500 * time.Millisecond

// handleSubsystemUseCommand records `subsystem-use <name>`. It reports whether
// line was this command. An unknown name is refused, never stored.
func handleSubsystemUseCommand(conn net.Conn, line string, h ctrlHandlers) bool {
	name, ok := strings.CutPrefix(line, subsystemUseCommand)
	if !ok {
		return false
	}
	if h.subsystemUse == nil {
		fmt.Fprint(conn, "error: usage counting unavailable\n")
		return true
	}
	if err := h.subsystemUse(stats.Subsystem(strings.TrimSpace(name))); err != nil {
		fmt.Fprintf(conn, "error: %s\n", err.Error())
		return true
	}
	fmt.Fprint(conn, "ok\n")
	return true
}

// recordSubsystemUseFn is the daemon's handler: validate, then enqueue on the
// stats writer.
func recordSubsystemUseFn(store *statsStore) func(stats.Subsystem) error {
	return func(s stats.Subsystem) error {
		if !s.Valid() {
			return fmt.Errorf("unknown subsystem %q", s)
		}
		store.RecordSubsystemUse(s)
		return nil
	}
}

// withSubsystemUse wires usage counting into the daemon's control handlers:
// the subsystem-use command and a counted web start. The daemon calls it after
// setting webStart, and the tests call it too, so the wiring under test is the
// wiring that ships.
func withSubsystemUse(h ctrlHandlers, store *statsStore) ctrlHandlers {
	if h.webStart != nil {
		h.webStart = countedWebStart(h.webStart, store)
	}
	h.subsystemUse = recordSubsystemUseFn(store)
	return h
}

// countedWebStart counts each successful `plumb web` start, including one that
// finds the server already running: that is still someone opening the web UI.
func countedWebStart(start func(int) (string, error), store *statsStore) func(int) (string, error) {
	return func(port int) (string, error) {
		url, err := start(port)
		if err == nil {
			store.RecordSubsystemUse(stats.SubsystemWeb)
		}
		return url, err
	}
}

// subsystemUsesLine is the line `plumb stats` prints under the tool table: how
// often each non-tool subsystem was used in the window. These rows carry no
// workspace, so the line says it covers every project.
func subsystemUsesLine(db *stats.DB, since time.Time, sinceSuffix string) (string, error) {
	counts, err := db.SubsystemUseCounts(since)
	if err != nil {
		return "", err
	}
	parts := make([]string, 0, len(counts))
	for _, s := range stats.AllSubsystems() {
		parts = append(parts, fmt.Sprintf("%s %d", s, counts[s]))
	}
	return "Other subsystems used (all projects" + sinceSuffix + "): " + strings.Join(parts, " · "), nil
}

// noteSubsystemUse tells a running daemon about one use, best effort. It never
// starts a daemon and never reports an error to the user: a missing count is
// cheaper than a slower or noisier launch.
func noteSubsystemUse(ctrlPath string, s stats.Subsystem) {
	conn, err := net.DialTimeout("unix", ctrlPath, subsystemUseNoteTimeout)
	if err != nil {
		return
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(subsystemUseNoteTimeout))
	if _, err := fmt.Fprintf(conn, "%s%s\n", subsystemUseCommand, s); err != nil {
		return
	}
	if resp, err := bufio.NewReader(conn).ReadString('\n'); err == nil && !strings.HasPrefix(resp, "ok") {
		slog.Debug("subsystem use not recorded", "subsystem", s, "reply", strings.TrimSpace(resp))
	}
}
