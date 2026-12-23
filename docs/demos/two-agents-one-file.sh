#!/usr/bin/env bash
# two-agents-one-file.sh — runnable demo of plumb's concurrent-write guardrails.
#
# Two MCP sessions ("Agent A" and "Agent B") share one plumb daemon and one
# workspace. A reads a file and notes its version; B edits the same file; A
# then tries to save an edit guarded by the version it read. plumb refuses the
# stale write with a clear message and B's change survives intact.
#
# Runs only in a container, a CI runner or a disposable VM: plumb keeps one
# daemon per account, found through the account database, so no HOME or XDG
# override would keep this demo away from a daemon you already use. From the
# repo, `make docker-cleanroom` runs it in a clean container.
#
# Requirements: bash, python3, and either a plumb binary (PLUMB_BIN or on PATH)
# or a Go toolchain inside the repo.
set -euo pipefail

# ── refuse on a machine that may be somebody's (the internal/separateenv rule)
separate_env() {
  [[ "${GITHUB_ACTIONS:-}" == "true" ]] && return 0
  [[ "$(uname -s)" == "Linux" ]] || return 1
  [[ -f /.dockerenv && -r /.dockerenv ]] && return 0
  [[ -f /run/.containerenv && -r /run/.containerenv ]] && return 0
  [[ "${PLUMB_SEPARATE_ENV:-}" == "vm" ]]
}
if ! separate_env; then
  cat >&2 <<'EOF_REFUSAL'
two-agents-one-file.sh: refusing to run here: it starts a plumb daemon, and an
account must run exactly one (the one your own sessions use).
Run it in a container instead: `make docker-cleanroom` from the plumb repo.
In a disposable Linux VM, set PLUMB_SEPARATE_ENV=vm.
EOF_REFUSAL
  exit 2
fi

# ── locate a plumb binary ────────────────────────────────────────────────────
DEMO_TMP="$(mktemp -d /tmp/plumbdemo.XXXXXX)"
if [[ -n "${PLUMB_BIN:-}" ]]; then
  PLUMB="$PLUMB_BIN"
elif [[ -f "$(git rev-parse --show-toplevel 2>/dev/null)/cmd/plumb/main.go" ]]; then
  echo "building plumb from this repo…"
  PLUMB="$DEMO_TMP/plumb"
  (cd "$(git rev-parse --show-toplevel)" && go build -o "$PLUMB" ./cmd/plumb)
elif command -v plumb >/dev/null 2>&1; then
  PLUMB="$(command -v plumb)"
else
  echo "no plumb binary found: set PLUMB_BIN, put plumb on PATH, or run from the repo" >&2
  exit 1
fi

# ── a throwaway workspace, and the binary recorded as this account's service ─
DEMO_WS="$DEMO_TMP/workspace"
mkdir -p "$DEMO_WS/.plumb"
printf 'alpha\nbeta\n' > "$DEMO_WS/shared.txt"

PROFILE=""
cleanup() {
  if [[ -n "$PROFILE" ]]; then
    "$PLUMB" stop --force >/dev/null 2>&1 || true
    rm -f "$PROFILE" # it may name the binary built above, which goes next
  fi
  rm -rf "$DEMO_TMP"
}
trap cleanup EXIT

# A daemon starts only from the binary `plumb service install` recorded. Never
# re-point a profile that is already here: it belongs to a plumb in use.
if "$PLUMB" service show >/dev/null 2>&1; then
  echo "plumb is already set up for this account: run the demo in a fresh container" >&2
  exit 1
fi
"$PLUMB" service install >/dev/null
PROFILE="$("$PLUMB" service show)"
PROFILE="${PROFILE%%$'\n'*}" # the first line is its path

# ── the driver: two persistent `plumb serve` sessions over stdio ────────────
PLUMB_BIN="$PLUMB" DEMO_TMP="$DEMO_TMP" DEMO_WS="$DEMO_WS" python3 - <<'PYEOF'
import json, os, signal, subprocess, sys

signal.alarm(180)  # hard backstop so a wedged demo never hangs the terminal

PLUMB = os.environ["PLUMB_BIN"]
WS = os.environ["DEMO_WS"]


class Agent:
    """One MCP session: a `plumb serve` subprocess driven over stdio
    (newline-delimited JSON-RPC 2.0, the MCP stdio transport)."""

    def __init__(self, name):
        self.name = name
        self.next_id = 0
        self.log = os.path.join(os.environ["DEMO_TMP"], f"agent-{name}.log")
        with open(self.log, "w") as log:
            self.proc = subprocess.Popen(
                [PLUMB, "serve"], stdin=subprocess.PIPE, stdout=subprocess.PIPE,
                stderr=log, text=True, bufsize=1)
        self.request("initialize", {
            "protocolVersion": "2024-11-05",
            "capabilities": {"roots": {"listChanged": True}},
            "clientInfo": {"name": f"demo-agent-{name}", "version": "0.0.1"},
        })
        self.notify("notifications/initialized", {})

    def _write(self, msg):
        try:
            self.proc.stdin.write(json.dumps(msg) + "\n")
            self.proc.stdin.flush()
        except BrokenPipeError:
            self.lost()

    def lost(self):
        """The server closed the connection: show what it said, and give up."""
        try:
            ending = f"exit status {self.proc.wait(timeout=5)}"
        except subprocess.TimeoutExpired:
            ending = "still running"
        with open(self.log) as log:
            said = "".join(log.readlines()[-20:]).strip()
        sys.exit(f"agent {self.name}: `plumb serve` closed the connection "
                 f"({ending}). Its error output:\n{indent(said or '(none)')}")

    def notify(self, method, params):
        self._write({"jsonrpc": "2.0", "method": method, "params": params})

    def request(self, method, params):
        self.next_id += 1
        rid = self.next_id
        self._write({"jsonrpc": "2.0", "id": rid, "method": method, "params": params})
        while True:
            line = self.proc.stdout.readline()
            if not line:
                self.lost()
            msg = json.loads(line)
            if "method" in msg and "id" in msg:  # server-initiated request
                result = {"roots": [{"uri": "file://" + WS, "name": "demo"}]} \
                    if msg["method"] == "roots/list" else {}
                self._write({"jsonrpc": "2.0", "id": msg["id"], "result": result})
                continue
            if "method" in msg:  # notification: ignore
                continue
            if msg.get("id") == rid:
                if "error" in msg:
                    sys.exit(f"agent {self.name}: {method} failed: {msg['error']}")
                return msg["result"]

    def call(self, tool, args):
        """tools/call returning (text, is_error)."""
        result = self.request("tools/call", {"name": tool, "arguments": args})
        text = "".join(c.get("text", "") for c in result.get("content", []))
        return text, bool(result.get("isError"))


def must(agent, tool, args):
    text, is_error = agent.call(tool, args)
    if is_error:
        sys.exit(f"agent {agent.name}: {tool} unexpectedly failed:\n{text}")
    return text


def indent(text, prefix="   | "):
    return "\n".join(prefix + l for l in text.strip().splitlines())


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
print("3. Agent A saves its edit using the version it read in step 1.")
print("   plumb refuses:")
print(indent(text))

# 4. Nothing was lost.
final = must(a, "read_file", {"file_path": shared})
body = "\n".join(l.split("\t", 1)[-1] for l in final.splitlines()
                 if not l.startswith("#") and l.strip())
print("\n4. Final content: Agent B's change is intact, nothing lost:")
print(indent(body))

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
    agent.proc.stdin.close()
    agent.proc.terminate()
PYEOF
