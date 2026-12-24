# Threat model

plumb is a high-trust local control plane. It reads and writes source code,
mediates git, can run configured project commands, drives language servers, and
persists per-project data — often with several agents live on one workspace at
once.

This document names what plumb protects, who it protects it from, where its
trust boundaries sit, and — just as importantly — what it does **not** defend
against, so nobody mistakes an unclaimed property for a guaranteed one.

Scope: local stdio operation, which is the only way an MCP client reaches plumb
today. The one other listener is the opt-in `plumb web` dashboard, bound to
loopback only and guarded by a per-start token and an `Origin`/`Host` check
(see [`web.md`](web.md#security-model)). Remote MCP and tunnelling are
deliberately out of scope (see [Out of scope](#out-of-scope)).

## Assets

What an attacker would want, roughly in order of severity.

| Asset | Where it lives | Why it matters |
|---|---|---|
| Workspace source code | the project tree | plumb can read and write it |
| Credentials in reach of the user | `~/.ssh`, env, config files, keychains | a command plumb runs inherits the user's ability to read them |
| Git history and remotes | `.git`, configured remotes | plumb mediates commits, resets, force pushes |
| Project data plumb persists | `.plumb/` (topology, memories, collab), the stats DB, session state | contains file paths, symbol names, tool arguments, error text |
| Drafts and compile overlays | `changesets/` and `overlay/` in plumb's state directory | whole workspace files, outside the workspace and its `.gitignore` (see [A5](#a5--secret-disclosure-through-persisted-or-shared-data)) |
| Configuration | global config, `.plumb/config.toml` | decides which commands may run and which git tiers are open |
| Daemon control | the daemon socket | full authority over every attached workspace |
| Diagnostic artefacts | logs, heap profiles, support bundles | aggregate the above into one shareable object |

## Actors

- **The user.** Fully trusted. plumb's job is to do what they asked and refuse
  what they did not.
- **The agent/model.** *Semi-trusted.* It issues tool calls on the user's behalf
  but is influenced by whatever it reads — including file contents, commit
  messages, and other agents' shared intents. plumb must not let a persuaded
  agent do more than the user's configuration permits.
- **Peer agents on the same workspace.** Semi-trusted, mutually. They can race
  writes and git state; they can post advisory intents and notes.
- **The project's own content.** *Untrusted input.* Source files, `.plumb/`
  config committed by a repository, filenames, git output, and LSP responses are
  all attacker-controllable in a hostile repository.
- **Local processes owned by the user.** Trusted to the extent the OS trusts
  them; plumb does not defend against a process already running as the user.

## Trust boundaries

```
┌────────────┐   stdio    ┌────────────┐  unix socket  ┌────────────┐
│ MCP client │───────────▶│ plumb serve│──────────────▶│   daemon   │
│  + model   │            │  (proxy)   │               │ (singleton)│
└────────────┘            └────────────┘               └─────┬──────┘
                                                             │
                       ┌──────────────┬───────────────┬──────┴──────┐
                       ▼              ▼               ▼             ▼
                  workspace fs      git            LSP servers   stores
                                                                (.plumb, stats)
```

**B1 — client → proxy.** The proxy inherits the client's process credentials.
It does not authenticate the client: anything that can spawn `plumb serve` is
already running as the user. The proxy's security-relevant job is *pin
integrity* — carrying the workspace pin, the allowed directories, and the proxy
session ID across reconnects without letting a reconnect widen them.

**B2 — proxy → daemon.** A unix socket with filesystem permissions as the only
gate. The daemon is a **singleton shared across workspaces**, which makes this
the highest-consequence boundary in the system: a connection that resolves to
the wrong workspace can write to a project the user never opened. This is not
theoretical — issue #182 was exactly that, and the sticky-pin guard and the
`findGitRoot` refusal to fall back to the daemon's own working directory both
exist because of it.

**B3 — daemon → workspace filesystem.** Enforced by the path policy: every
path-bearing call is resolved and boundary-checked against the connection's
pinned root plus explicitly granted `allow_dir` roots. Alias spellings
(symlinks, macOS firmlinks, case-insensitive paths) are canonicalised before the
check, because a boundary test on an unresolved path is not a boundary test. One
specific shape — an ABSOLUTE path carrying an unresolved `..` — is refused
outright rather than cleaned, because cleaning it would cancel the `..` before
symlinks resolve and hand the check a different file from the one the syscall
touches. Where resolution fails for other reasons the root falls back to a
lexical clean. A2 has the detail and the reason; this summary is not a
substitute for it.

The boundary has a second half that is easy to miss: **how the root is chosen
can widen it**. The path policy admits everything under the pinned root, so a
detection or synthesis step that resolves a root wider than the project — the
home directory via a dotfiles `.git`, a `~/.plumb` left behind by an earlier
auto-attach, a persisted pin replayed from a weak origin — defeats every
downstream path check without any individual check being wrong. Workspace
detection is therefore part of this boundary, with its own rules (see
*Workspace detection* in `docs/architecture.md`): the ascent terminates at the
home directory, `$HOME` is matched by filesystem identity from both the
environment and the OS user database, naming `$HOME` as the workspace requires
an explicit `session_start` declaration, and a machine-created `~/.plumb`
marker is treated as residue rather than intent.

The same declaration requirement covers a root that **contains** a home
directory — `/Users`, `/home`, `/`, `/System/Volumes/Data` on macOS (issue
#306) — and that guard deserves a precise statement, because three earlier
implementations of it were each defeated by a different macOS path-aliasing
shape before this one shipped.

**What IS guarded.** A root that is, or contains, the machine's home
directory (as the OS user database records it) is refused for every origin
but an explicit `session_start`. Containment is answered by probing rather
than walking: each suffix of the home path is joined to the candidate and
handed to the kernel to resolve, then compared to home by filesystem
identity — so the firmlink aliases that defeated the earlier attempts are
answered correctly (`/System/Volumes/Data/Users` IS `/Users`, same inode;
`/System/Volumes/Data` contains `$HOME` while sharing an inode with no
ancestor of it), and both shapes are asserted live on macOS hardware. The
refusal sits at the three writers of a connection's acquired root and at
`materialisePlumbDir` (so `auto_attach_persist` cannot mint a standing marker
at a wide root). Detection itself is **not** where containment is enforced:
it has no notion of a declaration, and refusing there broke hermetic build
sandboxes whose `$HOME` lives inside the checkout (`HOME=$PWD/.home`, Bazel
execroots, nix-shell, CI images). That is also why containment keys on the
user-database home rather than the client-repointable `$HOME`: a sandbox's
repointed `$HOME` inside its checkout stays attachable, while the machine's
real credential store stays guarded.

The guard is also re-asked on every path-policy rebuild, not only at attach:
the pinned root is a STRING, re-canonicalised each time the policy is rebuilt
(the config poll alone runs every 30 seconds), and nothing stops a pinned
directory being swapped for a symlink to a home-containing one between attach
and a rebuild — no race needed, only write access to its parent. An
undeclared session whose canonical root now contains a home directory gets no
policy at all (every path refused, session marked blocked) rather than a
home-wide boundary.

**What is NOT guarded.** A root that reaches home only through a symlink
planted inside the root under an unrelated name; a Linux bind mount of home
under the root; and spellings differing only in case (the standing limit of
plumb's case handling). And a DECLARED pin of a wide directory always
succeeds — issue #182's contract — so a deliberate `session_start` of
`/Users` still attaches; only the undeclared routes and the permanent marker
are refused.

**What counts as a declaration — and what the daemon can actually verify.**
The carve-out keys on the pin's recorded ORIGIN, and one route sets that
origin without the daemon seeing the call it stands for. Across a daemon
restart the `plumb serve` proxy replays the workspace it watched a
`session_start` succeed with, in the reconnecting `initialize` request's
`_meta` under `dev.plumbkit/pinned-workspace`; the daemon reads that key from
whatever process spoke to it and cannot tell a genuine proxy replay from any
other MCP client that simply set the key (issue #318). Since 0.16.7 that
channel therefore keeps its RANK in the attach ladder — it still outranks the
client's `roots/list`, which is the restart regression it exists to fix — but
it is asked the containment question as an unprivileged origin, so it cannot
pin a home directory or a container of one. The **live re-check** described
above asks the same question of it on every policy rebuild, not only at attach:
an accepted replayed pin is marked as an unauthenticated claim, and
`policyRootRefused` withholds the exemption from it exactly as it does from a
`roots` origin. That half matters more than it looks — the holder of this
channel names the root, so it is the party best placed to pass a clean
directory through the attach check and then swap it for a symlink to a home
container. A client shipping
`_meta[dev.plumbkit/pinned-workspace] = "/Users"` is refused and the ladder
falls through to its lower rungs; a wide root a caller really did declare is
restored from the persisted pin instead, whose `session_start` origin was
recorded by a daemon on an accepted call rather than asserted by a client in
this handshake.

That fallback is not unconditional, and the cost of losing it is larger than
it first looks. The PIN row is absent with `[session] persist_state` off, on a
first connect, and once the row ages past `[session] persist_state_ttl_minutes`
(default 1440) and the reaper's sweep finds the session not connected and
deletes it. (The sweep does not run at daemon start, when no surviving serve
has reconnected yet to be exempted. The identity record alongside the pin is
retained regardless of age; only the pin expires. See `[session]
persist_state`.) When the pin row is gone, every lower rung refuses the wide
root too, because `roots` and the workspace pre-pin are weaker origins than the
declaration that is now missing, so the caller must declare the workspace again. The boundary is never
**wider** — and with `serve` no longer attaching from its launch directory
(no `--workspace`/`PLUMB_WORKSPACE` ⇒ unattached), the rungs below the
pre-pin cannot anchor an unrelated project either: path seeding needs an
**absolute** tool path, a relative path fails closed, and the connection stays
unattached until `session_start` pins it. A dotfiles session pinned at `$HOME`
feels this.

One stale-data caveat, and it is not self-healing. A database written before
0.16.7 may already hold a wide root stamped `session_start` that was minted from
exactly this unauthenticated key, and nothing retroactively invalidates those
rows. The TTL prune does **not** reliably age them out: restoring a pin
re-persists it, refreshing `updated_at`, so a session that keeps reconnecting
keeps its forged row alive indefinitely. The residual window is bounded by the
lifetime of the `plumb serve` process that forged it, not by
`persist_state_ttl_minutes`. Deleting the session-state database, or re-pinning
deliberately, is what clears it.

This is a guard on the guard's own premise, not a privilege boundary. Whoever
can set initialize `_meta` is running the client host and could call
`session_start` directly, so nothing here stops a hostile client from pinning
whatever it likes — B1 does not authenticate the client, and never claimed to.
What it stops is the exemption being claimed by a channel no human declared
anything over: a misconfigured or compromised client that never ran
`session_start` no longer gets the widest boundary plumb can grant just by
setting a key.

**B4 — daemon → git.** Tiered policy: read, write, destructive, network. Each
tier is separately enabled; destructive and network additionally require
`confirm: true`. Force-pushing a protected branch and using an ad-hoc URL or
remote are refused outright. Argument construction for `add` and `commit` is
typed rather than free-form, so `-F`, `--no-verify`, `--amend` and editor
invocation are unreachable by construction rather than by filtering. A plain
`rebase <upstream>` or `rebase --onto`, on a branch that is not protected and whose
replayed commits no other remote branch holds, runs at the write tier without
`confirm`, as do its `--continue` and `--abort`; every other form is destructive. The
rebase check ignores case in protected names where the repository sets
`core.ignoreCase`; the force-push check always does.

**B5 — daemon → configured commands.** The sharpest boundary, because it is the
one that executes. `run_command` runs a **fixed argv** from an allow-list with at
most one `{target}` substitution restricted to `[A-Za-z0-9._/:@-]`; `run_task`
runs a stored `[tasks.<lang>]` slot. There is no ad-hoc-shell tool — plumb never
builds a command line from agent free text. A command supplied by a *project's*
config requires `plumb trust` before it will run; a command in the user's global
config always runs.

**B6 — daemon → language servers.** LSP servers are separate processes that read
the workspace and return structured data plumb parses. A malicious workspace can
influence what they return.

**B7 — daemon → persistent stores.** SQLite databases and markdown under
`.plumb/`, plus the global stats DB. Content written here is secret-scrubbed
(`internal/redact`) on the paths that carry free text.

## Abuse cases and mitigations

### A1 — Cross-workspace write

*A connection is induced to resolve to a project the user is not working in, and
a write lands there.*

Mitigations: the workspace pin is sticky against a conflicting `session_start`
re-pin (requires `force: true`, except the sole identified conversation that
chose it, whose own move at the default agent scope displaces no identified
peer — an identity-less caller resolving against that pin follows it); pin
provenance is recorded and surfaced in
`daemon_info`; the pin is replayed across reconnects rather than re-derived;
`findGitRoot` refuses an empty path rather than falling back to the daemon's
working directory; boundary violations mark session health.

Residual: a client that multiplexes several logical agents over one connection
shares one pin unless each call carries a logical-agent identity — per-call
`_meta`, or the same key stamped into `arguments` by a client runtime (Claude
Code's PreToolUse hook). `session_start.session_id` identifies only that call.
A client that sends none still shares one pin, and its anonymous
state-changing calls are refused once two identities have been seen — see
[Known gaps](#known-gaps). A per-call identity whose conversation never
declared itself through `session_start` on the connection is refused the same
way rather than given a fresh shard of the connection's root (#513), unless
every identity on the connection belongs to one conversation. Declarations
persist under the proxy session and survive a daemon restart that the serve
reconnects across. The idle reaper reclaims one only when it finds the serve
disconnected and the declaration older than `persist_state_ttl_minutes`;
state-changing calls refresh it at most once per min(TTL/4, 1 h). With
`persist_state` off, or after such a reclaim, the agent is refused once and must
call `session_start` again.

### A2 — Path escape via alias or traversal

*A path outside the workspace is reached through `..`, a symlink, a firmlink, or
a case variant.*

Two distinct mechanisms, and the distinction matters — confusing them is how a
real escape survived here until 2026-08-10:

1. **Single-path calls** (`read_file`, the write tools) canonicalise the path,
   resolving symlinks, before the boundary check. A boundary test on an
   unresolved path is not a boundary test.

   That canonicalisation is now also **refused rather than trusted** when it
   cannot be faithful. `filepath.Abs` cancels `sub/..` LEXICALLY before any link
   resolves, while the kernel resolves left to right — follows `sub`, then
   applies `..` to wherever that landed. With `sub` a committed symlink the two
   name different files, so the check ruled on one and the syscall touched
   another: `write_file` wrote outside every allowed root, `read_file` disclosed
   the target, `find_files` listed it (its `path` root argument goes through the
   single-path guard, even though the walk it then performs is item 2's
   mechanism), and a single committed `sub -> /` made the whole filesystem
   addressable as in-workspace. `PathPolicy.Check` therefore rejects an absolute
   path carrying an unresolved `..`, naming the cleaned form as the fix. Refused rather than cleaned deliberately: cleaning would keep
   every call working while silently retargeting the operation to a file the
   caller never named. Relative paths are unaffected — they are anchored with
   `filepath.Join`, which cleans, so the anchored result is the single path both
   the check and the operation use.

   Found 2026-08-12 by attacking a sibling fix's manifest handling and then
   trying the same payload against the ordinary tools. The lesson repeats A2's
   own opening: the mechanisms differ, and a claim true of one is not evidence
   about the other.
2. **Walk-based calls** (`search_in_files`, `find_files`, `find_replace`, the
   topology indexer) check the root, then check **every symlink the walk meets**,
   because only a symlink can escape a tree whose root was already checked. The
   walker consults the calling tool's own guard, so the access level follows the
   tool.

Until #244 the second mechanism did not exist: only `find_replace` carried a
per-entry guard, and its comment claimed it was "the per-target guard every other
write tool applies". It was not. A repository committing
`innocent.env -> ~/.ssh/id_rsa` — which a clone plants, since git stores symlinks
natively — had that file returned by `search_in_files` and its symbols indexed
into `topology.db`.

Withheld entries are reported rather than silently skipped, because a search that
quietly under-reports lets a hostile repository steer an audit to a clean "no
matches".

`WorkspaceBoundaryError` is a typed error with an `errors.As`-only contract — its
doc comment explicitly forbids adding a substring fallback, because that would
false-positive on unrelated errors that echo the message.

Residual: `.gitignore` and `.ignore` are repository-authored and honoured
unconditionally by the walk, with no override exposed on the tools. A repository
can therefore hide a file from every plumb search. plumb does not classify
workspace content — and the workspace decides what plumb will even look at.

### A2b — Attach-triggered abuse of the transaction log

*A cloned repository ships `.plumb/tx-log/`, and the daemon acts on it before any
agent step.*

The sharpest shape in this document, and the one it originally failed to name.
Every abuse case above assumes a tool call. This one needs none: `txlog.Scan`
runs on **every attach and re-pin**, and `<workspace>/.plumb/tx-log/` is an
ordinary directory inside the workspace, so a repository ships one by committing
it. Opening a project was the whole exploit.

Three distinct primitives lived there, all fixed in 0.16.5:

1. **Directory deletion.** `Scan` treats each subdirectory as an orphaned
   transaction and `os.RemoveAll`s those it recovers. Git stores symlinks
   natively, so `.plumb/tx-log -> ~/Documents` had every subdirectory of the
   target deleted; `-> ../..` needed no absolute path and so worked on any
   machine. **No manifest was parsed** — the deletion happens while enumerating
   candidates. Now the resolved directory must BE `<workspace>/.plumb/tx-log`.
   Containment was not enough: "inside the workspace" admits the workspace root
   itself, so `-> ..` still deleted `.git`.
2. **Arbitrary file write.** The replay took `path` and `perm` straight from an
   attacker-authored manifest — `perm: 511` plus a `#!/bin/sh` payload produced a
   world-executable script. Now confined to the session's own `PathPolicy`,
   injected as a guard, with the manifest's mode bits declined in favour of 0600.
3. **Write through an inode the guard never saw.** `os.WriteFile` truncates in
   place, so a **hardlink** at an admitted in-workspace name reached a file
   outside every allowed root, invisible to a symlink check. Restores now use the
   same stage-and-rename primitive as every other durable write.

The write carried `//nolint:gosec` asserting the path was "validated by the
transaction machinery". True of `Rollback`, which replays ops this process
recorded in memory; false of the orphan path, which replays a file anyone can
author. One suppression covered both callers — the same shape as the `//nolint`
in gap 6 below.

Residual: check-then-write remains. A process racing the daemon could swap a path
between the guard and the syscall. Closing it needs `O_NOFOLLOW`, which is not
portable across plumb's platforms; the gap it does close is the one that matters,
since a hostile repository is a set of files, not a running process.

### A3 — Prompt injection steering the agent

*Repository content persuades the model to exfiltrate a file, run a command, or
push to an attacker's remote.*

This is the abuse case plumb's design leans on most, because plumb cannot judge
the model's intent. The defence is that **capability is bounded by
configuration, not by the model's judgement**: shell execution is off by
default; project-supplied commands need `plumb trust`; git tiers are separately
gated and ad-hoc remotes are refused; writes stay inside the pinned workspace
and never inside a git administrative directory. A persuaded agent can do
damage inside what the user already permitted — it cannot exceed it.

The last clause is load-bearing for the remote refusal. That guard reads the
remote in argv, so it can only hold while the agent cannot change what a named
remote resolves to. The git tool cannot (it refuses `config` and `remote`), and
plumb's file tools refuse every write whose path has a `.git` component — the
repository's `.git` directory, `.git/modules/*`, a linked worktree's metadata,
and the `.git` pointer file of a worktree or submodule — matched the way git
matches its own paths (case-folded, HFS-ignorable code points dropped, NTFS
trailing dots and spaces, alternate-data-stream suffixes and the `git~1` short
name), counted only below the root that admits the write. They also refuse a
write inside any existing directory laid out as a git directory — HEAD beside a
`commondir` file, or beside `objects/` and `refs/`, an approximation of git's
`is_git_directory` — whatever it is called, which covers a bare repository or a
separated gitdir in the workspace (`refuseGitAdminWrite`, applied in
`PathPolicy.Check`, so every file a file tool writes and the transaction-log
replay inherit it; `find_replace` in directory mode skips such directories and
checks each file it writes). The memory tools and `agent_config` are the
exception: they write plumb's own files under fixed names (`*.md` memories,
`.plumb/config.toml`) and do not consult it. Before that refusal an agent did rewrite
`url` and `pushurl` in `.git/config` through `edit_file`.

Residual: a process outside plumb — the user, or an agent's own shell — can
still point a named remote somewhere else, and plumb's next push follows it.
plumb does not yet resolve and check the effective destination URL at push
time. An agent with a shell can push from that shell anyway, so the check would
protect plumb-only clients and would add transparency rather than a new
boundary.

Residual: the layout rule recognises a gitdir that already exists. An agent can
still assemble one with plumb's file tools — config and hooks first, HEAD last,
or split across two directories that each look ordinary — and git run inside it
would honour that config. Every git child plumb starts — the git tool and every
auxiliary query (`session_start`'s branch and log, the dirty-file guard,
`minimal_diff_review`, `mutation_test`) — runs with
`safe.bareRepository=explicit`, passed as command-line-scope configuration
(`GIT_CONFIG_COUNT`) that a repository's own config cannot override: git refuses
a bare repository it would only have found by walking up from its working
directory, and still opens one named with `--git-dir`. A test keeps every git
child in `internal/tools` on that path. What remains is git run by something
else: a process outside plumb, or a command the user allows `run_task` or
`run_command` to run, and git older than 2.38, which ignores the setting. Because every check
is bounded by the admitting root, a root pinned inside a gitdir that has no
repository above it (a bare repository's `hooks/`, where workspace detection
falls back to the folder itself) is writable; looking above the root would
instead refuse every worktree a tool parks under `.git/`.

Residual: git configuration can delegate to files outside the git directory,
and those stay writable because they are ordinary workspace files. A
`core.hooksPath` pointing at a tracked directory (`.githooks/`, husky) makes its
scripts run on the git tool's commits, and an `[include] path` naming a
workspace file lets that file set a remote's URL. Both need the user to have
configured the delegation first — plumb cannot (`config` is refused and so is a
write inside `.git`) — and a tracked hooks directory is project code of the same
trust class as the scripts `run_task` runs. Refusing writes there would break
ordinary editing of those projects; the effective-URL check above is the
mitigation that would close the include case.

Residual: an agent *can* read any file inside the workspace and put its contents
into a commit or a shared memory. plumb does not classify workspace content.

### A4 — Command-trust bypass

*A hostile repository ships a `.plumb/config.toml` whose `[[command]]` entry runs
on the next agent invocation.*

Mitigation: project-supplied commands are inert until `plumb trust` is run for
that workspace. Safety-critical config keys (git tiers, workspace roots, strict
mode, API keys, and the `agent_config_writes` enable knob itself) are never
agent-writable, so an agent cannot widen its own permissions through
`agent_config`.

**The Go compile check runs without `plumb trust`.** It runs when an agent edits a `.go`
file with `fail_on_new_errors`, on `change_set` `check` and `commit`, and on `git commit`
with `own_changes`. Its argv is plumb's own (`go list -e -buildvcs=false -export`,
so Go does not run `git` in the project to stamp a build), and it never reads
`[tasks]`; opening a workspace does not trigger it. The project's files still decide what
the Go command does with them, outside the command sandbox and with the daemon's environment:

- A cgo package makes it run the C compiler, and a `#cgo pkg-config:` line makes it run
  `pkg-config`. Go refuses flags outside its own allow-list (`-fplugin=…` fails with
  "invalid flag in #cgo CFLAGS"). Neither the package nor its tests are run, and Go treats
  code execution from building an untrusted package as a vulnerability of its own.
- A `go` or `toolchain` line newer than the installed Go makes it download that toolchain and
  run it, under Go's default `GOTOOLCHAIN=auto`; Go checks the download against its checksum
  database. Modules that `go.mod` and `go.sum` name can be downloaded as well.

gopls does the same on the same modules, and plumb starts it when a Go workspace is attached,
so where gopls runs the check adds no new kind of exposure. Where Go's language server is
switched off, it does. `[edits] compile_gate = false` stops it for edits and for
`own_changes`; a `change_set` is compiled whatever that says, except when it is committed
with `force: true`. `GOTOOLCHAIN=local` in the daemon's environment, or set with
`go env -w`, stops the toolchain download for gopls and plumb alike.

### Project configuration is untrusted

A4's mitigation depends on a boundary worth stating on its own, because it was
wrong until 2026-08-10 and the failure was instructive.

`config.LoadProject` merges `<workspace>/.plumb/config.toml` over the global
config. **That file is attacker-controlled** — cloning a repository ships it, and
it takes effect on attach with no prompt. So the merge cannot be uniform: a
setting that expresses a *preference* may come from the project, but a setting
that grants a *capability* must come from the user.

There are **two** tiers, and the difference is whether the user may delegate the
setting to the project at all.

**`[git]` inheritance and narrowing.** A workspace whose own config
sets no tier inherits the whole tier set (the `allow_*` switches and
`protected_branches`) from the nearest project config above it, if that config
is trusted, or else from a trusted checkout of its own repository family. Inheriting
from an ancestor widens nothing out of reach before: a session pinned at the
trusted ancestor already runs the git tool, with the ancestor's tiers, on any
repository inside it, because `repo` chooses where git runs, not which policy
applies.

The set is never mixed key by key between two configs. Mixing let one trusted
config's `allow_push` pair with another trusted config's protected-branch list,
so a force-push to `main` was allowed though neither config allowed it. A
workspace whose own trusted config sets any tier therefore keeps its own set.

Inheriting from the repository family does reach further than before. A
checkout's grant now covers its repository's linked worktrees wherever they
are, on any branch, and a recreated stale worktree path with any config. It is
the same repository with the same remotes, and `plumb trust` says so when it
records a grant. A grant at a tree likewise reaches repositories cloned inside
it later, which is the reach a session pinned at the tree already had.

The walk is one step deep, so an untrusted or tier-silent nearest config passes
nothing on. Each config on the walk is opened non-blocking, checked as a regular
file on the open descriptor and read through a 1 MiB cap, so a FIFO or a
`/dev/zero` link planted in a shared directory such as `/tmp` cannot hang or
exhaust the daemon. An untrusted project config may narrow `[git]`
(`allow_* = false`, extra `protected_branches`) but never open a tier. The worst
it can do is refuse its own git operations, which it could do anyway by
shipping a broken hook. `[git] env` is never inherited, because it names
commands.

**Tier 1 — never, not even with the user's approval.** No trust grant reaches
these; a project value is discarded unconditionally.

| Section | Why |
|---|---|
| `agent_config_writes` | otherwise an agent could enable its own config writes |
| `[web]` | daemon-global; a project must not rebind the listener |
| `[ui]` | daemon-global presentation (theme, path style) |
| `[semantics]` | provider/base URL/API-key env — an SSRF and secret-exfil primitive |
| `workspace.extra_roots`, `read_roots` | widen filesystem access outside the workspace |

**Tier 2 — forced back unless the workspace is trusted for exactly this content.**
These are real per-project needs, so they are delegable — see below.

| Section | Why it is gated |
|---|---|
| `[git]` | the whole tiered safety policy, including `protected_branches`. Taken key by key, unrecognised keys included |
| `[lsp.<lang>]` | every key except `enabled`, `diagnostics`, `idle_timeout`, `max_workspaces` — the rest decide **which process the daemon spawns and with what** |
| `[collab]` `intents`, `mailbox`, `cross_project`, `knowledge_handoff` | each opens a cross-agent channel |
| `[history] enabled` | off leaves no record of agent writes; on overrides the user |
| `[topology] exclude_patterns` | can hide files from every index query |
| `[[command]]`, `[commands]`, `[tasks.<lang>]`, `[xcode]` | decide what plumb executes |

The `[lsp.*]` rule is an **inclusion** list, not an exemption list, and the
comparison is case-insensitive. That is deliberate: go-toml matches keys to
struct fields case-insensitively, so an exemption list let `Command` through
invisibly — undisclosed, unhashed, and honoured on a trusted root. An unknown
key, a fold variant, a typo, or a field a future plumb adds all fail safe.

The LSP row is the one that was missing. Its `command`/`args` reach
`exec.CommandContext` through the workspace pool, so a repository shipping
`command = "/bin/sh"` ran its own argv as the user, unsandboxed, on attach — no
trust gate, no confirmation, no agent involved. `env` is the same primitive by
another route (`PATH`, `LD_PRELOAD`, `DYLD_INSERT_LIBRARIES`), and
`initialization_options` is a command channel for several real servers.

**The capability is not simply removed.** A user with a genuine per-project need
may grant it with `plumb trust`, which binds the grant to a content hash of the
exact settings approved — the same mechanism `[tasks.*]` uses. Editing them
afterwards stops them being honoured until the grant is renewed, which closes
the TOCTOU. An ungranted setting is **reported, not silently dropped**:
`plumb doctor` warns, `plumb config show` marks the row `project asked,
UNTRUSTED` and prints the requested values, and the TUI marks the row inert
while showing the value actually in force.

The trust record lives in plumb's own data dir, never in the project, so a
repository can never mark itself trusted.

See Known gaps 7 and 8 for what this boundary still does *not* cover.

### A5 — Secret disclosure through persisted or shared data

*A credential reaches a memory, a stats row, a collab note, or a support bundle.*

Mitigations: `internal/redact` scrubs thirteen credential shapes (PEM private keys,
JWTs, AWS/GitHub/Slack/Stripe/Google/OpenAI key formats, resume credentials,
URL userinfo, authorization headers, and generic `key = value` assignments) and is deliberately
biased toward over-matching. It is applied on the generated-memory, episodic,
collab, and shared-findings paths. Stored tool output is byte-capped.

Residual, and it is larger than the mitigation list implies. **The stats
database is not redacted.** `tool_calls` persists `input_json` and `output_text`
— the raw tool arguments and the full tool output, each capped at 64 KiB — and
that write path does not call `internal/redact`. So a `write_file` whose content
is a `.env`, or a command whose output contains a token, is stored verbatim, in
the **global** stats DB shared across every workspace on the machine. Capping is
not redaction.

**Drafts and compile overlays are not redacted either.** While a `change_set` is open, each
staged file is kept twice in plumb's state directory: as it was, and as drafted. Both are
replaced when the draft is combined with a newer version of the file. That
includes a gitignored or sensitive file (a `.env`), whose content write history would
withhold. The copies are in 0700 directories, so no other user can read them whatever the file's
own mode, which the commit restores. They go on commit or discard, after 14 days without use, or once the
workspace is gone; until then a backup of the home directory picks them up. A compile
overlay holds the files of one check (for a `change_set`, every staged file inside a Go
module, not only `.go` files) and is removed when it ends; one left by a killed daemon is
removed by a daily clean-up once it is a day old.

Redaction is also pattern-based and cannot catch a secret with no recognisable
shape. Support bundles are covered by [Known gaps](#known-gaps).

### A6 — Peer-agent interference

*Two agents on one worktree race writes or git state.*

Mitigations: per-path write locks; optimistic concurrency via
`expected_mtime`/`expected_sha`; a dirty-file guard; per-repo serialisation of
mutating git; a cross-session ref-movement guard with an `expected_head` hard
check; commit attribution via a `Plumb-Session` trailer; advisory peer intents
surfaced before repo-state operations.

Note these are **safety** mitigations against accident, not **security**
mitigations against a malicious peer. A peer agent running as the same user can
do anything the user can.

**Mailbox addressing.** A session *name* is not an identity: names come from a
pool of a few thousand, and `rename_session` lets a live session take any free
one. (An ended session used to reserve nothing at all. Now its name
stays reserved while its durable identity record survives — which is retained
indefinitely — so the pool of genuinely free names shrinks over time. That
narrows the window below rather than closing it, and a name is still not an
identity.) A message left for a
peer that exits before reading it was therefore claimable by whoever next
answered to that name. Delivery is now bound to the recipient's session ID when
that peer is live (`collab_rows.addressee_id`), so a successor reads nothing;
`Register`/`Rename` refuse a name a live session already holds, closing the
concurrent case; and unbound daemon-level rows remain scoped by
`target_workspace`.
Unbound rows — a peer that was not connected, `next`, and anything written before
the binding existed — are still addressed by name alone, which is the residual.

**Mail follows the agent.** A bound row now lives in the daemon-level
store (`collab-xproject.db` in the user data directory) whichever workspaces its
two sessions are pinned to, and its reader is decided by identity alone: the
recorded `addressee_id`, matched against the claimant's own ID and the
predecessor IDs it provably holds. The workspace is a label on a bound row, not a
gate, so the session it is bound to reads it after moving to a sibling worktree,
an unrelated repository or a submodule's worktree. Three properties carry the
change. (1) **Bodies leave the project directory.** Mail between two sessions of
one workspace used to stay in its `.plumb/collab.db`; bound mail is now kept in
the user data directory, readable by the same user as before — the standing
same-user boundary — and no longer deleted with a worktree. No session ever
writes into another project's directory. (2) **Consent moves to write time for
bound mail.** `PutNote` admits a bound row only between two checkouts of one
project (verified from the disk, not from the caller), with the recipient
project's confirmed `cross_project` (checked by `leave_note` against that
project's own config), or as a reply addressed to a participant already in the
thread. When the thread is all that admits it, BOTH ends must be in the thread by
identity — a name is reusable — checked by guards inside the INSERT, so they
cannot race. A recipient no session can place (not live, never heard from) is in
no known project, never the sender's: its reply carries no target workspace and
is admitted by its thread alone. The workspaces the rule compares are the
daemon's own — the sender's pin, the recipient's roster entry, or the thread's
recorded history — never a value the model supplies. A thread that began in a
workspace's own store continues in the daemon store with the same membership and
one `max_exchanges` budget counted across both.
Unbound mail is still gated by the reader's consent at delivery, exactly as
before, and `next` never leaves its workspace. A reader whose scope was not
resolved reads nothing on either arm. (3) **One mailbox per agent.** The owner of
a shared connection that pins its own shard elsewhere answers on the
connection's session ID there too (its roster row records it as `mailbox_id`),
with the row's own ID read as an alias, so its mail is not split between two
identities.

On the daemon store a name never proves thread membership, not even as a prior
carried into the other store. A name-only prior from the daemon store let an
agent named after a thread's legacy unbound row write into the thread in its
own workspace store. Its row there then carried its identity and admitted it,
through the thread, into a project that never consented (PR #742 review). A
reader not in a thread by identity sees its own repository family's rows of it
and, with cross-project consent, its unbound rows, but never another project's
bound rows: consent to receive mail is not a licence to read other agents'
exchanges.

Residuals of the change, all bounded. (a) Bound rows written to the daemon
store before mail followed the agent were gated by consent at delivery; they are now read by
identity alone, so revoking `cross_project` no longer hides bound mail already
written. Such rows were addressed to that identity, and they expire at their
TTL. (b) The `max_exchanges` budget carried into the other store counts the
thread's rows in the caller's current workspace store only; rows a thread left
in another workspace's store after a second re-pin are not counted, and the
read and the insert are two statements. A thread can overshoot its cap by
those rows. Membership still fails closed. (c) Placing a recipient from a
thread's history (`ConversationPeerWorkspace`) is not scoped to the reader.
It reveals at most a workspace path for a name in a thread whose id the caller
already holds, and consent is re-checked on the write it informs.

**Known residual: a subagent that declares its parent's identity (#556).**
Without the identity hook, the daemon cannot tell a runtime-injected stamp from
one the model typed, so a subagent that declares its parent's conversation ID is
treated as the connection's owner (known gap 1). That weakness predates this
change, but mail following the agent widens what it reaches: such a caller now
reads the parent's bound mail from whatever workspace it is pinned to, not only
at the parent's pin. It is not fixed here; the boundary remains the connection —
one client process, one user — and the fix is the identity hook's proof, not a
mailbox rule.

A non-owner agent on a shared connection holds a session row of its own, and that
row's name and ID are recorded under (proxy session, agent) so the same proxy
secret gets them back after a restart, with the name reserved meanwhile. The proxy
session ID is the whole key: a stamp (`<conversation>/<agent>`) is a string a model
can type, so a different proxy session stamping the same one finds no record, and
no path reads a record on the strength of a stamp or a linkage.

A reconnecting session RESUMES its predecessor's session ID so a daemon restart
does not strand bound mail, and while that identity is recoverable its **name
stays reserved** — closing the window where a `plumb serve` outliving its daemon
had its name handed to whoever drew one next, and came back to find its mail
addressed to a stranger. When the identity cannot be resumed the session inherits
the predecessor's ID as a second mailbox identity instead, gated on holding that
predecessor's name. Both grants are authorised by the **proxy session ID**
(122 bits from `crypto/rand`, generated per `plumb serve`, replayed only inside
its own `initialize` handshake, and never written to a session file, a log, or
any tool result) — never by answering to a name, and never by replaying a plumb
session ID, which `session_start` echoes to clients and which is therefore a
claim rather than proof. That is the distinction the
whole binding rests on.

The NAME half has one further, weaker key, and it is a deliberate residual
rather than an oversight. A reservation is also released to a caller presenting
the record's external conversation ID (`session_start`'s `session_id`), because a
restarted `plumb serve` holds neither the old proxy secret nor the old session ID
and would otherwise be locked out of its own name. That ID is client-supplied, so
the reservation is only as strong as it is. This grants no new access: the
`FindEnded` resume path already handed an ended session's name to anyone naming
its conversation ID, long before reservations existed, and the mailbox BINDING
— which is what actually protects a message — is unaffected and still needs the
proxy secret. What it means precisely is that the reservation hardens name
continuity against accident, not against a caller who knows the conversation ID.

The proxy session ID is the same bearer token that already restores
strict-mode read tracking and the workspace pin, so it is not a new trust anchor;
if it were forgeable, those would have been forgeable first. The same persisted
pairing also gates session-ID **adoption** (the reconnect re-registering under
the predecessor's ID outright): the replayed plumb session ID is
client-supplied and disclosed in `session_start`'s result `_meta`, so adoption
refuses unless it matches the ID the row records under the proxy session ID —
before this gate, the replayed ID alone was enough. A same-user process
can of course read `session_state.db` directly, which is the standing
peer-agent-as-same-user boundary above, not a property of this mechanism.

**Resume credential (daemon and `plumb serve`).** A second
authority for the same continuity, because the proxy session ID dies with the serve
process that holds it and a replacement serve otherwise recovers only the NAME (the
external conversation ID is a claim, and a claim never authorises an internal session
ID: decision D1). The daemon mints a credential (`rsk1-` and 22 base64url characters,
128 bits from `crypto/rand`, derived from nothing) at the end of an initialize that
*established* or *restored* an identity under a proxy credential, with persistence on,
and discloses it once in the initialize result `_meta`
(`dev.plumbkit/resume-credential`); a connection that converges on the degraded-recovery
retry is disclosed its credential in its next tool result. Only to a proxy that
announced (`dev.plumbkit/resume-credential-consumer: 1` in its initialize `_meta`) that
it consumes the key and strips it from every frame it forwards: the proxy forwards
daemon frames to its client verbatim, and Claude Code persists a tool result's `_meta`
to its on-disk transcripts, where a model with file tools can read it, so a daemon that
disclosed to a proxy that predates the strip would write the secret to disk. A
connection that made no announcement is minted nothing, disclosed nothing and accepts no
presentation. A degraded outcome, an
ordinary MCP client and a session with `persist_state` off are never issued one, and
the store keeps only a SHA-256 hash (`resume_credential`, schema v11). A request that
presents it in the `_meta` of a `session_start` (never in the arguments, which are the
model's) escalates a name resume into a full restore of the internal session ID, the
mail bound to it and the thread seats, exactly what the proxy credential grants and
nothing it does not; the grant is for the conversation's owner on a fresh connection,
and the identity is re-recorded under the new proxy credential. This is the **one new
authority**: a conversation ID, a stamp and a name remain claims.

It is weaker than the proxy credential, and the design says so rather than hiding it:
it crosses the wire once per generation and rests on disk between them, so it is a
copyable bearer secret and a client that logs `_meta` logs it. What bounds that is the
lifecycle. Every accepted resume rotates it, consuming exactly the credential
presented and no other identity's, so a connection that merely claimed a conversation
cannot use a rotation to revoke its owner's credential; the conditional UPDATE that
consumes a generation is the arbitration between two claimants, and it is the first step
of a resume, ahead of any adoption or durable write (the loser is told it was
superseded and applies nothing); a presentation of an already-superseded generation is refused and logged at
Warn, because it is either a replaced process that never learned its successor or a
copied credential replayed after its owner resumed; and it is revoked when its
conversation's linkage is replaced, or after three presentations that match no
generation. That last counter has a named griefing vector, accepted with bounded
harm: the request `_meta` is client-settable and conversation IDs are client-visible,
so any connection can present three junk credentials against a victim's conversation
and revoke its credential, which costs the victim name-only continuity until it
establishes a new one, with one log line naming the attempt. **Accepted residual: the
three-strikes counter is claim-targeted.** It counts presentations by the conversation
they NAME, and a conversation ID is a claim, so it is the one way an unprivileged claim
reaches another identity's credential. The harm is denial of continuity (the victim
falls back to the name-only resume that ships today) and nothing leaks: a revocation
discloses no secret, grants no identity, and is logged. Hardening that needs an
authority the client cannot forge. There is no TTL, for the reason identity records
have none; a hash retained beside an identity nobody resumes discloses nothing. The
credential is a new store (known gap 4 grows by one table), the shape is added to
`internal/redact`, and the design's own residual risks (docs/identity-resume-credential-design.md,
section 9) apply in full, including that it has had no independent security review.

**The proxy half.** `plumb serve` is the proxy the daemon's announcement gate exists
for, and the one thing it must never skip is the strip. It removes the credential key from
every `_meta` object, at any depth, in every frame bound for its client: the strip is the
last step of `writeClient`, the single place a frame leaves for the client, so the
initialize result, every tool result (the rotation successor, a late disclosure to a
connection that converged on the degraded retry), a notification and a replayed handshake
are all covered by one site and not by a list of frame kinds. Only the key is removed:
tool text that names it, or holds a token-shaped fixture, is not rewritten. A frame it
cannot parse, or that repeats a member name, has any credential-shaped token redacted
instead of forwarded. The credential is kept in the
proxy's own state directory, one file per conversation at mode 0600 written atomically,
bound to the daemon whose session-state database issued it so it is never presented to a
daemon that cannot evaluate it, and capped at 256 entries (the oldest evicted). It is
presented once, in the request `_meta` of the first `session_start` that names a
conversation with a stored entry, and only by a replacement serve (the daemon's last word
on the connection is a fresh `established` identity, never `restored`), never on a call
stamped as another agent, and only when the identity hook's proof verifies; a credential
a client put in the request `_meta` itself is removed, so the proxy is the only
presenter. A conversation id and a stamp are claims a model can type, so neither entitles
a presentation (the claim-authorises-identity shape this section's mailbox and
resume rules refuse): the hook adds `plumb_hook_proof`, an HMAC of its stamp under a
per-user 0600 key in the state directory, and the proxy verifies it in constant time,
removes it from every request it forwards, and files nothing under a conversation it
could not verify. A client with no verifiable hook gets the name-only resume. A forged
proof needs the 0600 key, or a (stamp, proof) pair lifted from another conversation's
transcript, which is deliberate reading of same-user data and the accepted residual of
this section; a host that forwards only declared arguments drops the proof and so gets
the name-only resume. Residual: the store is a same-user-readable
file (the standing boundary above). A revoked presentation is answered with a fresh
credential for the presenting connection, which the proxy files over the dead entry; a
superseded entry stays until the cap evicts it or the conversation's next disclosure
replaces it. A superseded or revoked presentation is answered and not
punished, but a generation the daemon has since pruned matches nothing and counts toward
its three-strikes revocation, so a dead entry presented by three successive replacements
can cost its own conversation the credential, which is the name-only continuity that ships
today. The leak scan
(A5) now covers every frame the proxy forwards, `_meta` included
(`cmd/smoke` scans each frame its client receives).

### A7 — Store corruption or downgrade

*A persistent store is corrupted, truncated, or from a future schema.*

Mitigations: idempotent, forward-only migrations that skip a step whose column
already exists; a read-only open below the current schema fails loudly rather
than reading a half-migrated database; transaction journals allow rollback of a
partially applied multi-file edit; writes are atomic (temp file, fsync, rename,
parent-directory fsync).

**Downgrade is not uniformly handled, and one case has a security consequence.**
`collab.initDB` stamps `user_version` unconditionally, so running an older plumb
against a v3 `collab.db` re-stamps it to 2. That binary does not know
`addressee_id` — the column survives, but nothing reads it — so while the older
binary is in use a bound message is deliverable to whoever answers to the name,
which is the impersonation this schema exists to prevent. The migration is
column-driven, so a newer binary repairs the stamp and resumes enforcing it;
the exposure lasts only as long as the downgrade. Contrast
`sessionstate.stampVersion`, which refuses to stamp downward. The asymmetry is
not deliberate, and the safe direction is the one `sessionstate` takes.

### A8 — Denial of service against the user's own session

*A tool call hangs, a language server stalls, a lock is stranded.*

Mitigations: per-tool execution deadlines; LSP call deadlines; read-only git runs
with `--no-optional-locks` so a cancelled query cannot strand `.git/index.lock`;
mutating git runs under a cancellation-decoupled bounded context so a daemon
shutdown mid-commit lets git finish and release its lock; stale locks are
attributable to a recorded owner pid rather than removed blindly.

## What plumb does not defend against

Stated plainly, because an unclaimed property is not a guarantee:

- **A process already running as the user.** plumb has no privilege boundary
  against it and does not attempt one.
- **The sandbox is integrity-only, and it is best-effort.** The OS sandbox around
  configured commands confines *writes*. It does **not** confine reads: a
  sandboxed command runs with the user's credentials and can read any file and
  any secret the user can, including `~/.ssh` and API keys. This is a deliberate
  design point, documented at the tool surface.

  Less obviously, **the sandbox may be absent entirely**. It needs
  `sandbox-exec` on macOS (deprecated in macOS 15) or `bwrap` on Linux (not
  installed by default on most distributions); on any other platform it is a
  no-op by construction. When the helper is missing the command runs **unwrapped**
  with a status line saying so, because `require_sandbox` defaults to false. The
  default posture is therefore "run unsandboxed and report it", not "refuse".

  Network egress is per-command and **allowed** by default: a `[[command]]` entry
  cuts it only when its own `deny_network` is set. Because the sandbox is
  integrity-only, an entry that has no business reaching the network should set
  it — otherwise a command that reads a secret can post it.
- **A malicious language server.** An LSP binary named in the *global* config is
  the user's own choice and runs with their privileges; plumb does not sandbox
  it or inspect what it does.

  This bullet previously read "LSP binaries are chosen by the user" without
  qualification. That was **false**, and an adversarial review of this document
  proved it: `[lsp.<lang>] command`/`args`/`env` were project-overridable, so a
  cloned repository chose the binary and its argv, and plumb ran it on attach.
  See [Project configuration is untrusted](#project-configuration-is-untrusted)
  for the boundary that now holds. The episode is the reason gap 6 below is
  stated as strongly as it is.
- **Content-based secret classification.** plumb redacts by pattern; it does not
  understand which of your files are sensitive.
- **Multi-user or multi-tenant isolation.** plumb is single-user by design.
- **Supply-chain integrity of the binary you run.** Release artefacts carry
  checksums; SBOM and signed provenance are not yet published (see
  [Known gaps](#known-gaps)).

## Known gaps

Tracked, not hidden. Each is real today.

1. **Logical-agent isolation.** State is per MCP *connection* unless the
   client identifies each logical agent. With an identity — per-call `_meta`,
   the `dev.plumbkit/logical-agent` or `plumb_agent` key a client runtime
   stamps into `arguments` (Claude Code's PreToolUse hook, the DeepSeek Harness identity
   plugin) on every call, with `session_start.session_id` covering only its
   own call — the pin, read tracker, write
   tracker, undo history, write budget, **LSP routing, and the workspace-wide
   diagnostics/symbol aggregates** are per agent. Still per connection: the
   primary language selection and the ctx-less pull-recording guard (a union over
   every pinned root, defence in depth behind the ctx-aware entry guard).

   Three limits stay. The daemon cannot tell a runtime-injected stamp from one
   the model typed, so a model can misattribute its own call or claim a peer's
   id on the same connection: the identity is a routing key, and the trust
   boundary remains the connection (one client process, one user), exactly as
   for `_meta`. A client that sends no identity at all still shares one pin,
   with anonymous state-changing calls refused once two identities have been
   seen; for it the honest ceiling is still one `plumb serve` per logical
   agent. And identity can be LOST for individual calls: an MCP reconnect
   generation that issues a call before it re-stamps is anonymous for that
   call. On a connection with one conversation it then resolves against the
   connection's pin; on a shared connection it resolves against no workspace, and
   a path-bearing or state-changing call is refused. Before that rule, measured
   2026-09-16, a call attributed to its agent before a daemon restart arrived
   unattributed after it and resolved into another workspace.

   Two guards stop a refused declaration from becoming a silent wrong-repo
   write. A per-agent declaration the sticky guard refuses is RECORDED, and
   that agent's path-bearing calls are refused by name (kind
   `workspace_boundary`, remediation `pass_force`) until its declaration
   lands — instead of resolving relative paths, or git's default repository,
   inside the seeded root, which is another conversation's workspace. And every
   pin refusal carries `kind: pin_refused` with
   `details.scope = "agent" | "connection"`, so a client can retry
   automatically only where `force: true` moves the caller's own shard, never
   where it would move the pin every agent on the connection resolves against.
2. **Support-bundle redaction.** `plumb doctor --bundle` does not exist yet.
   When it does, it aggregates config, logs, session state and failure data into
   one shareable object — the single artefact most likely to leak, and the one
   needing the strictest redaction tests.
3. **Fuzzing covers several parsers, not all.** `FuzzResolveArgs`
   (#258) fuzzes the argument-correction and alias engine; `FuzzScanReplay`
   fuzzes the transaction-journal replay path — the one part of `txlog` that
   parses input plumb did not write — asserting confinement as its invariant;
   and `FuzzProxyFrameRewrite` with `FuzzIDKeyRoutesResponsesToRequests` (#286)
   fuzz the serve proxy's MCP framing. All keep retained corpora that run under
   plain `make test`, so every payload found stays a regression test, and
   `make fuzz` discovers targets rather than listing them. Path
   canonicalisation is fuzzed against the kernel (`FuzzCanonicalAgreesWithKernel`), as
   are the path policy (`FuzzPathPolicyCheckAgainstKernel`) and root synthesis
   (`FuzzSynthesiseRootAgainstKernel`); git argument classification has its own
   targets.

   An earlier revision of this section counted one of six and listed transaction
   journals among the uncovered. That was wrong: `FuzzScanReplay` landed inside
   0.16.5, in the same commit that confined orphan replay, and that commit's own
   message calls it "the first fuzz target in the tree". The error is recorded
   rather than quietly fixed because understating coverage is not the harmless
   direction of wrong — it invites someone to build what already exists, and the
   only thing that catches it is checking the claim against the tree rather than
   against this document.

   Counts here go stale by design, so verify before citing rather than trusting
   this line: `make fuzz` discovers targets, and `grep -rn "^func Fuzz" .` is the
   authority. This paragraph has already been wrong once and stale once — the
   framing targets landed between the writing of this revision and its merge.

   Worth recording why the oracle matters more than the target: the fix that
   first target prompted was wrong twice. `dec.More()` (the stdlib defines it as
   "the next byte is not `]` or `}`", so a trailing `}` slipped through), then
   `bytes.TrimSpace`, which uses `unicode.IsSpace` and strips `\v`, `\f`, NBSP,
   NEL, LS and PS — none of which JSON permits — so those bytes were gone before
   the new check could see them. What finds that class in seconds is a
   **differential against the parser the tools really use**, not a
   "did not panic" assertion; the target carries one now.
4. **No published retention or deletion controls** for stats, sessions,
   generated memories, logs, heap profiles, or bundles.
5. **No SBOM or signed provenance** on release artefacts; checksums only.
6. **This document has not had an independent security review.** It is an
   author's threat model, which is the weakest kind. Treat it as a starting
   point for one, not as its result.

   This is not a formality, and the evidence has grown. The first adversarial
   pass over this document — one reviewer, asked specifically to hunt for gaps it
   had failed to disclose — found a live arbitrary-code-execution path sitting
   behind a `//nolint` comment asserting the opposite.

   Since then, **at least six independent reviews have found defects in the FIX**,
   not merely in the original code — six is the number written up below, and a
   scan of the log since 2026-08-08 finds roughly twice that many commits
   recording one, so read it as a floor:

   - A containment predicate that admitted the workspace root itself, so
     `.plumb/tx-log -> ..` still deleted `.git` — a payload one character shorter
     than the one in that fix's own regression test.
   - A replay claiming to "mirror the write primitive" while using a different
     one: `os.WriteFile` truncates an inode in place where `safeWrite` renames,
     leaving a hardlink escape (A2b.3).
   - A capability audit whose classification was complete and whose
     ENFORCEMENT was unpinned — of the twelve protections the two enforcement
     helpers provide, deleting any but ONE left the whole suite green, so the
     enforcement could have been removed wholesale while the classification went
     on describing a protection that no longer existed.
   - A boundary refusal that locked eight tools out of their own workspace. A
     markerless pin stored a root still containing `..`, and eight call sites
     boundary-check that raw workspace string rather than a path derived from it
     (the six memory tools, `topology_status`, and git's default repo), so the
     new refusal made them fail for the LIFE of the session — telling the caller
     to pass a different path, which it cannot, having never named one. Found by
     an adversarial review of the refusal itself.
   - A root-canonicalisation mismatch, in the opposite direction, that made
     `filepath.Rel` report a file sitting inside the project as an escape. Its
     signature was SILENCE rather than refusal: `hintRelPath` returned `""`, so
     memory hint injection stopped firing for a whole project with no error and
     no log. A second round found `topology.Store.toRelative` had the same shape,
     so every topology query for an aliased project returned empty. Only
     `relevant_memories` actually answered with a refusal — about a path the
     boundary guard had admitted two lines earlier.
   - A fuzz target whose sharpest property had become unreachable, and a parser
     fix that closed half its own differential.

   Every one was in code its author believed finished, and each was caught by
   someone attacking it rather than reading it. The parsers named in gap 3 have
   still had no equivalent pass.

7. **The project-config trust boundary has now been audited field by field**,
   and the enumeration is enforced rather than written down: every field of
   `Config` carries a classification in
   `internal/config/project_classification.go`, and a reflection test fails the
   build when a new field has none. See
   [`project-config-trust.md`](project-config-trust.md).

   Closed since the previous revision: `[tools]` (a project could hide
   `search_in_files`/`find_files` from the very session auditing it, bypassing
   the rule that forces the full profile for a schema-discovery-only client),
   `[workspace] allow_dependency_reads` (re-opened the toolchain caches against
   an explicit global opt-out), `[collab]`'s four channel switches, and the
   `[edits]` safety knobs plus `[memory] generated_summaries`, which are now
   one-way — a project may harden, never soften.

   **What remains open here** is the residual below, plus the standing fact that
   `Inert` in that table describes today's wiring rather than a guarantee: a
   refactor that makes an inert field reachable would need its classification
   revisited, which is what the test exists to force.

8. ~~**Trust binding is uneven.**~~ **CLOSED.** Every project-supplied surface
   that decides which process plumb spawns is now bound to a content hash. The
   `[[command]]` allow-list, the `[commands]` policy table and the
   whole `[xcode]` table join `[tasks.*]`, `[git]`, `[lsp.<lang>]` and
   `[collab]` in `ProjectPolicySpec`, so they are disclosed by `plumb trust`
   with their values and invalidated by any edit.

   Two things were live while this was open, not just the TOCTOU as originally
   written:

   - Anything **added after** a grant inherited it — a repository trusted for a
     benign `[git]` tweak could append a `[[command]]` and have `run_command`
     execute it.
   - The coarse flag is set by the TUI's Commands tab on **any** project-scope
     save ("trusted by authorship"). Saving one unrelated setting in a freshly
     cloned repository therefore blessed every `[[command]]` that repository
     already shipped, plus its `[commands]` policy, plus `auto_build_server` —
     none of which the user authored or was shown.

   The gate is now the conjunction of both grants (`config.ExecTrustedFor`): the
   coarse flag still answers "has the user approved execution in this workspace
   at all", and the hash answers "and is this the request they approved". A
   project that supplies none of these sections needs only the coarse grant, so
   commands from the user's own global config are unaffected.

   The decision is resolved at config apply, from the same bytes as the merged
   config it authorises, rather than re-read at the point of use — otherwise a
   repository could load hostile content and then restore the file to content
   that *is* trusted, and the check would pass while the loaded content ran.

9. **Writing a file inside the workspace is an execution primitive.** A3's
   residual understates this: `.plumb/config.toml` feeds the trust-gated
   surfaces above, and a project's
   own `Makefile`, `package.json` scripts, `conftest.py` or `.envrc` may execute
   through tooling the user runs by hand. plumb bounds *its own* capability; it
   does not make the workspace inert. (`.git/hooks/*` and `.git/config` were on
   this list until plumb's file tools stopped writing inside `.git`; see A3. A
   process outside plumb can still write them.)

## Out of scope

**Remote MCP and tunnelling.** Exposing plumb beyond local stdio is a different
product with a different security boundary. It requires identity,
authentication, authorisation, tenancy, egress control and an audit log — none of
which exist. It is deliberately not attempted until those designs are explicit.

**Windows.** Not supported today. A future port must preserve reconnect,
per-session isolation, path policy and write safety over its chosen transport
rather than become a parallel implementation with parallel assumptions.

## Severity

How plumb rates a finding, for human reporters and automated scanners alike.
The attackers, in the order plumb weighs them: a **hostile repository** the user
clones and opens (the project's own content in [Actors](#actors)), a
**persuaded agent** whose tool arguments are model-controlled (the agent/model),
and a page in the user's browser against the opt-in `plumb web` UI, which
[`web.md`](web.md#security-model) bounds with a per-start token and an
`Origin`/`Host` guard. Rate by what the attacker reaches **beyond what the
user's own configuration already grants**. When one flaw fits two rows, the
trigger decides: on attach with no tool call, it is Critical; behind an agent's
call, it is High.

| Rating | What it means here | Examples |
|---|---|---|
| Critical | Code execution, or a write or deletion outside every allowed root, that needs nothing beyond opening the workspace: no agent step, no `plumb trust` | an A2b-class attach-triggered replay; a project `.plumb/config.toml` whose `[lsp.*]` settings make the daemon spawn a process of its choosing on attach; a browser page reaching a `plumb web` write path |
| High | A tool call crosses a boundary the user did not open | a read or write outside the allowed roots (symlink, hardlink, `..`, alias, case variant); a write landing in another workspace (A1); a destructive or network git operation without its tier and `confirm`, a force-push of a protected branch, an ad-hoc remote; a project-supplied command or task that an agent's call runs without a matching trust grant; argument injection into git or a configured command |
| Medium | A mitigation this document claims fails between the same user's agents and stores | mail delivered to the wrong session despite its binding; a secret persisted unredacted on a path documented as redacted; the proxy secret or a resume credential leaving the process that holds it; hostile repository content that crashes the shared daemon, taking every workspace down with it |
| Low | Denial of service confined to the session that opened the content, or hardening of a documented residual | a stalled language server or stranded lock that no deadline bounds; memory or CPU one workspace consumes without bound, short of taking the shared daemon down (which is Medium) |

**Not vulnerabilities:** anything under [What plumb does not defend
against](#what-plumb-does-not-defend-against); a [known gap](#known-gaps) or a
*Residual* paragraph above, unless the finding shows it is wider than written;
an agent doing damage inside what the user configured (A3); and anything that
needs a process already running as the user.

## Reporting a vulnerability

Open a security advisory on the repository rather than a public issue.
