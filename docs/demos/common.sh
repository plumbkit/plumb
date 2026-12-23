# shellcheck shell=bash
# common.sh — what every demo here needs before its driver runs. Sourced, not
# run: it refuses where a demo must not start a daemon, finds a plumb binary,
# records it as the account's service, and cleans up on exit. It exports
# PLUMB_BIN and DEMO_TMP, and DEMO_WS (a throwaway workspace), to the driver.
#
# Plumb keeps one daemon per account, found through the account database, so no
# HOME or XDG override would keep a demo away from a daemon you already use.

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
refusing to run this demo here: it starts a plumb daemon, and an account must
run exactly one (the one your own sessions use).
Run it in a container instead: `make docker-cleanroom` from the plumb repo.
In a disposable Linux VM, set PLUMB_SEPARATE_ENV=vm.
EOF_REFUSAL
  exit 2
fi

# ── locate a plumb binary ────────────────────────────────────────────────────
DEMO_TMP="$(mktemp -d /tmp/plumbdemo.XXXXXX)"
PROFILE="" # set once this demo has recorded one
cleanup() {
  if [[ -n "$PROFILE" ]]; then
    "$PLUMB" stop --force >/dev/null 2>&1 || true
    rm -f "$PROFILE" # it may name the binary built below, which goes next
  fi
  rm -rf "$DEMO_TMP"
}
trap cleanup EXIT

if [[ -n "${PLUMB_BIN:-}" ]]; then
  PLUMB="$PLUMB_BIN"
elif command -v go >/dev/null 2>&1 &&
  [[ -f "$(git rev-parse --show-toplevel 2>/dev/null)/cmd/plumb/main.go" ]]; then
  echo "building plumb from this repo…"
  PLUMB="$DEMO_TMP/plumb"
  (cd "$(git rev-parse --show-toplevel)" && go build -o "$PLUMB" ./cmd/plumb)
elif command -v plumb >/dev/null 2>&1; then
  PLUMB="$(command -v plumb)"
else
  echo "no plumb binary found: set PLUMB_BIN, put plumb on PATH, or run from the repo" >&2
  exit 1
fi

# ── a throwaway workspace, and the binary recorded as this account's service
DEMO_WS="$DEMO_TMP/workspace"
mkdir -p "$DEMO_WS/.plumb"

# A daemon starts only from the binary `plumb service install` recorded. Never
# re-point a profile, or attach to a daemon, that is already here: it belongs to
# a plumb in use. Both checks want the positive answer, so a profile that cannot
# be read or a process table that cannot be searched refuses too.
profile="$("$PLUMB" service show 2>&1 || true)"
daemons="$("$PLUMB" debug daemons 2>&1 || true)"
if [[ "$profile" != *"no plumb service profile"* || "$daemons" != "none "* ]]; then
  # Only a profile's path: the rest of it may hold proxy credentials.
  [[ "$profile" == /* ]] && profile="${profile%%$'\n'*}"
  cat >&2 <<EOF_IN_USE
plumb is already in use on this account, or $PLUMB could not say:
run the demo in a fresh container.
plumb service show: $profile
plumb debug daemons: $daemons
EOF_IN_USE
  exit 1
fi
"$PLUMB" service install >/dev/null
PROFILE="$("$PLUMB" service show)"
PROFILE="${PROFILE%%$'\n'*}" # the first line is its path

export PLUMB_BIN="$PLUMB" DEMO_TMP DEMO_WS
# The drivers import demo_agent.py from this directory, and leave no bytecode.
PYTHONPATH="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
export PYTHONPATH PYTHONDONTWRITEBYTECODE=1
