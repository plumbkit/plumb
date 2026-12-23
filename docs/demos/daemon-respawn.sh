#!/usr/bin/env bash
# daemon-respawn.sh — runnable demo of plumb's crash-resilient daemon.
#
# One MCP session ("Agent") works against a plumb daemon. It applies an edit,
# then the daemon is killed out from under the live `plumb serve` proxy
# (simulating a crash). The agent's very next edit still succeeds: the proxy
# dials-or-spawns a fresh daemon and transparently replays the MCP handshake, so
# the agent never notices the daemon died. That the recovery daemon is genuinely
# new is shown by its pid changing, and the first edit is never re-applied.
#
# Runs only in a container, a CI runner or a disposable VM (see common.sh). From
# the repo, `make docker-cleanroom` runs every demo in a clean container.
#
# Requirements: bash, python3, and either a plumb binary (PLUMB_BIN or on PATH)
# or a Go toolchain inside the repo.
set -euo pipefail
# shellcheck source=docs/demos/common.sh
source "$(dirname "${BASH_SOURCE[0]}")/common.sh"
printf 'alpha\nbeta\n' > "$DEMO_WS/small.txt"

# ── the driver: one persistent `plumb serve` session over stdio ─────────────
python3 - <<'PYEOF'
import os, re, signal, subprocess, sys, time

from demo_agent import PLUMB, WS, Agent, RPCError, file_body, indent, must


def daemon_pid():
    """The pid of the account's one daemon, or "" while there is none."""
    out = subprocess.run([PLUMB, "debug", "daemons"], stdin=subprocess.DEVNULL,
                         capture_output=True, text=True).stdout
    found = re.search(r"\b1 plumb daemon \((\d+)\)", out)
    return found.group(1) if found else ""


def wait_for_pid(unlike=""):
    deadline = time.time() + 15
    while time.time() < deadline:
        pid = daemon_pid()
        if pid and pid != unlike:
            return pid
        time.sleep(0.2)
    return daemon_pid()


def second_edit(agent):
    """(text, is_error); an RPC error is one the proxy sends while it reconnects."""
    try:
        return agent.call("edit_file", {"file_path": small, "edits": [
            {"old_string": "beta", "new_string": "beta (kept)"}]})
    except RPCError as err:
        return str(err), True


small = os.path.join(WS, "small.txt")
print("== crash-resilient daemon ==")
print(f"workspace: {WS}\n")

a = Agent("A")
must(a, "session_start", {"workspace": WS})
print("1. One agent session is up against the plumb daemon (over a `plumb serve` proxy).")

# 2. Real work before the crash: an edit that must survive.
must(a, "edit_file", {"file_path": small, "edits": [
    {"old_string": "alpha", "new_string": "alpha (kept)"}]})
print("2. Agent edits small.txt: change applied\n")

# 3. Snapshot the daemon, then kill it — a simulated crash.
pid1 = wait_for_pid()
if not pid1:
    sys.exit("`plumb debug daemons` never showed exactly one daemon")
print(f"3. The daemon is pid {pid1}. We stop it (SIGTERM, like `plumb stop`) —")
print("   the proxy must recover as if it had crashed.")
try:
    os.kill(int(pid1), signal.SIGTERM)
except (ProcessLookupError, ValueError):
    pass
time.sleep(1)  # let the proxy notice the dead backend

# 4. The agent's next edit is the first thing it does after the crash. The
#    proxy must dial-or-spawn and replay the handshake. The first attempt(s)
#    may see the synthesised retryable error (-32000) while reconnect is in
#    flight, so we retry.
print("4. The agent's next edit is the first thing it does after the crash.")
print("   The proxy must dial-or-spawn a fresh daemon to serve it…")
deadline = time.time() + 45
text, is_error = second_edit(a)
while is_error and time.time() < deadline:
    time.sleep(0.5)
    text, is_error = second_edit(a)
if is_error:
    sys.exit(f"proxy did not recover: edit still failing after the daemon was killed:\n{text}")
print("   edit applied — the agent never noticed the daemon died.\n")

# 5. Prove it is a NEW daemon: the pid must change.
pid2 = wait_for_pid(unlike=pid1)
if not pid2:
    sys.exit("no daemon found after recovery")
if pid1 == pid2:
    sys.exit(f"daemon pid unchanged after kill ({pid1}); expected a respawned daemon")
print(f"5. Recovery daemon is pid {pid2} (was {pid1}) — a brand-new process.")

# 6. Nothing lost, and the first edit was never silently re-run.
final = file_body(must(a, "read_file", {"file_path": small}))
if final != "alpha (kept)\nbeta (kept)":
    sys.exit(f"expected each edit exactly once, but the file holds:\n{final}")
print("\n6. Final file — both edits intact, the first edit was never re-applied:")
print(indent(final))

print("""
When the daemon crashed in step 3, the proxy kept the agent's stdio connection
open, spawned a fresh daemon, and replayed the captured MCP handshake — so the
agent's next edit in step 4 simply succeeded. The same resilience is pinned by the
test suite: cmd/smoke/reconnect_test.go kills the daemon mid-session and asserts
the next call succeeds with a changed pid.""")

a.close()
PYEOF
