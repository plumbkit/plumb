#!/usr/bin/env bash
# two-agents-one-file.sh — runnable demo of plumb's concurrent-write guardrails.
#
# Two MCP sessions ("Agent A" and "Agent B") share one plumb daemon and one
# workspace. A reads a file and notes its version; B edits the same file; A
# then tries to save an edit guarded by the version it read. plumb refuses the
# stale write with a clear message and B's change survives intact.
#
# Runs only in a container, a CI runner or a disposable VM (see common.sh). From
# the repo, `make docker-cleanroom` runs every demo in a clean container.
#
# Requirements: bash, python3, and either a plumb binary (PLUMB_BIN or on PATH)
# or a Go toolchain inside the repo.
set -euo pipefail
# shellcheck source=docs/demos/common.sh
source "$(dirname "${BASH_SOURCE[0]}")/common.sh"
printf 'alpha\nbeta\n' > "$DEMO_WS/shared.txt"

# ── the driver: two persistent `plumb serve` sessions over stdio ────────────
python3 - <<'PYEOF'
import os, sys

from demo_agent import WS, Agent, file_body, indent, must

shared = os.path.join(WS, "shared.txt")
print("== two agents, one file ==")
print(f"workspace: {WS}\n")

a, b = Agent("A"), Agent("B")
must(a, "session_start", {"workspace": WS})
must(b, "session_start", {"workspace": WS})
print("two sessions attached to one shared daemon\n")

# 1. A reads the file and notes its version.
read_out = must(a, "read_file", {"file_path": shared})
mtime = next(f.split("=", 1)[1] for f in read_out.split()
             if f.startswith("mtime="))
print(f"1. Agent A reads shared.txt and notes its version (mtime {mtime})")

# 2. B edits the same file.
must(b, "edit_file", {"file_path": shared, "edits": [
    {"old_string": "alpha", "new_string": "alpha (edited by B)"}]})
print("2. Agent B edits shared.txt: change applied")

# 3. A saves an edit guarded by the version it read, now stale.
text, is_error = a.call("edit_file", {
    "file_path": shared, "expected_mtime": mtime,
    "edits": [{"old_string": "beta", "new_string": "beta (edited by A)"}]})
if not is_error:
    sys.exit("expected plumb to refuse the stale edit, but it succeeded")
if "was modified since you read it" not in text:
    sys.exit(f"expected a stale-write refusal, but the edit failed with:\n{text}")
print("3. Agent A saves its edit using the version it read in step 1.")
print("   plumb refuses:")
print(indent(text))

# 4. Nothing was lost.
final = file_body(must(a, "read_file", {"file_path": shared}))
if final != "alpha (edited by B)\nbeta":
    sys.exit(f"expected Agent B's change and nothing else, but the file holds:\n{final}")
print("\n4. Final content: Agent B's change is intact, nothing lost:")
print(indent(final))

# 5. The sessions can see each other.
sessions = must(a, "workspace_sessions", {})
peer_line = next((l for l in sessions.splitlines() if "active sessions" in l), "")
print(f"\n5. Agent A checks workspace_sessions: {peer_line.strip()}")

print("""
Without the version guard and the daemon's per-path locks, step 3 would have
silently overwritten Agent B's change: whoever saves last wins. plumb turns
that silent loss into an explicit, recoverable refusal, and the same behaviour
is pinned by the test suite (internal/tools/multi_session_test.go and
cmd/smoke/twosession_test.go).""")

for agent in (a, b):
    agent.close()
PYEOF
