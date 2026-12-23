# Troubleshooting

Start here when something isn't working. The fastest first step is almost always:

```sh
plumb doctor --workspace .
```

It checks the daemon, language servers, MCP client registrations, config, and
the stats DB, and prints a one-line fix for anything that fails.

## The daemon is running old code after a rebuild

The daemon is long-lived and shared across conversations, so it keeps running
the binary it started with. After rebuilding:

```sh
plumb restart           # stop it and start a fresh one; prompts if sessions are active
plumb restart --force   # skip the prompt (useful in scripts/Makefiles)
```

Active assistants reconnect on their own, but a running `plumb serve` keeps the
binary it started with. After upgrading plumb, also quit and restart every MCP
client that runs it; `daemon_info`'s `proxy version:` row shows when a client is
behind. `plumb serve` warns on stderr when the running daemon's version differs
from your binary.

## A daemon is running but its socket path is gone or replaced

If the runtime directory (sockets, pid, version file) is deleted while a daemon
is running, the daemon re-binds its socket within 30 s and clients reconnect on
their own — nothing to do.

If something else is *at* the socket path, a running daemon leaves it exactly
where it is: it never unlinks a file it did not create, and it keeps serving the
connections it already has, so it stays reachable to them and unreachable to
everyone else. `plumb doctor` and `plumb debug daemons` report it (`debug daemons`
exits non-zero and names the path), and the daemon's log says so once. What is
*not* a replacement: a chmod or a backup tool that rewrites the metadata of the
daemon's own socket. That moves the file's change time without changing its
inode, and the daemon goes on serving — doctor warns rather than fails, and
`debug daemons` still exits 0. The daemon
will not take the path back, so a live occupant has to go before a successor can
serve, and the successor refuses to start while it is there — the refusal, naming
the path, is in the daemon log (`plumb restart` then reports only that the daemon
did not come back up).

The exception is a path that nothing is listening on. When a daemon *binds* the
path — at startup, or re-binding after the path disappeared — it clears a stale
entry first: a leftover socket file from a daemon that was killed, or a regular
file somebody dropped there. That is deliberate crash recovery: it is why a
`plumb restart` after a `kill -9` needs no tidying up. What it never displaces is
a path something is answering on: there the bind fails closed and the daemon
refuses to start rather than stealing the socket. Between the check that found the
path gone and the bind that replaces it there is a window of microseconds in
which a new file can appear at the path; the bind clears it only if nothing
answers on it, and refuses — logged, retried on the next tick — if something does.
So the file you must move aside by hand is the one that is alive; a dead one goes
by itself.

## "… it has not chosen a workspace" or "several conversations share this plumb serve"

On a `plumb serve` shared by several conversations (Claude desktop's Code tab, for
one), a new identified conversation starts with no workspace and never inherits
another's. Conversations that carry no identity cannot be told apart from each other.
Call `session_start` with `workspace` set to your project's absolute root and a
stable `session_id`. A state-changing or path-bearing call that carries no identity
on such a connection is refused; on Claude Code, `plumb hooks install claude-code`
stamps every call. See the [isolation model](isolation.md).

## "… has not been read in this session"

Strict mode is on (`[edits] strict = true`). `edit_file` requires the target to
have been read via `read_file` first, with a matching mtime. Read the file, then
pass its `mtime` header back as `expected_mtime`. To disable strict mode, set
`[edits] strict = false`.

## Writes are being throttled / rate-limited

You hit the per-session write cap (default 120/min). Wait, raise
`[edits] rate_limit_per_minute`, or set it to `0` to disable the cap.

## "… is inside a git administrative directory" on a write

plumb's file tools (`write_file`, `edit_file`, `find_replace`,
`transaction_apply`, `rename_file`, `copy_file`, `delete_file`, `undo_edit` and the
symbol edits) refuse any path with a `.git` component, and any directory already
laid out as a git directory (a bare repository, a separated gitdir), so an agent
cannot rewrite a remote's URL or plant a hook and steer the `git` tool around its
own policy. The refusal is by design: change repository state through the `git`
tool, and leave anything it does not offer to a human outside plumb. This also
makes a bare repository vendored as a test fixture (`testdata/x.git`) read-only
to plumb. Reading `.git` is unaffected.

## A `git` push or commit is refused, though another checkout allows it

A disabled-tier refusal ("network operations disabled" and the like) is decided
by the **pinned** workspace's `[git]` policy, whichever `repo` the call names. When
the call targets another repository, the refusal says the pinned workspace's
policy is in force; pin the target with `session_start` to use its own. A
worktree checked out inside a trusted project, or a linked worktree of a trusted
checkout, inherits that project's tiers; `session_start` and `plumb config show`
name where the tiers in force came from.

## "… has uncommitted changes" on a write

The target file is dirty in git and a write tool refused to clobber it. Review
and commit the changes, or pass `dirty_ok: true` to the write call to proceed
anyway. This guards only pre-existing uncommitted work plumb did not create —
re-editing a file plumb wrote this session is never blocked. If it fires too
often for your workflow (you iterate on uncommitted WIP), disable the guard
with `[edits] block_dirty_writes = false`.

## "… the uncommitted-changes check could not run" on a write

The file is inside a git work tree, but plumb could not ask git whether it is
dirty: git is not installed or not on the daemon's `PATH`, or it refused the
repository (an unsafe owner, a config or index it cannot parse, or a `.git` file
that links to a directory that is gone, which is what a linked worktree is left
with when its administrative directory under the main repository's
`.git/worktrees` is removed, or the main repository moved or deleted). The guard
refuses rather than guess that the file is clean. The message carries git's own
words; fix that (or run `git status` in the directory to see the same error), or
pass `dirty_ok: true` to write without the check.

Whether a file is in a work tree is git's answer, so none of these is refused for
this: a file outside every git work tree, one that does not exist yet, and one
that git says is in no repository however much `.git` lies around it. That is an
empty `.git` directory, a `.git` directory holding only a `HEAD`, a repository
whose `HEAD` git cannot parse (git answers "not a git repository" for all three),
a repository above a `GIT_CEILING_DIRECTORIES` entry, and a `.git` file with no
`gitdir:` line in it. Only when git cannot be asked at all does plumb read the
disk, as git would: a `.git` directory counts if it holds a `HEAD` and the
`objects` and `refs` directories, and a `.git` file counts if it holds a
`gitdir:` line, whether or not the directory it names is still there.

## The TUI / `plumb sessions` is stuck on "resolving…"

The session attached but no workspace resolved. The workspace resolves on the
first tool call that carries a path, so a brand-new session can briefly show
"resolving…" until then — if it persists, the directory has no recognised
boundary: no `.plumb/` marker, no language root marker (`go.mod`,
`pyproject.toml`, …), **and no `.git/` directory** in it or any ancestor.

A git repository *is* a recognised boundary (since 0.7.20): a repo with no
language marker resolves to its git root with language `none` (filesystem tools,
stats, memory, and project config all work; LSP tools are unavailable). So the
remaining stuck case is a directory that is neither a git repo nor a marked
project. Fixes:

- Run `plumb init` in the project root to create a `.plumb/` marker, or
- `git init` the project (any git repo now resolves), or
- Enable the synthetic-root fallback: `[workspace] auto_attach = true` (see
  [Configuration](configuration.md#workspace--root-detection-fallback)).

**Claude Desktop specifically:** Desktop does not tell plumb which folder you're
working in (it sends no MCP `roots`), and the daemon is shared across all your
conversations — so a fresh Desktop session has no workspace until it gets one.
Pre-pin the project at launch — `plumb serve --workspace
/Users/you/projects/myapp` (or `PLUMB_WORKSPACE`) — and the workspace resolves
before the client says anything (the pre-pin is validated against project
markers and never overrides an explicit pin). Where one `serve` carries several
conversations (Claude desktop's Code tab), the pre-pin belongs to none of them, and
each names its own project with `session_start`. Otherwise, pin the project by
passing an absolute path to `session_start`:
`session_start({"workspace": "/Users/you/projects/myapp"})` (passing `workspace`
or an absolute `path` to any tool also pins it). plumb never guesses the
workspace from a launch directory — neither the shared *daemon's* nor the serve
proxy's — so with no roots, no `--workspace`/`PLUMB_WORKSPACE` pre-pin, and no
explicit pin the connection starts unattached and a call will say "resolving…" /
return a "pass `workspace`" error rather than silently attach the wrong project.

If you recently upgraded plumb but the daemon is still on the old build, the
fix won't be active — restart it with `plumb restart --force` (a fresh daemon
starts straight away and clients reconnect). The TUI footer shows the running daemon version; if it
lags your `plumb version`, the daemon needs restarting.

## A language's tools don't work

Plumb activates a language automatically when its server binary is on your
`PATH` — so the usual cause is a missing or unfound server. Confirm the binary
(`pyright-langserver`, `rust-analyzer`, `jdtls` + Java 21+, …) is installed and
on `PATH`, then restart the daemon (`plumb restart`) so a running daemon picks it
up. `plumb doctor` and `plumb config show` print an `active` row per language
telling you whether it's installed and enabled. If a language is *active* but you
want it off, set `[lsp.<lang>] enabled = false`.
See [Getting Started → Enabling more languages](getting-started.md#enabling-more-languages).

## No diagnostics appear after a write

The language server may be slower than the post-write wait. Raise
`[edits] post_write_diagnostics_ms` (e.g. to `1000`). On a cold module cache,
gopls may emit "not in your go.mod file" — run `go mod tidy`.

## How do I read the resolved diagnostics mode?

`[lsp.<lang>] diagnostics` defaults to `auto` (pull for Kotlin, push for
every other adapter);
setting it to `pull` negotiates the LSP 3.17 `textDocument/diagnostic` model
when the server supports it (see
[Configuration → Diagnostics mode](configuration.md#lsplanguage--language-servers)).
plumb never infers the connection's mode from cache contents — it's the
recorded negotiation outcome, surfaced in four places:

- `plumb doctor` — the live-server detail line appends `diagnostics: <mode>`
  only when it isn't the default `push`.
- `plumb debug lsp` (the `lsp-status` line) — the `diag=<mode>` field on each
  server row.
- `daemon_info` — the `lsp:` row appends `, diagnostics: <mode>` for a
  non-push mode. (The row also appends `; routed: <langs>` when per-file
  routing has reached a language server other than the primary — including on
  a workspace that has no primary at all.)
- `session_start` — the same non-default-only annotation on the LSP identity
  line.

The four resolved values are `push`, `pull`, `hybrid` (the server answers
pulls AND keeps pushing — e.g. gopls forced into pull), and
`pull-requested-but-unavailable` (you asked for `pull` but the server never
advertised `diagnosticProvider` — e.g. typescript-language-server, zls; plumb
logs one warning and the connection behaves as push).

**The `-32601` downgrade.** If a negotiated `pull`/`hybrid` connection ever
gets a method-not-found response from a pull request, plumb flips that
connection to `push` for the rest of the session, logs one warning (`pool:
pull diagnostics returned method-not-found — downgrading to push for this
session`), and does not retry the pull or flap back. The downgrade is sticky
for the life of the pool entry: it survives a hibernation wake (which re-runs
negotiation) rather than re-pulling and re-warning once per wake, and is
re-negotiated only on a genuine restart (a fresh entry / explicit server
restart). A single-URI `diagnostics` call falls back to the push open-and-wait
path; a multi-URI call now re-verifies the downgraded file inline the same way
— open-and-wait — surfacing it as UNVERIFIED only if that verification itself
cannot complete (an unreadable file or an indexing timeout), never silently
dropped or silently clean.

**Pull failures degrade explicitly, never silently.** A pull request that
errors for any other reason never reports a false "No issues" — the
`diagnostics` tool always surfaces the error text plus either the last-known
cached diagnostics (labelled possibly stale) or, if nothing is cached yet, an
explicit notice that the file's state is unverified. Retry, or set
`[lsp.<lang>] diagnostics = "push"` if a server proves unreliable under pull.

## `rename_symbol` fails with "out of range"

The LSP position index is stale after in-session edits. Recovery options:

1. Call `diagnostics` to confirm the server re-indexed, then retry.
2. Fall back to `find_replace` for the fully-qualified name, then fix bare-name
   references in comments manually.
3. `plumb restart --force` to restart the daemon if re-indexing doesn't help.

## `find_references` (or another LSP query) says the server never analysed the file

The language server answered "no package metadata for file". It has no package for
that file, so a retry or a `diagnostics` call will not help and the index is not
stale. In Go the usual cause is a build constraint the server's build does not
satisfy (`//go:build integration`, a `_windows.go` suffix). Use `search_in_files`
or `topology_search` for that file, or add the tag to the language server's build
flags.

## "LSP server not yet ready" / language is `none`

The workspace resolved but no LSP language attached — either no language server
for the project's language is installed (install it and restart the daemon with
`plumb restart`), or the root has no recognised language marker. Filesystem tools,
stats, and topology still work; LSP-backed tools won't until a language attaches.
For a project with sources but no marker (e.g. a loose Xcode / `.swift`
directory), pass `session_start({"language": "swift"})` to force the primary
server.

## Swift semantic tools are empty in an Xcode project

SourceKit-LSP needs Build Server Protocol metadata for a bare `.xcodeproj` or
`.xcworkspace`. Run `plumb doctor --workspace .`; it distinguishes missing or
malformed configuration, workspace trust, generation/restart warm-up, missing
build data, and a non-empty semantic query that proves readiness.

Manual setup remains available through doctor's exact `xcode-build-server config`
command. For automatic setup, review the workspace and add:

```toml
[xcode]
auto_build_server = true
# scheme = "MyApp"  # required only when discovery finds several schemes
```

Then run `plumb trust` in the workspace and start a new session. Plumb validates
the marker and scheme, generates `buildServer.json` with bounded argv-only
commands, and restarts only that root's SourceKit-LSP. It never runs a project
build or a shell. The external `xcode-build-server` program still invokes Xcode
and may interpolate Xcode-derived values internally, so trust only a workspace you
have reviewed.

Configuration alone does not provide compiler flags. If doctor reports warming or
unproven semantics, build the selected scheme once in Xcode; Plumb will not do so
automatically. `session_start`, `workspace_symbols`, `get_definition` (listed under `[tools] profile = "all"`), and
`find_references` repeat lifecycle-aware guidance when applicable.

## `topology_status` shows `FAILING`, or answers carry `⚠ STALE INDEX`

An indexing cycle failed (typically a SQLite I/O error) and no full resync has
succeeded since. The topology tools are answering from the last good snapshot,
which may be missing recent changes, so an empty result is not evidence of
absence. `topology_status` shows the last error and the last good sync.

1. **Wait first.** The indexer retries on its own with a full resync, backing off
   from 30 seconds to 30 minutes, and a successful resync clears the flag.
2. **If it persists, restart gracefully.** Run `plumb stop`. It sends SIGTERM
   and waits for the daemon to exit, and unlike `plumb restart` it never
   escalates to SIGKILL. Connected clients reconnect on their own: each
   `plumb serve` starts a fresh daemon within seconds.
3. **If it still fails after a clean restart, rebuild the index.** First quit
   every MCP client using this machine's plumb (agent sessions, editors).
   Otherwise their `plumb serve` restarts the daemon before you can delete
   anything. Then run `plumb stop` until it reports that the daemon is not
   running. If a daemon keeps coming back, a client is still connected: find it
   with `pgrep -fl 'plumb serve'` and quit it. Just before deleting, check that
   `lsof .plumb/topology.db` prints nothing. Then delete `.plumb/topology.db`
   and its `topology.db-wal` and `topology.db-shm` sidecars, and start a client
   again. The index is derived data, and a full rebuild of a large repository
   takes a few minutes. `plumb doctor` gives the same order when it finds the
   index corrupt.

Never delete or replace the database files while a daemon is running, including
one a connected client has just restarted. The daemon keeps writing to the
deleted file, nothing rebuilds until it restarts, and a SQLite WAL removed
under a live writer loses whatever it held. For the
same reason, inspect the index with `topology_status` or `plumb doctor`, not by
opening the live `.plumb/*.db` files with `sqlite3` or other tools.

## Answers carry `⚠ INCOMPLETE INDEX`

The index's first full pass over the workspace (a fresh clone or worktree) has
not finished, so answers cover only the files indexed so far and an empty
result is not evidence of absence. Nothing is wrong: call again once
`topology_status` reports idle.

## Too much (or too little) log output

Change the running daemon's level instantly, no restart:

```sh
plumb log-level warn     # quieter
plumb log-level debug    # verbose
plumb log-level reset    # back to the startup/config level
```

To make it permanent, set `log_level` in `~/.config/plumb/config.toml`.

## Still stuck?

- `plumb doctor --json` for machine-readable check output.
- Tail the daemon log (path shown by `plumb doctor`; under the OS log dir,
  e.g. `~/Library/Logs/plumb/daemon.log` on macOS,
  `~/.local/state/plumb/daemon.log` on Linux).
- `plumb config show --workspace .` to confirm the resolved configuration.
