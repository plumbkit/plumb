# Tools — MCP API Reference

Plumb exposes **63** structured tools to AI assistants. Every write tool is
concurrency-safe, atomic, and notifies the language server via
`workspace/didChangeWatchedFiles`.

This page documents each tool's purpose and inputs. For day-to-day workflow,
see [Getting Started](getting-started.md); for the bigger picture, see
[Architecture](architecture.md).

## Client capabilities and fallback behaviour

| Client | Native filesystem | Native shell/git | Notes |
|---|---|---|---|
| Claude Desktop | None | None | Plumb is the **only** interface — no fallback tools exist |
| Claude Code | `Read` / `Edit` / `Write` | `Bash` | Plumb adds LSP-semantic tools with no native equivalent |
| Codex | Shell (`shell` tool) | Yes | Plumb adds an LSP-semantic layer and concurrency-safe writes |
| Gemini CLI | Filesystem tools | Yes | Plumb adds an LSP-semantic layer and concurrency-safe writes |

**Result size.** A client may cap one tool result: Claude Code's
`MAX_MCP_OUTPUT_TOKENS` defaults to 25,000 tokens, and a larger result is saved
to a file the agent can open only with its native tools. For a client with a
measured cap, plumb cuts a result to fit on a line boundary (about 55 KB for
Claude Code), leads it with a `⚠ TRUNCATED` notice and ends it with a one-line
`# plumb-more:` tail naming how to get the rest: `start_line=N` for
`read_file`, a narrower request otherwise. JSON results are never cut. Other
clients get the tools' own caps (200 KiB).

**Cut results.** A result a size cap cut says so on its first line, in one form:

```
⚠ TRUNCATED — 200 of 340 lines shown (24 KiB of 41 KiB; cut at the 200-line log cap). More: none kept; re-run with start_line=201. Narrow: pattern, start_line, end_line.
```

It names how much was kept and how much exists (`340+` when the walk stopped
before it could count), what stopped it where that is not obvious, the call
that gets the rest, and the arguments that narrow the request. `read_file` and
`read_multiple_files` keep their `# plumb-read` header first and put the notice
on the line after it; a redirect or fallback note a call also carries goes
beneath the notice. `read_multiple_files` adds one notice of its own when any
file was cut, naming how many. A few results carry no leading notice because a
banner above them would misreport what was cut: write receipts that echo a
diff (the write completed in full), error text, and mail blocks appended to
another tool's result. Their own notices are unchanged.

## Conventions

These apply across many tools:

- **Paths and URIs.** Every tool accepts an absolute path *or* a `file://` URI
  for its file argument — the filesystem tools (`file_path` / `path`) and the
  LSP query/edit tools (`uri`) alike. Filesystem tools additionally accept a
  workspace-relative path, resolved against the session's workspace root; the
  `uri` tools need an absolute path or `file://` URI (the language server
  requires an absolute URI).
- **Positions are zero-based.** LSP query/edit tools that take a `line` and
  `character` use zero-based numbering (matching the LSP spec). Output line
  numbers are printed one-based.
- **Position or name.** `get_definition`, `find_references`, `call_hierarchy` and
  `rename_symbol` accept either a position (`uri` + `line` + `character`) or a
  symbol name (`symbol_name`, plain or dotted `ReceiverType.MethodName`);
  `read_symbol` takes a name only (`name`). Prefer names when available; plumb resolves them
  to the identifier's `SelectionRange.Start` and avoids hand-computed positions.
  A plain name matches a method at any depth, Go methods included (gopls names
  them `(*Recv).Method`). A symbol literally carrying the name beats a method
  that matches only once its receiver is stripped, so `Run` is the function
  `Run` even beside a method `(*S).Run`. That includes a struct field or an
  interface method named `Run`: either hides every `(*T).Run` from a plain `Run`
  lookup, and the method is addressed by its receiver (`T.Run`; `T/Run` for
  `move_symbol`). Only when no symbol carries the name itself do methods
  compete, and then equally good matches (two methods `(*A).Run` and
  `(*B).Run`) are never resolved to one silently: the read-only tools answer for
  every match; `rename_symbol` refuses and lists, for each, the
  `Receiver.Method` name that singles it out, or the `line`/`character` to retry
  with when no name does; `move_symbol` refuses and lists the `name_path` for
  each (`A/Run`, resolved against the language server's flat `(*A).Run` symbol
  and, when the server cannot answer, the topology index). A generic receiver's
  type parameters are left out: `(*S[T]).Run` is `S/Run`, and `S[T]/Run` names
  the same method, as do `*S/Run` and `(*S)/Run`; a bracket never closed
  (`S[/Run`) names nothing. When the tree-sitter fallback resolves a `name_path`
  because the language server cannot (`replace_symbol_body`, `insert_*`,
  `move_symbol`), `Parent/Name` names a declaration whose *direct* parent is
  `Parent`, and `P1/P2/Name` one whose parent is `P2`, whose parent is `P1` —
  never one that merely sits somewhere inside `Parent`, so `Outer/run` is
  `Outer`'s own `run`, not that of a class nested in it. A declaration's parent
  is the smallest named node enclosing it, or the node its extractor links it to
  (a Rust method to the type of its `impl` block, when the file declares that
  type), though not the package node Go links every top-level declaration to
  (`p/Run` is refused) or a C# file-scoped namespace; a qualified name that
  spells out the whole chain (`(*S).Run`, `Foo::run`) counts too. A path no declaration matches is refused, and so is one
  that several match — overloads, a class nested in a class of the same name, a
  C++ or Objective-C declaration beside its definition, a TypeScript class beside
  a same-named one in a `namespace` — with their lines listed. A TypeScript
  namespace is not a node, so no path through one resolves. Neither case is ever
  resolved to a same-named declaration elsewhere in the file.
- **`dry_run`.** The LSP semantic-edit tools (`rename_symbol`,
  `replace_symbol_body`, `insert_*`, `safe_delete_symbol`) default to
  `dry_run: true` — they preview the change. Pass `dry_run: false` to apply.
- **`dirty_ok`.** Filesystem and semantic write tools refuse to touch a file
  with uncommitted git changes that plumb did not write this session, unless
  you pass `dirty_ok: true`. Inside a git work tree the guard fails closed: if
  git is missing or cannot read the repository (including a `.git` file that
  links to a directory that is gone, as a linked worktree's does once its
  administrative directory is removed), the write is refused with a
  message saying the uncommitted-changes check could not run (error kind
  `dirty_check_failed`, not `dirty_file`, which is for a file that is dirty),
  and `dirty_ok: true` overrides it. Whether a path is in a work tree is git's
  answer: a directory git says is in no repository is never refused, however
  much of a `.git` is above it (past a `GIT_CEILING_DIRECTORIES` entry, an empty
  `.git`, one holding only a HEAD, a repository whose HEAD git cannot parse). A
  file not yet on disk is never refused either. Disable the guard entirely with
  `[edits] block_dirty_writes = false`.
- **`await_diagnostics` / `fail_on_new_errors`.** `edit_file`, `write_file` and
  `transaction_apply` append the language server's diagnostics for what they
  wrote, waiting at most `[edits] post_write_diagnostics_ms` (default 300 ms)
  for a fresh pass. `await_diagnostics: true` waits a few seconds longer and
  appends a labelled `diagnostics delta` line (`new_errors`, `resolved`,
  `pre_existing`). `fail_on_new_errors: true` implies it and rolls the write
  back, leaving the file unchanged, when the language server **confirms** a new
  error in the written file; an unconfirmed check, a warning, or an error in
  another file never rolls anything back. It is refused with `edit_file`'s
  `apply_partial`, and is not available for content over 1 MiB. For Go the
  compiler is asked **before** the write: see
  [Compile check before the write](#compile-check-before-the-write).
- **`expected_mtime` / `expected_sha`.** `read_file` and `read_symbol` emit a
  header line — `# plumb-read mtime=<RFC3339Nano> sha256=<hash> indent=<…>` —
  whose `mtime`/`sha256` you can pass back to **`edit_file` *or* `write_file`**
  for optimistic concurrency checks (the write is refused if the file changed
  since you read it). **Sole-agent fast path:** for a burst of sequential
  `edit_file`s to one file you can *omit* `expected_mtime` and rely on the
  exactly-once `old_string` match as the safety check — each successful edit
  returns a fresh `mtime`, so threading it forward is needless friction (and a
  stale value you carry over would be rejected). Reach for
  `expected_mtime`/`expected_sha` only when a concurrent writer may touch the
  file between your read and your write.
- **Atomicity on transport failure.** Every write stages to a temp file then
  `rename`s it into place (atomic on POSIX), so if a call dies with a
  transport/connection error (`Connection closed`) the file on disk is either
  fully written or untouched — **never partially written**. Re-read to see
  which side of the rename it landed on rather than assuming corruption.
- **Crash durability (fsync-before-ack).** Before a write is acknowledged, the
  staged temp file is fsynced and so is the parent directory after the rename,
  so a successful call survives a hard crash or power cut — the data and the
  directory entry are both on stable storage. Directory-fsync failures are
  logged but never fail an already-landed write (some filesystems refuse
  them). Disable with `[edits] fsync = false` for benchmarks or exotic
  filesystems.
- **Automatic staleness guard.** Even without `expected_mtime`, if this session
  read a file and it then changed on disk before your write, `write_file`
  **refuses** (pass `overwrite_changed: true` to override) and `edit_file`
  **warns** but still applies. A file the session never read — including a
  brand-new one — is never flagged, and a write you yourself just made is not a
  change, so consecutive edits to your own file are never flagged.
- **Who changed it.** A staleness refusal, and the `edit_file` warning, ends
  with one line saying why the file differs from your read:
  `cause: peer — <session> changed it <age> ago (history #<n>)`;
  `cause: self` (your own later write or read is newer than the token you passed);
  `cause: outside plumb` (no recorded write accounts for the change: an editor,
  formatter, git or a native tool); or `cause: unknown (<reason>)`. The line is read from
  the change history's before/after sha chain (`[history]`), looked up only once
  a guard has refused, so a clean write pays nothing. `outside plumb` is a claim
  that history was recording the whole time since your read and lost nothing, so
  it is only said then. Otherwise the answer is `unknown`, with the reason in
  brackets: `cause: unknown (history off)`; `cause: unknown (history begins after
  your read)` (history was switched on, or off and on again, after you read the
  file, so a plumb write made before it began has no row); `cause: unknown
  (history pruned)` (a prune removed rows from after your read, so the chain may
  have lost the write that explains the change); `cause: unknown (history dropped
  a write)` (the writer's queue overflowed since your read); `cause: unknown
  (history unavailable)` (history.db cannot be read, or holds no start mark for
  the project); `cause: unknown (your read time is not recorded)` (the read
  predates anything plumb remembers of it, so history's start and its losses
  cannot be ruled out); `cause: unknown (your read version is not recorded)`;
  and `cause: unknown (current content unreadable)`. A recorded peer write that
  reaches your read is named as `peer` whichever of these applies, because a row
  that exists needs no coverage. The start and prune marks are kept only by this
  plumb: a prune run by an older build removes rows without raising the
  watermark, and nothing in `history.db` lets a reader tell that it happened, so
  a refusal after such a prune can still say `outside plumb`. Another agent
  sharing your own connection (a sub-agent) is named with `(same connection)`,
  since it carries your session's name.
  A change that moved only the modification time (a `touch`, a formatter, or
  `mutation_test` restoring the bytes it mutated) is not a change: when your
  recorded read of the file holds the same content, or the `expected_sha` you pass
  matches it, the write goes through whatever the clock says. Your record of your
  own writes survives a re-pin of the session to another workspace for the files
  under the new root, so your own files are not later refused as someone else's
  uncommitted changes.
  After `cause: peer`, plumb also names what the peer changed, when it can prove
  it: `their change: (*Limiter).Allow (lines 41-43 of the current file)`, and for
  `edit_file` with a version guard, `your edit: (*Limiter).Reset — disjoint from
  their change`, or that it touches the same function or type. The peer's writes
  are undone from the current content with the diffs in write history, each
  checked against its recorded hash, so nothing is added when a diff was withheld
  or redacted, or when your own writes are among them. Names come from the
  topology index, and only while it holds exactly the current content; otherwise
  the lines are given, the reason is stated (`index behind` or `no symbol
  index`) and the comparison is by line. Doc comments, imports and other lines
  outside every declaration belong to no symbol, and lines the peer deleted are
  reported that way too. "Disjoint" means no function or type in common, not that
  the two changes cannot affect each other.
  A refusal for a file you never read (strict mode) carries no cause: you hold no
  version to be stale against. `plumb stats collisions` reports the same split
  over everything recorded.
- **Line-number gutter.** `read_file` and `read_symbol` prefix every content
  line with its 1-based file line number and a tab (`cat -n` style), so range
  math is exact. The gutter is **display-only** — strip the leading `<n>\t`
  before using a line as an `edit_file` or `find_replace` `old_string`. (If you
  forget, `edit_file` strips an unambiguous pasted gutter for you and says so.)
- **`# plumb-note` / `# plumb-warn` lines** are out-of-band annotations plumb
  adds to a tool response (large-file `file_outline` nudges, staleness warnings,
  a one-shot "daemon reconnected" note after a transparent reconnect). They are
  informational — never part of file content.

---

### Compile check before the write

With `fail_on_new_errors: true`, a call that writes only `.go` files of a Go module
in the workspace compiles them first, from copies outside the workspace. A change
that does not compile is refused and **nothing reaches the disk**, so no build,
editor or peer agent ever sees it.

- **What refuses.** A new error in a file the call writes. An error that was already
  there, or one in another file of the package, does not; the latter is listed as
  not blocking, because the first half of a two-step refactor breaks its callers on
  purpose. `transaction_apply` is checked as a whole. Packages that import the changed
  one are not compiled.
- **What a pass means.** The package compiles, with its tests when a `_test.go` file
  is written. The result says `compile check: pass`, and the call does not wait for the
  language server to confirm it. Pass `await_diagnostics: true` as well to wait anyway.
- **When there is no verdict.** `compile check: not made (<reason>)`: `go` is missing or
  took over 30 s, build tags leave the file out on this host, a package it imports does
  not compile, or a `mutation_test` run is changing files there. The write then goes
  ahead and is checked afterwards, as for other languages.

Turn it off with `[edits] compile_gate = false` (or `PLUMB_COMPILE_GATE=0`).

## Session

### `session_start`
Bootstrap tool — **call first in every session.** Returns workspace path,
language, git branch, the first 200 lines of `.plumb/context.md`, memory
names/descriptions, top-5 tool usage, 5 recently-modified files, 3 recent
commits, the live git tool policy (whether commits/destructive/push are
enabled), and active diagnostics. When `[collab] peer_awareness` is on and other
sessions are active on the workspace, it also appends an "Active peers" digest
naming them and the areas (directories/packages) they recently touched, up to three
per peer, with "(+N more)" ending the line of a peer that touched more. Idempotent.

**Last session.** When `[memory] generated_summaries` is on, the packet ends with a
`## Last session` block: what the caller's own most recent idle session did ("In
your last session, 2 hours ago, you modified `a.go` (1 write)."). A connection
that several agents share (other conversations, a conversation's subagents)
records every agent's calls under one session, so each conversation is summarised
from its own calls and its hook-stamped subagents' (`<conversation>/<agent>`)
only, and filed under the identity it answers to as a peer: the connection's for
the conversation it is linked to, its own roster identity for any other. That
identity is read from what outlives the connection (the linkage in the session
file, the roster identity recorded for the proxy session), so a daemon restart or
an idle eviction does not change whose work it was. A conversation is summarised
again only when it has made a call since its last summary. A caller with no
summary of its own is shown the newest any other session left, named and dated
("Session tall-otter (22 days ago), not you, modified …"). Calls that cannot be
attributed to a conversation (a call carrying no identity once the connection is
shared, a conversation that never held a session identity) are summarised apart,
per connection, and are nobody's. If one conversation's identity cannot be read,
the others are still summarised and the pass is tried again at the idle reaper's
next sweep (up to three attempts), which an eviction waits for only when its own
sweep starts the pass. A call recorded before the connection turned shared carries
no identity whoever made it, so it is attributed to the connection's owner, which
plumb treated as the connection until then: exact when the conversation the
connection is linked to made it, and not when another conversation used the
connection first. A caller is only ever told a
summary is its own when it was filed under its own identity (or the predecessor it
provably resumed), never because a name matches.

The git policy section says where the tiers came from when the workspace did not
set them itself: an `INHERITED` line names the trusted project config above it
(or a trusted checkout of its repository) they were taken from, and a `NARROWED`
line names what the workspace's untrusted config tightened. See
[Configuration → `[git]`](configuration.md#git--tiered-git-tool-gating).

**Brief packet.** `detail: "brief"` returns a short orientation (at most 1.5 KB)
for a caller that only needs to re-orient: the workspace, language and branch,
the session's own name, a one-line git policy (suffixed `(inherited from <dir>)`
when the tiers were inherited), a `Submodules:` line naming up to three of the
workspace's git submodules and telling the caller to pass the `git` tool a `repo`
inside one, the diagnostics count, the active peers, the memory names, and any
waiting mail. `detail: "full"` forces the whole packet, which lists every
submodule. Left unset, the packet is full on first contact and brief when the
daemon saw this `session_id` within the last 24 hours.

Both file-census walks — the `Scale:` line's count and the recently-modified
list — honour `.gitignore` / `.ignore` on top of a hardcoded floor (`.git`,
`node_modules`, `vendor`, `dist`, `build`, `.idea`, and every dot-directory),
so a workspace's generated output is neither counted as its size nor listed as
its newest work. Both stop at 50 000 files; a capped count renders as
`~50000+ files` rather than reporting the ceiling as a measurement. Both are
skipped entirely on a protected macOS root (`fsguard`).
**Inputs:** `workspace` (string, optional — defaults to the daemon's resolved
workspace, then a cwd walk; an absolute path re-pins the caller. A pin that an
earlier explicit `session_start` holds is moved only with `force: true`, except
by the conversation that chose it while that is the only identity the connection
has carried);
`scope` (`agent` (default) | `connection` — what a re-pin moves: only the
caller's own shard, or, with `connection`, every peer on the connection that never
chose a root, whose reads and undo history then reset; it needs a declared
identity, and `force` when an explicit pin holds the connection);
`language` (string, optional — force the primary
LSP language when detection cannot infer it); `session_id` (string, optional —
the caller's own stable conversation or agent id; see *Identity* below);
`purpose` (string, optional — a human-readable tag for this session, e.g.
`deploy-fix`; letters, digits, and `-` only, max 32 chars; surfaced in the TUI
session list, `daemon_info`, and `workspace_sessions`. An invalid value is
rejected with a clear error); `detail` (`brief` | `full`, optional — see
*Brief packet* above); `mail` (`claim` | `preview`, optional — `session_start`
ordinarily takes delivery of waiting mail, so a client that calls it
automatically passes `preview` to show the mail without consuming it);
`force` (bool — required to re-pin away from an explicit pin).

**Identity.** On a connection that several logical agents share (Claude Code's
subagents inherit the parent's one `plumb serve`), the daemon keys each agent's
workspace pin, read tracking, undo history and rate budget by a logical-agent
id, and refuses a state-changing call it cannot attribute. The id reaches the
daemon on three channels, strongest first: a per-call
`_meta["dev.plumbkit/logical-agent"]` set by the client's transport; the same
key, or `plumb_agent`, placed by a client **runtime** as a top-level key inside
`arguments`, which the daemon lifts out before any tool sees it (Claude Code's
`plumb hooks install claude-code` PreToolUse hook is the emitter — it stamps
every `mcp__plumb__*` call and also fills `session_id` on this tool); and
`session_id` itself, which identifies this call only: on a connection other agents
share, a later write without a per-call identity is refused. It is also the
declaration a per-call identity needs there: a state-changing call whose
conversation half no successful `session_start` on the connection has declared
(its `session_id`, or the per-call identity it ran under) is refused with that
remedy, plus `workspace` so the declared agent is not left on the connection's
root, unless every identity on the connection belongs to one conversation. A
subagent stamped `<conversation>/<agent>` rides its conversation's declaration
and works in its conversation's workspace, following it when it re-pins. Pass a stable value per agent:
the conversation id for a main thread, `<conversation>/<agent>` for a subagent.
The session **record** — the name mail is addressed to, `plumb mail
--external-id`, name inheritance on resume — is linked to the conversation half,
so a subagent declaring itself never rewrites its parent's linkage. Passing the
same id again is idempotent; a session that never passes one still has a name
and is addressable by it, but a client restart starts a new identity. The
daemon cannot tell a runtime-injected stamp from a typed one; the trust
boundary is the connection, as for `_meta` (see `docs/threat-model.md`).

### `daemon_info`
Current session name and ID, daemon version, the source commit the daemon binary
was built from (`(dirty)` when the source tree had uncommitted changes, or an
explicit `unknown` for a binary built without a revision stamp — see
[`docs/cli-reference.md`](cli-reference.md#plumb-version)), the version of the
`plumb serve` proxy the call came through (`proxy version:`; a proxy on an older
release line than the daemon is told to restart the client), Go runtime, OS/arch,
start time, and uptime; the session's `purpose` tag when set; how many `plumb
daemon` processes are running for this user (the account is meant to have exactly
one, and the row names the remedy when the count is wrong or could not be read);
the workspace pin's provenance when known
(how, when, and from where the pin was last set — pin-drift observability,
issue #182); whether the executable the daemon started from has been replaced
on disk since (`binary on disk`: `REPLACED at …` after an install or upgrade
means the daemon still runs the old build until `plumb restart`; anything it
cannot read is `unknown`, never `unchanged`); live config-store state
(generation, last reload time, and `config restart needed`, which is about
the config store only); the language-server pool (`lsp pool`: active and hibernated
servers against an advisory target of 12, an estimated RSS against 6 GiB, and
any language running over its `max_workspaces`); and this session's tool-call count plus its slowest calls
(per-call durations from recorded stats). The `lsp:` row is the caller's own: on a
`plumb serve` shared by several conversations, an agent pinned to another project
is shown that project's server (`none attached` until a call has started one), not
the connection's, and the routed languages, which belong to the connection, only
to a caller on the connection's own project. A call that carries no agent identity
on such a connection has no project to describe, and the row says so
(`unknown (this call carries no agent identity)`) rather than `none attached`.
**Inputs:** none.

`version` was merged into this tool: the old name still works as an
unadvertised alias (it took no arguments, and the answer is a superset — the Go
runtime and OS/arch rows `version` reported are here) and the result carries a
notice pointing at `daemon_info`.

### `rename_session`
Rename the current MCP session. **Inputs:** `name` (string — letters, digits,
and `-` only; user-provided case is preserved; max 25 chars).

The name must be free — free of every LIVE session, and of every name RESERVED by
a durable identity that is disconnected but recoverable. The second is what stops
a `plumb serve` outliving its daemon from having its name handed away during the
outage.

A reservation is held FOR someone, so it does not refuse the party entitled to
it: the identity that owns the name takes it back on reconnect, and so does a
restarted `plumb serve` that re-links the same conversation (`session_start`'s
`session_id`), which holds neither the old proxy secret nor the old session ID
but is the same agent. That second entitlement is only as strong as the
conversation ID the client supplies — the same basis `session_start`'s
resume-by-linkage has always had.

Reservations are enforced from the GLOBAL configuration: `[session]
persist_state` set in a project's `.plumb/config.toml` does not switch them off,
because this guard protects other sessions' names rather than the calling
session's own state. With the global setting off they are not enforced at all —
nothing would then be able to reclaim one.

A session name is the address the mailbox delivers to, so a name another **live**
session already answers to is refused (compared case-insensitively), as is `next`
— the next-arrival address. Renaming to the name you already hold is allowed, and
an ended session whose identity is not recoverable does not reserve its name.
Generated names are checked the same way at registration and re-drawn, so no two
registered sessions share one. (A session whose registration failed keeps
a display name but has no mailbox address at all, so it cannot shadow one.)

### `tool_feedback`
An agent's short note on what a plumb answer lacked or carried needlessly.
**Inputs:** `tool` (required: the plumb tool the note is about), `missing`,
`noise`, `note` (at least one; each about 500 bytes, kept with a nudge naming
every field past that up to 1,000 bytes, and refused beyond). `feedback` is read
as `note` and `tool_name` as `tool`; when a `note` is present, a `category`
label is folded into it as a `[category] ` prefix (if the prefix would pass the
1,000-byte limit, the note is kept and the label dropped, with a notice). The
tool stores nothing itself: plumb's local call record keeps every call's
arguments, and `plumb stats --context` lists the notes newest first as leads. Read-only, no
network; never include secrets or source. A `context_for_task` pack ends with a
one-line pointer to it when it has room left for one; the pointer never takes a
line's place.

### `workspace_sessions`
Same-workspace peer awareness: lists active sessions on this workspace and recent
mutating operations. Useful before editing a file a concurrent agent may have
touched.

**Inputs:** `recent_limit` (integer, optional, 1–50, default 10) — max
recent-write entries to return.

**Output sections** (plain text, one labelled block each):
- `you:` — this session's name.
- `active sessions:` — sessions currently connected to this workspace, each with
  its name, a `(you)` marker on your own row, optional `purpose` tag, client,
  attached language servers and how long since it last called. When yours is the
  only row it says so: you are the only agent here and your view of the workspace
  is authoritative. With peers present it also reminds you that any listed name is
  a valid `leave_note` target.
- `recent writes:` — the last N write/edit/rename/git/… operations by any
  session on this workspace, showing the writer, tool, relative file path,
  and age. The writer is the session name, or `<session>/<agent>` for a write
  made while several logical agents shared that connection — so four subagents
  working through one `plumb serve` are four writers here rather than one. A
  bare name means the connection had a single agent when the call was made, so
  the name identifies it exactly. Only operations that could modify the
  workspace are listed: read-only git subcommands (`status`, `log`, `diff`, …)
  and dry-run previews never appear, and a call that failed or was refused is
  kept but marked `[failed — no change applied]` — evidence of peer activity,
  not a change to re-read. A successful git commit is attributed in full: its
  line carries the writer, the commit's short SHA and subject, and the
  repository; other git writes are labelled with their subcommand (`git add`,
  `git push`). If a
  file you are about to edit appears here, re-read it first. When
  `[collab] peer_awareness` is on and the topology index has the file, each entry
  is annotated with its enclosing package/symbol (best-effort, `source=topology`).
  The feed reads the newest calls to a write tool (five for each entry asked for,
  at least 50 and at most 250) and keeps the writes among them; when those held
  fewer than `recent_limit` writes and older calls were not read, the section ends
  "the scan stopped at the N most recent write-tool calls" instead of leaving a
  window of `git status` calls to read as "none recorded". A feed with no write
  in it says "none in the N most recent write-tool calls", so the limit qualifies
  the "none" itself.

Read-only. Workspace-boundary-guarded (no other workspace's session data is
ever exposed). Backed by `internal/session` (session files) and
`stats.RecentWritesByWorkspace` (the `tool_calls` stats table). Both data
sources are read under a 500 ms hard timeout so the tool never blocks the MCP
response.

When `[collab] intents` is on, the output also lists each active session's live
intent (an unverified claim, distinct from the observed `recent_writes`); when
`[collab] mailbox` is on it lists the messages addressed to the caller that are
still unread (listed, not claimed here — reading them is `check_messages`' job),
including mail bound to the caller in the daemon-level store, matched by identity
whichever workspace it was sent from. Neither ever creates `collab.db`. With
`[collab] mailbox` on it also lists, under `your recent notes` and `conversation
volume`, up to eight of the caller's sent notes (newest first) and eight live
conversations (busiest first); a section with more says "the 8 most recent are
shown" or "the 8 busiest are shown" under its last row.

---

## Cross-agent sharing (`[collab]`)

Four advisory tools for concurrent agents. Each is gated by its own `[collab]`
flag and refuses with a clear enable hint when the flag is off. Everything is
**advisory** — nothing here ever blocks a write — **secret-scrubbed**
(`internal/redact`) before storage and **byte-budgeted** when injected. What an
agent *says* is a **claim**, rendered distinctly from what the daemon *observed*
(phase-1 peer awareness). `share_intent` and workspace-local messages (`next`,
and a message to a name nobody holds) live in
`<workspace>/.plumb/collab.db` (WAL, auto-gitignored like `topology.db`), created
lazily on first use; a message bound to a live session lives in the daemon-level
store instead (see *Mail follows the agent* under `leave_note`). Intents expire per `[collab] intent_ttl_minutes`, unread
notes per `[collab] note_ttl_minutes` (falling back to `intent_ttl_minutes`),
and with `[collab] keep_delivered_notes = true` a claimed note is stamped
far-future at delivery — the transcript survives while unclaimed rows are
pruned on the daemon session-reaper tick; `share_findings` instead writes a
durable generated memory.

**The MCP server does not push to another agent.** A preview of new mail is
appended to tool results, so an agent that is working learns of it without asking and
takes delivery with `check_messages`. With `wait_seconds`, that call blocks
server-side, so an agent that is *waiting* can hand its turn over instead of
spin-polling. An idle agent makes no tool calls,
so without a lifecycle hook it sees nothing until it does something. On Claude
Code, the `Stop` hook installed by `plumb hooks install claude-code` can wake an
idle session for a limited window (see
[CLI reference → plumb hooks](cli-reference.md#plumb-hooks)); Qwen Code, Codex and
omp cannot be woken once idle. Silence is not a refusal.

### `share_intent`
Broadcast what you are working on so peers can steer around it (e.g. "refactoring
the rate limiter — avoid `internal/tools/ratelimit*`"). You have at most one live
intent — a new call replaces it — and it is cleared automatically when your
session ends. Peers see it in `workspace_sessions`, and a peer whose write touches
a path matching your `path_globs` gets a bounded advisory hint labelled
`[Peer intent (claim, unverified): …]`; a peer about to run a repo-state git op
(`switch`/`rebase`/`reset`/`commit`/…) on a repository your intent covers gets a
similar warning. Requires `[collab] intents = true`.

**Inputs:** `body` (string, required — free text); `path_globs` (array of
strings, optional — workspace-relative globs for the area you are working on);
`ttl_minutes` (integer, optional — expiry override; defaults to `[collab]
intent_ttl_minutes`).

### `leave_note`
Send a message to a named peer session, or to `next` (whoever attaches to this
workspace next). The send half of the mailbox.

Every message belongs to a **conversation**. Omit `conversation_id` to start one
(the reply reports the new id); quote the id you were given to answer in thread.
A **thread** is capped at `[collab] max_exchanges` messages — once spent,
further replies are refused with an instruction to summarise for the human.

Be clear about what that cap is worth. plumb cannot observe a human turn, so it
counts *total* messages in a thread, not consecutive agent replies; and starting
a new `conversation_id` starts a fresh budget, which nothing prevents. It is a
speed bump that makes continuing a deliberate act, not an enforced ceiling on
how long two agents may talk.

Each message is delivered **exactly once**, by `check_messages` or the
recipient's next `session_start` — the two calls whose result the model asked
for. The block appended to an ordinary tool result is a **preview**: it shows
the message early and marks nothing read, because whether a client surfaces text
the model never requested is the client's business, not plumb's. A harness that
runs plumb's tools inside a sandboxed program discards those results, and while
the block claimed, that silently consumed the message. A previewed note is still
waiting; the sender still sees it unread until the recipient takes delivery.
Notes addressed to `next` are previewed as a count only, never a body — every
session in the workspace is a candidate and exactly one wins the claim.

A delivered message stays in the store until its TTL, which is what gives a
conversation its transcript and its exchange count — or, with `[collab]
keep_delivered_notes = true`, past it: claiming stamps the row far-future, so the
read flag is the permanence trigger and only unclaimed mail ages out. One
delivery hands over at most **three** messages, oldest first; when a batch fills
that cap the block also states how many more were waiting at that moment and
points at `check_messages` (no wait) to drain them before replying.

A message is addressed to a **session**, not to a name. When the peer you name
is connected, the message is bound to that exact session and only it can ever
read it. Session names are reusable — an ended session does not reserve its
name, and any session may `rename_session` to a free one — so without that
binding a message its recipient never read would be handed to whoever next
answers to the name, bodies included, while the sender was told it reached the
peer it meant. The trade is deliberate and stated in the reply: a bound message
**expires unread if its recipient never comes back**, which is the right failure
for a private message. Addressing a peer that is *not connected* stores no
binding and is delivered by name, as is `next` — that one is a first-claimer
race by design. Messages written before this existed are likewise unbound and
keep delivering by name. A **daemon restart does not orphan bound mail**: the
reconnecting session RESUMES the identity its durable record proves it holds, so
it reads its own mail under its own ID — and the record is selected by the proxy
session ID `plumb serve` replays in its handshake, never by answering to a name.
While that identity is recoverable its **name stays reserved**, so no new session
can be given it and come back to find its mail addressed elsewhere.

When the identity cannot be resumed — a predecessor connection still detaching,
or a genuinely different live owner — the session runs under a temporary one and,
if it holds the predecessor's name, inherits that predecessor's ID as a second
mailbox identity so mail still reaches it. That is the degraded path: the durable
record is left untouched and a later reconnect resumes the identity properly.

Addressing a session pinned to a **different workspace** is refused up front
unless *that* project has already set `[collab] cross_project = true` — the
send fails with a clear reason rather than being accepted only to sit
unclaimed until it expires. The exception is another checkout of the **same
repository**: a linked worktree and its main checkout, sibling worktrees, or a
submodule and its superproject (either way round, and transitively). Those are
one project and need no opt-in. Membership is git ownership verified on disk,
never path nesting: a worktree's link must be confirmed by the back-link git
writes inside the repository's own `.git`, so a plain directory nested in a
project, or a repository cloned inside it, is still another project. Once confirmed, cross-project messages are stored
in a daemon-level database, never in the recipient's directory — no session
ever writes into another project's workspace — and are labelled with the
sending project when read. `next` is always same-project: "whoever attaches
next" has no meaning across projects. Requires `[collab] mailbox = true`.

**Mail follows the agent.** A message addressed to a live session is **bound**
to that session's identity, and a reply in a thread is bound to the participant
the thread records. Bound mail is kept in the daemon-level database (in the user
data directory, beside `stats.db`), not in either workspace, and the session it
is bound to reads it from **whatever workspace it is pinned to** when it looks —
a sibling worktree, an unrelated repository, a submodule's worktree — without
pinning back. The workspace it was sent to is shown as a label only. Deleting a
worktree therefore no longer deletes the threads its agents held. Who may read a
bound message is decided by identity alone: a session that merely answers to the
same name, in that workspace or any other, never reads it. Whether a bound
message may be *written* is decided once, when it is sent: within one project
it needs nothing; to another project it needs that project's `cross_project`;
and a reply in a thread you already share with the recipient is admitted
either way, so a conversation survives its participants moving between
projects. `next` mail and a message to a name nobody holds stay in the
workspace's own `collab.db`, where the place is the point. A thread started
before this change stays readable where it is, and its next bound reply
continues it in the daemon-level database.

**Inputs:** `body` (string, required — the message); `to` (string, optional — a
peer session name, or `next` (default)); `conversation_id` (string, optional —
reply into an existing thread).

### `check_messages`
Read messages other agents have sent you, optionally waiting for one. The receive
half of the mailbox, and what makes an actual back-and-forth possible.

With `wait_seconds` omitted or `0` it returns immediately with whatever is
waiting. With a positive value it **blocks** until a message arrives or the wait
expires, capped by `[collab] max_wait_seconds` (default 55 s, kept below the
client's own MCP call timeout). That is how a session hands its turn to a peer
after asking something, at a cost of one tool call per turn rather than one per
poll. Requires `[collab] mailbox = true`.

It also reports **your own unread mail**: every message you sent that nobody has
read yet, with its age, appended to whatever else it returns. That is the one
fact a sender cannot otherwise observe — plumb does not push, so "no reply"
means either the peer read it and has not answered or never read it at all, and
only this separates the two. It matters more since messages became bound to a
session, because a bound message expires unread rather than passing to a
successor. It reads both stores regardless of your own `cross_project` setting
(that flag gates what this project will *read from* another, and these rows are
your own), which is also where it earns most: a cross-project message to a
recipient who never opted in expires unread by default. Listing is a **read** —
it never consumes the message on the recipient's behalf. Silence means
everything you sent has been picked up.

**Inputs:** `wait_seconds` (integer, optional — block up to this long; `0`
default).

### `share_findings`
Hand off what you have just learned as a durable, searchable memory *now*, instead
of waiting for the idle episodic summary that fires when your session ends. It
rides plumb's generated-memory pipeline end-to-end: the body is secret-scrubbed,
stamped with your session and the date as provenance (`confidence=generated`),
written under `<workspace>/.plumb/memories/` as `finding-<timestamp>-<session>`,
and FTS-indexed. Peers discover it through the ordinary channels —
`search_memories`, `workspace_search`, `relevant_memories`, memory hint injection,
and the next `session_start`. It is **agent-generated** content: labelled
lower-confidence than a user-written memory and never displacing one in a capped
hint slot, and it counts against the same `[memory] generated_memory_keep`
retention pool as an idle `episodic-*` summary. Rule-based only — you supply the
text; there is no LLM summarisation. Requires `[collab] knowledge_handoff = true`.

**Inputs:** `summary` (string, required — a one- or two-line headline, stored as
the memory body); `description` (string, optional — longer detail appended below
the summary); `paths` (array of strings, optional — workspace-relative globs the
finding is about, stored as frontmatter so `relevant_memories` and hint injection
route it to those files).

---

## LSP queries

### `workspace_symbols`
Search symbols by name across the **entire workspace** via the LSP index;
stdlib/dependency hits are filtered out. Matches the query names exactly (by
own name, whole name or dotted tail, case ignored) are listed first; the
language server's list stops at 50 with a count of the matches left out. When
the index answers instead (the server errored, timed out or found nothing), up
to 100 index hits are listed. Matches inside a linked git worktree nested under
the workspace are left out and counted in one line; search from that worktree's
own workspace to see them. Prefer over text search for name lookups. Pass
`uri` to restrict the same search to a **single document** — a
case-insensitive substring match over that file's symbol tree, children
included. **Inputs:** `query` (string, required), `uri` (string, optional —
absolute path, `file://` URI, or workspace-relative path; omit it for the
workspace-wide search). Falls back to the topology index (annotated
`source=topology, mode=indexed-approximate`) when the LSP errors or times out
and `[topology]` is enabled. `find_symbol` was merged into this tool: the old
name still works as an unadvertised alias — `query` and `uri` pass through
unchanged, a uri-less call now runs the workspace-wide search it used to
redirect to, and the result carries a notice pointing at `workspace_symbols`.

### `get_definition`
Source location where a symbol is defined. **Inputs:** `uri` (required), and
either `line` + `character` or `symbol_name`. Hidden from `tools/list` by default: `lsp_query` reaches it, `[tools] profile = "all"` lists it, and a call by name runs it either way.

### `explain_symbol`
Hover documentation and type information for a symbol. **Inputs:** `uri`
(required), and either `line` + `character` or `symbol_name`. Hidden from `tools/list` by default: `lsp_query` reaches it, `[tools] profile = "all"` lists it, and a call by name runs it either way.

### `file_outline`
A token-cheap skeleton of a file: every function, type, method, class, and
constant rendered as its **signature line with the body collapsed**, nested by
containment, with byte-precise 1-based line ranges — a 2000-line file's shape in
a few hundred tokens, so you can decide what to read without reading it.
**Inputs:** `uri` (required), `include_docs` (bool, default true — prepends the
first line of each symbol's leading doc comment). Symbols come from the language
server (`documentSymbol`) when one answers; when the server is cold or does not
cover the file it falls back to the **tree-sitter topology index** (so the
outline still works for files no warm LSP serves), and the output is annotated
`source=lsp` or `source=topology`. Multi-line signatures are joined; the body
opener (`{`) and everything after it is stripped. Shares the documentSymbol
cache with the other symbol queries, so a warm outline reuses an existing
query. `list_symbols` was merged into this tool: the old name still works as an
unadvertised alias (its `include_signatures` flag is dropped — the outline
always renders signature lines) and the result carries a notice pointing at
`file_outline`.

### `find_references`
All usages of a symbol across the workspace, each with its source line.
**Inputs:** `uri` (required), either `line` + `character` or `symbol_name`,
`include_declaration` (bool, default true). The file is opened on the language
server for the request and closed again when the call ends: a server serves an
open document from its in-memory copy, which a later write to the file does not
update, so a document left open would make the next diagnostics answer about
text that is no longer there. Calls on one file overlap safely on every adapter:
the close is sent when the last call holding the document ends, and where a
server keeps documents open for its own queries (swift, zig, html, kotlin) a
request in flight keeps its document open too, so a call by `symbol_name` is not
left without the file it is asking about. A server that clears a document when it
is closed (pyright) does not leave the file looking clean: `diagnostics` verifies
it again on its next call, including a call made straight after this one. A
server that publishes in stages (gopls sends an empty list before the errors it is
still working out) does not either: an empty report is given out as clean only
once the server has been quiet about the file for 200 ms. A server that runs a
background build check (rust-analyzer's `cargo check` after every save) is held
to the same rule: the check's findings arrive after the empty syntax-pass report,
so while it is in flight an empty report is not believed, and if the check
outlasts the settle bound the answer is `UNCONFIRMED`, never clean.

### `call_hierarchy`
Incoming and outgoing calls for a function. **Inputs:** `uri` (required), either
`line` + `character` or `symbol_name`, and `direction` (`incoming` | `outgoing` |
`both`, the default). Without language-server call-hierarchy support (for example
`zls`) it falls back to the topology call graph, marked `source=topology`; asked
about a type it says so and points to `type_hierarchy`, `find_references` or one
of the type's methods. The cause it gives for a missing hierarchy claims only what
the server's own `initialize` result backs. plumb's handshake advertises
`textDocument.callHierarchy` (not dynamically registered: plumb reads no
`client/registerCapability` for it, so a server that registers it later would go
unseen) and `window.workDoneProgress`. A server that declared no call hierarchy
is said to have *declared* none, not to lack it: before the handshake advertised
call hierarchy, `typescript-language-server` declared the provider only to a
client that did, yet answered the request regardless, so a missing declaration is
evidence about the handshake and not proof the server cannot answer. A server that
declared it but resolved nothing is said to have found no callable symbol, or not
to have finished indexing. Where the server reports work-done progress (plumb
answers its `window/workDoneProgress/create` request and tracks `$/progress` per
server) the note says `still indexing` and quotes the titles the server gave, such
as `"Indexing"`; work that has made no report for two minutes no longer counts.
Where it reports none the note says so and cannot rule indexing out, because a
server only reports what it chooses to (pyright, zls and the HTML server send no
progress at all, typescript-language-server reports only the first load of a
project, and rust-analyzer's `cargo check` is not counted, since it does not stop
it answering). The declaration and the progress are looked up only where a note
prints them, because on the daemon's routing proxy the lookup can start the
server that owns the file.
Hidden from `tools/list` by default: `lsp_query` reaches it, `[tools] profile = "all"` lists it, and a call by name runs it either way.

### `type_hierarchy`
Supertypes and subtypes of a class or interface. **Inputs:** `uri` (required),
either `line` + `character` or `symbol_name`, and `direction` (`supertypes` |
`subtypes` | `both`, the default). Hidden from `tools/list` by default: `lsp_query` reaches it, `[tools] profile = "all"` lists it, and a call by name runs it either way.

### `lsp_query`
One listed schema for the four default-hidden navigation tools.
**Inputs:** `op` (required: `definition` → `get_definition`, `hover` →
`explain_symbol`, `calls` → `call_hierarchy`, `types` → `type_hierarchy`),
`uri` (required), either `line` + `character` or `symbol_name`, and for `calls`
/ `types` an optional `direction` (`incoming`/`outgoing` or
`supertypes`/`subtypes`; `both` by default). It checks the op and that the
direction fits it, then hands every other argument unchanged to the registered
tool a call by name would reach, so the answers are identical. It exists for
clients that build their tool set only from `tools/list` (Claude Code, Kimi
Code), which cannot otherwise reach the hidden four.

### `diagnostics`
LSP errors, warnings, and hints. **Inputs:** `uris` (array of `file://` URIs —
omit or pass `[]` for all files with issues; one URI for a single file; many
URIs to batch). A single call replaces multiple per-file calls. The
`plumb-diagnose` skill puts this in the wider triage loop: reading a refusal,
getting compile truth, and telling a broken tool from a server that has not
warmed up.

Mode-aware: on a connection negotiated for `pull`/`hybrid`
(the default for Go and Kotlin, else `[lsp.<lang>] diagnostics = "pull"`, see
[Configuration](configuration.md#lsplanguage--language-servers)), the tool
pulls on demand via LSP 3.17 `textDocument/diagnostic` — reusing result IDs
and unchanged reports, folding in related documents, and pulling multiple
URIs at bounded concurrency; a `push`-mode connection keeps the existing
open-and-wait behaviour. A pull that fails never reports a false "No
issues" — it surfaces the error plus the last-known cached diagnostics,
explicitly marked stale or unverified. A file the server does not answer pulls
for (`go.mod`, or a Go file the build leaves out) is answered from its pushes.
The no-URI (whole-workspace) query
runs a `workspace/diagnostic` sweep only when the server advertises that
capability; a `hybrid` server without it is answered from what it pushes, as in
`push` mode, and a `pull`-only one returns the cached view plus an honest note that
only already-analysed or already-pulled files are covered — pass `uris` to
check specific files.

A background build check is the same hazard on a warm server. rust-analyzer runs
`cargo check` after every save and publishes the findings about a second after
the empty syntax-pass report, so an empty snapshot taken while the check runs is
not the server's last word. `diagnostics` waits for the check to end (bounded by
the same settle bound) and reports what it found; if the bound runs out first the
answer is `UNCONFIRMED`, naming the check, and never clean. A batch lists such a
file as unverified instead of settling it.

A clean result names what was not looked at. "All tracked files are clean" is
only said when something checks every tracked file; otherwise the verdict lists
the languages with no language server or checker (`not checked: svelte (2
files)`), because a file nothing looked at reads exactly like a clean one. A file
of a language with no adapter goes to whichever server the project's own language
routes it to, and where that is a server that reads it (a `pom.xml` in a Java
project for `jdtls`, a `tsconfig.json` or `jsconfig.json` under TypeScript for
`typescript-language-server`, C, C++ and Objective-C in a Swift project for
`sourcekit-lsp`) the file is listed apart as `unconfirmed`, naming that server:
it is not "not checked", since a server reads it, and not clean either, since a
server handed a file does not thereby report on it (`typescript-language-server`
publishes nothing for a broken `tsconfig.json`). A verdict with any such file
opens `Partial verdict — clean (Go)`, or `No verdict` when nothing else was
checked, so it is never mistaken for `No issues found — clean`. The same file in
a project whose server does not read it (a C file in a Go project goes to `gopls`)
is `not checked`, and where the routing is not known no server is named. When
the same label would appear in both lists (a C file in a Go project beside one in a
nested Swift project), each entry names its files, relative to the directory they
share, so the two do not read as a contradiction.

The same honesty applies to a **cold** server. While a language server is
still completing its handshake it does not fail — it simply has not published
anything yet, so a report taken then would read as a clean bill of health. Any
report assembled while the server is warming is therefore labelled
`INCOMPLETE`, with the elapsed warm-up time and a `daemon_info` pointer: a
clean result there is **not** proof the code compiles. The label is applied to
every outcome, not just an empty one (a partial set can be missing whatever the
server has not reached yet), and a multi-URI batch is labelled when the server
behind *any* of its URIs is warming — batches can span languages, and so
servers.

---

## LSP semantic edits

All default to `dry_run: true`. When applied, semantic edits use the same
write-tool bookkeeping as filesystem writes: path locks, dirty guards,
`workspace/didChangeWatchedFiles`, cache invalidation, undo capture, topology
refresh, quality hooks, and differential post-write diagnostics.

**Prefer these over `edit_file` for whole-declaration changes.**
`replace_symbol_body` / `insert_before_symbol` / `insert_after_symbol` /
`safe_delete_symbol` address a declaration by `name_path` (e.g.
`"ClassName/methodName"`) — no line/character coordinates, no hand-computed
ranges, no read-modify-write of the surrounding text. Reach for `edit_file`
when you're changing a fragment *within* a declaration (a few lines, a
string, a single statement); reach for the symbol-edit family when you're
replacing, inserting around, or deleting an entire function, method, type,
or other named declaration. Neither `edit_file` nor `transaction_apply`
requires raw coordinates by default — both default to `old_string` /
`new_string` string matching, and `transaction_apply` has no coordinate mode
at all; `edit_file`'s line/character `range` mode is an optional fallback,
not the primary path.

### `rename_symbol`
Workspace-wide rename via LSP — scope- and type-aware, updates every reference.
**Inputs:** `uri`, `new_name` (required), either `symbol_name` or `line` +
`character`, `dirty_ok`, `dry_run` (default true), `structural_fallback`
(default false). Prefer `symbol_name`; raw positions recover from narrow
"no identifier" misses by snapping once to the enclosing symbol's identifier.
When the language server cannot compute the rename (an error, or an empty edit
set — common with sourcekit-lsp before the build graph resolves), the tool
returns actionable guidance. Pass `structural_fallback=true`
to fall through to a best-effort, identifier-boundary text rename via
`find_replace` (word-boundary match across same-extension files, honouring
`dry_run`) — **not scope-aware**, so review the preview before applying.
The response carries a per-file unified diff of the change — a preview in
dry-run, the applied change otherwise — unless `show_write_diff` is disabled;
diffs are capped at 20 files with an "and N more file(s)" summary. The
structural-fallback path instead surfaces `find_replace`'s own match output.

### `replace_symbol_body`
Replace a symbol's entire declaration. **Inputs:** `uri`, `name_path`,
`content` (required), `include_doc_comment` (bool), `dry_run`, `dirty_ok`.

### `insert_before_symbol`
Insert text immediately before a symbol's declaration. **Inputs:** `uri`,
`name_path`, `content` (required), `include_doc_comment` (bool), `dry_run`,
`dirty_ok`.

### `insert_after_symbol`
Insert text immediately after a symbol's declaration. **Inputs:** `uri`,
`name_path`, `content` (required), `dry_run`, `dirty_ok`.

### `safe_delete_symbol`
Delete a symbol only if it has no external references (reports them and refuses
otherwise). **Inputs:** `uri`, `name_path` (required), `include_doc_comment`
(bool), `dry_run`, `dirty_ok`.

### `move_symbol`
Relocate a whole top-level declaration (function, method, type, const, or var)
from one file to another **within the same directory/package**, atomically — the
declaration is removed from `source_uri` and appended to `destination_uri` in a
single all-or-nothing write (destination-write failure rolls the source back, so
the symbol is never duplicated or lost). **Inputs:** `source_uri`, `name_path`,
`destination_uri` (required), `include_doc_comment` (bool, **default true** — a
relocated declaration keeps its doc comment), `create_destination` (bool,
default false; a created Go file is seeded with the source's `package` clause),
`dry_run` (default true), `dirty_ok`. Locates the symbol via the LSP
document-symbol tree, falling back to tree-sitter when the server is cold.
**Conservative v1:** it does **not** rewrite references or imports, so a move
that would change the symbol's package or import path — a different directory, or
a different Go `package` clause — is **refused** rather than applied
half-correctly. Also refuses an ambiguous bare name, a missing destination
without `create_destination`, out-of-workspace paths, and — for Go — a
destination whose build constraints differ from the source's: **explicit**
(`//go:build`/`// +build` comments) or **implicit** (the `_GOOS`/`_GOARCH`/
`_GOOS_GOARCH` and `_test` filename-suffix conventions, e.g.
`handlers_linux.go` or `foo_test.go`), compared independently — not for
cross-axis equivalence, so a plain file with `//go:build linux` moved into a
`_linux.go` file is still refused. Moving a declaration between differently
constrained files would silently change what compiles per platform/tag, or
drop it from the production build entirely (the `_test.go` case). The
response carries a unified diff of both files (preview in dry-run, applied
change otherwise) unless `show_write_diff` is disabled. Undo is per-file:
reverting a move takes **two** `undo_edit` calls (source, then destination),
with a transient intermediate state where the declaration is duplicated in
both files.

> `name_path` is a slash-separated symbol path within the file, e.g.
> `"ClassName/methodName"` or just `"funcName"` for a top-level symbol.
>
> `include_doc_comment` extends the edit over the doc comment of the symbol the
> tool resolved, and never resolves the `name_path` a second time: the extractor's
> byte-precise span when a tree-sitter node of that name starts on the symbol's
> first line, the contiguous comment lines above it otherwise.
>
> All four append a unified diff of the change to their response — a preview in
> `dry_run`, the applied change otherwise — gated by `[edits].show_write_diff`
> (default on; same toggle as `edit_file`/`write_file`).

---

## Filesystem reads

### `read_file`
Read a file's text. **Inputs:** `file_path` (required), plus an optional line
window — either plumb's `start_line` + `end_line` (1-based, inclusive) or Claude
Code's native `offset` (first line) + `limit` (line count). `start_line` and
`offset` are synonyms; `limit` and `end_line` are mutually exclusive. Binary
files rejected; output capped at 200 KiB. Emits the `# plumb-read …` header.
Each content line carries a display-only 1-based line-number gutter (`<n>\t`,
`cat -n` style) — strip it before reusing a line as an edit `old_string`.
A whole-file read of a file with git conflict markers adds a header line
`# conflicts: N hunks, lines a-b, …` numbering the hunks for `edit_file`'s
conflict mode (or naming the line where the markers are malformed); a ranged or
truncated read leaves it out. The header's `lines=` counts the lines the read
returned, and says how many the file has when that is more: `lines=41 of 153`,
so a window is never mistaken for a short file.

**Search-within-file mode.** Pass `pattern` to search the file instead of
windowing: each matching line is returned with its 1-based line number (and
optional context), so an over-cap file stays searchable in one tool. The whole
file is scanned line-by-line regardless of size; only the *output* is bounded.
**Search inputs:** `pattern` (literal text by default; a Go RE2 regex when
`use_regex`), `case_sensitive` (default smart-case — case-insensitive when the
pattern is all lowercase), `context_lines` (0–50, like `rg -C`; disjoint groups
get an `--` separator), `max_matches` (1–2000, default 200; output is truncated
and labelled beyond it). `pattern` may be combined with `start_line`/`end_line`
(or `offset`) to **restrict the search to that line window**, but not with
`limit` (rejected — use `max_matches`). When a `start_line`/`end_line` window is
set, `context_lines` is clipped to that window too — context never spills
match lines from outside the restricted range. A summary line (`# plumb-search:
N matches for …`) precedes the results; a no-match search returns an explicit
message, not an error; an invalid regex returns a clean error. Mirrors
`search_in_files`' literal/smart-case conventions.

### `read_symbol`
Read the source body of a named symbol in one call (LSP `documentSymbol` +
file read). **Inputs:** `name` (required — plain or dotted
`ReceiverType.MethodName`) and the file as `path` (absolute path, `file://` URI or
workspace-relative; `uri` is accepted as an alias when `path` is omitted). Falls
back to a tree-sitter parse when the language server is cold or absent. Returns
all matches when ambiguous. Body lines
carry the same display-only line-number gutter as `read_file`.

### `read_multiple_files`
Read up to 20 files in parallel; per-file errors reported inline. Reads are
recorded per file exactly like `read_file`, so a batch-read file is editable
under `[edits] strict` mode with no re-read. **Inputs:** `paths` (array, 1–20,
required), plus the same slicing/search parameters as `read_file` — applied
**uniformly to every path** in the call, with no per-path override:
`start_line`, `end_line` (1-based, inclusive; window every file the same way),
`pattern` (search every file instead of windowing it — literal by default, a
Go RE2 regex when `use_regex`), `use_regex`, `context_lines` (0–50, like
`rg -C`), `max_matches` (1–2000, default 200). A windowed batch read still
records each file's FULL mtime/sha in the read tracker (identical to
`read_file`'s own ranged-read behaviour — strict mode tracks the whole file,
not a range) and its per-file header still carries `baseline` (the whole-file
byte size), so a `lines=2` slice is distinguishable from a 2,000-line file; its
`lines=` field also names the file's length (`lines=2 of 2000`).
The 20-path cap is unchanged by slicing. When every successfully-read file
agrees on one indent convention (3 or more files), it is stated once in a
`# plumb-read-batch indent=…` preamble instead of being repeated per file.

### `find_files`
Glob/regex file or directory finder, and plumb's directory lister. **Inputs:**
`pattern` (optional — omit to match everything), `path`, `type` (`file` | `dir`
| `any`, default `file`), `extension`, `exclude` (array of globs to exclude; matching directories are pruned, matching files skipped), `max_depth` (`1` lists one level, like
`ls`), `max_results` (default 500), `include_hidden`, `include_details`,
`sort_by` (`name` | `size` | `modified`, default `name`), `use_regex`. Honours
`.gitignore`. A `size` or `modified` ranking walks up to 5,000 matches before it
sorts, so the order is true of the whole tree up to there; past it the notice says
the ranking covers only the first 5,000 matches the walk found, and the way on is
a narrower `pattern` or `path`, since a larger `max_results` cannot help. A ranking
that `max_results` trimmed under that bound says it ranked every match and kept
the first `max_results`, because the walk did not stop; one whose walk ended on its
deadline says it timed out and how many matches it reached, again pointing at a
narrower `pattern` or `path`. Glob patterns support brace alternation (`*.{ts,tsx}`), including
nested and repeated groups; an expansion past 256 alternatives or 10 levels of
nesting is refused rather than truncated. `include_details` renders each entry
with a `[FILE]`/`[DIR]`/`[LINK]` marker, its size and modified time (symlinks
as `name -> target`) instead of a bare path list.

`list_files` and `list_directory` were merged into this tool: the old names
still work as unadvertised aliases (`list_files`' `root` is mapped to `path`
and its depth default of 8 is pinned; `list_directory` is served as
`max_depth:1, type:"any", include_details:true`), each with a notice naming
`find_files`. Both now inherit `find_files`' `.gitignore` confinement in place
of `list_files`' hardcoded exclude list.

### `search_in_files`
ripgrep-style content search; smart-case; honours `.gitignore`. **Inputs:**
`pattern` (required — **literal text by default**, a Go RE2 regex only when
`use_regex` is true), `use_regex`, `path`, `glob` (supports brace alternation,
e.g. `**/*.{go,md}`), `exclude` (array of globs), `case_sensitive`,
`context_lines` (0–50), `max_results` (default 200), `include_hidden`,
`max_file_bytes`, `include_enclosing_symbol` (bool — annotates each hit with the
deepest enclosing LSP symbol; requires LSP). Total output is capped at 200 KiB;
truncation is labelled.

A matched line longer than 400 bytes (a minified bundle, a lockfile, generated
JSON) is clipped around the match, never from its start, with `…` marking each
cut side, so one line cannot spend the whole output cap; a final note counts the
lines clipped and points at `read_file` with `start_line`/`end_line` for a line
whole. Context lines are clipped the same way, and a clipped line never splits a
character.

A `use_regex: true` pattern that does not compile is refused with the position and
reason from Go's RE2 parser, and, for the syntax PCRE has and RE2 does not
(`\|`, `\<`/`\>`, lookahead and lookbehind, back-references), a line saying so
and what to write instead. When a literal search that found nothing was retried as
a regex and that found nothing too, the result says both readings were tried.

A literal-mode search whose pattern contains regex syntax appends a one-line
note saying so, since the alternative reading of a clean "No matches" is "these
don't exist". Unambiguous syntax (a single `|` — `||` is excluded, since
boolean-or is ubiquitous — `.*`, `.+`, a leading `^`, and regex escapes such as
`\.`/`\d`/`\w`/`\s`) is flagged whether or not the search matched; shapes that
are also ordinary code (`[...]`, `(...)`, `{n,m}`, a trailing `$`) are flagged
only when nothing matched. `find_replace` and `read_file`'s pattern mode carry
the same note.

When `use_regex` is omitted, a literal search finds nothing, and its pattern
carries the unambiguous syntax above (or an escaped metacharacter such as `\(`)
and compiles as RE2, the search is retried once as a regex and the result leads
with a one-line `Note: no literal match; matched as a regex instead` label.
Shapes that are also ordinary code (`[...]`, `(...)`, `{n,m}`, a trailing `$`)
never trigger the retry, since reading `args[0]` as a character class would
answer with `args0`; they keep the plain "No matches" answer and its hint. An
explicit `use_regex: false` is never retried, and nor is a pattern that matched
as text, an invalid regex, a regex that matches nothing either, or one that
would match the empty string (`a|`). `read_file`'s pattern mode does the same,
with the label as a `# plumb-note:` header line.

### `file_status`
Lightweight, read-only "did this file change under me?" probe — no content
read. **Inputs:** `paths` (array, 1–50, required). Per path reports `git_dirty`
(uncommitted vs git HEAD/index — untracked counts as dirty; `unknown` when the
file is in a git work tree that git could not be asked about),
`changed_since_plumb_wrote` (on-disk mtime advanced since plumb last wrote it
this session), `last_writer` (`plumb` | `external` | `unknown`), `mtime`, and
`size`. Missing files are reported, not an error. Does **not** satisfy strict
mode's read-before-edit requirement — it is a status probe, not a read.

---

## Filesystem writes

All hold per-path locks, write atomically (`tmpdir` → rename), notify the LSP,
invalidate the symbol cache, consume one rate-limit slot, and, except
`undo_edit` (which takes `force`), accept `dirty_ok` (default false).

**No file tool writes inside a git administrative directory.** `write_file`,
`edit_file`, `find_replace`, `transaction_apply`, `rename_file`, `copy_file`,
`delete_file`, `undo_edit` and the symbol-edit tools refuse any path with a
`.git` component: the repository's `.git` directory, `.git/modules/*`, a linked
worktree's metadata, and the `.git` pointer file of a worktree or submodule.
Matching follows git's own path checks (case-folded, HFS-ignorable code points
dropped, NTFS trailing dots and spaces, alternate-data-stream suffixes and the
`git~1` short name), and a symlink whose target lies inside `.git` counts. An
existing directory laid out as a git directory (a bare repository, a separated
gitdir) is refused whatever it is called, so a bare repository vendored as a test
fixture (`testdata/x.git`) is read-only to plumb. Only the part of a path below
the root that admits the write is examined, so a worktree parked under `.git/`
stays writable when it is pinned as its own root. `find_replace` over a
directory skips such directories and checks every file it writes. Reading git
metadata is unaffected. The refusal is classified `git_policy` and names the
`git` tool as the way to change repository state; the
[threat model](threat-model.md#a3--prompt-injection-steering-the-agent) says why.

### `write_file`
Create or overwrite a file atomically; post-write diagnostics appended.
`expected_mtime` / `expected_sha` (from a prior `read_file` header) reject the
write if the file changed since you read it — the same optimistic-concurrency
guard `edit_file` has, so a whole-file overwrite never silently clobbers a
concurrent change. Even without those, a write is **refused** when this session
read the file and it then changed on disk (a peer or human edited under you);
pass `overwrite_changed: true` to override. A never-read / new file is never
flagged.
**Inputs:** `file_path`, `content` (required), `expected_mtime` / `expected_sha`
(optional concurrency check), `overwrite_changed`, `create_dirs` (bool, default
true — create missing parent directories), `dirty_ok`, `await_diagnostics`,
`fail_on_new_errors` (see [Conventions](#conventions)).

### `edit_file`
Targeted `str_replace` with a uniqueness lock and CRLF tolerance. When this
session read the file and it then changed on disk (with no `expected_mtime`
passed), the response carries a `# plumb-warn` note — the edit still applies
(the `old_string` anchor protects the edited region) but surrounding context may
have moved, so re-read before further edits. **Inputs:**
`file_path` (required), `edits` (array of `{old_string, new_string}` — each `old_string` must
appear exactly once), `expected_mtime` / `expected_sha` (optional concurrency
check), `reconcile` (bool — apply despite a stale `expected_mtime`/`expected_sha`,
relying on the exactly-once match alone, e.g. after a formatter touched the
file), `apply_partial` (bool — apply each edit independently and report each
one's result instead of rolling the batch back; not with strict mode, and unsafe
when agents share the file), `dirty_ok`, `await_diagnostics`,
`fail_on_new_errors` (see [Conventions](#conventions)). A response diff over its
size cap ends with a line saying whether the last hunk shown is cut short and how
many hunks are not shown, and where the full diff is (`write_history`, `mode=show`).
`dirty_ok` and the other
flags that lift a guard (`confirm`, `force`, `reconcile`, `overwrite_changed`,
`allow_dir`) belong to the whole call, beside `edits`: inside an `edits` entry
they are refused with a message saying where to put them, never honoured and never
silently dropped. A tool that declares no such flag is told it takes none, rather
than sent to add one.
Replacing an entire declaration? Prefer `replace_symbol_body` (see *LSP
semantic edits* above) — addressed by `name_path`, no coordinates needed.

**Line-range edits.** An `edits` entry with `start_line` (and optionally
`end_line`, default `start_line`; `-1` runs to the last line) replaces whole
lines instead of matching `old_string`; `start_line: -1` appends, and
`end_line: start_line - 1` inserts before `start_line` without replacing
anything (from line 2 on, with a non-empty `new_string`; a gap wider than one
line is still refused). `new_string`
is treated as whole lines: when it is non-empty and has no trailing newline, the
line ending of the replaced text is added, so the edit never joins the next
line. A range running to the end of a file with no final newline (or an append
to such a file) keeps the file without one. An empty `new_string` deletes the
range. Several range edits in one call apply in order, each to the content the
previous one produced.

**Conflict hunks.** An `edits` entry with `take` and/or `conflict` resolves a
conflict hunk git left in the file instead of matching text. `{take}` keeps one
side in every hunk; `{conflict: n, take}` resolves hunk `n` (1-based, in file
order, as `read_file`'s `# conflicts:` line numbers them); `{conflict: n,
new_string}` replaces hunk `n` with your own text. `take` is `ours` (the
`<<<<<<<` side), `theirs` (the `>>>>>>>` side), `ours_theirs` or `theirs_ours`;
a diff3/zdiff3 base section is dropped. Every number in a batch refers to the
file as read, and hunks are replaced bottom-up, so one call can resolve
several. The sides keep the file's own bytes (CRLF included); `new_string`
takes the file's line endings and, like a range edit, gains a final one, and a
hunk that ended the file without a newline still does. A batch is all conflict
edits or none, is never `apply_partial`, and refuses markers that nest, never
close, or stray outside a hunk, naming the line (a lone `=======` outside a
hunk is text: it is a Markdown heading underline). Only git's default
7-character markers count; a longer run is text. A path git lists as
unmerged is exempt from the `dirty_ok` guard for a conflict batch; text edits
to it are not. The reply names each hunk's kept side with its label, adds,
while a rebase is in progress, that `ours` is the upstream and `theirs` the
commit being replayed, and lists the hunks left with their numbers and line
ranges as they now are; nothing is staged. `new_string` is required in every
other `edits` entry; `"new_string": null` counts as missing.

**Anchor-bounded mode (alternative to `edits`).** Instead of an exact
`old_string`, supply `start_anchor` + `end_anchor` (two unique substrings) and a
`new_string` that replaces the span they bound. The two request shapes are
mutually exclusive — provide *either* `edits` *or* the anchor trio, never both.
Each anchor must match **exactly once** (ambiguous/absent → the same clear error
as `old_string`), `end_anchor` must occur after `start_anchor`, and the matcher
mirrors `str_replace`: CRLF-tolerant and forgiving of a pasted display-only
read_file gutter (`<n>\t`). `include_anchors=false` (default) replaces only the
text *between* the anchors, leaving them in place as stable boundaries;
`include_anchors=true` replaces the whole inclusive span (anchors included). An
empty `new_string` deletes the span. Everything downstream — the per-path lock,
`expected_mtime`/`expected_sha` guards, LSP notify, cache invalidation, diff
output, and write-rate budget — is the same write path as `edits`. Ideal for
rewriting a block whose interior changes but whose boundary lines are stable.
**Anchor inputs:** `start_anchor`, `end_anchor`, `new_string`,
`include_anchors` (bool, default false).

### `delete_file`
Delete files and empty directories (refuses directories unless `allow_dir`, and
even then only when empty — there is no recursive delete). The response reports
the line and byte count removed (bytes only for a binary or oversized file), then
the diff of what was deleted — every line removed — for up to 20 paths in a batch
(`… (+N more file(s))` beyond that), gated by `[edits].show_write_diff`. A path
matching `[history] sensitive_globs` reports `… (diff withheld: sensitive path)`
instead of its content, and one too large to read reports the withholding rather
than a diff against nothing.
**Inputs:** `file_path` **or** `paths` (array, max 100 — not both), `dirty_ok`,
`allow_dir`.

`paths` batches round-trips, not semantics: every path obeys the same per-path
rules. All paths are validated — boundary, existence, `allow_dir`, dirty —
**before any is removed**, so a batch that will be refused is refused whole.
Removal order is files first, then directories deepest-first, so listing a tree's
files together with its directories works in one call. Each path consumes a
rate-limit token. To clear a tree: `find_files` its contents, then one
`delete_file` batch with `allow_dir: true`.

### `rename_file`
**Primary move tool.** Atomic move/rename. **Inputs:** `from`, `to` (required),
`overwrite` (bool — required to clobber an existing target), `dirty_ok`.

A rename does not change content, so its response carries no diff — with one
exception that matters: when the move **destroys an existing destination**, that
destination's content is rendered as removed lines, because nothing else in the
transcript shows it. Gated by `[edits].show_write_diff`.

### `copy_file`
Duplicate a file, preserving permissions; cross-device safe. The response shows
the diff of what landed at the destination (every line added when the path was
free; a real before/after diff when it replaced an existing file, which is the
part nothing else in the transcript shows). Gated by
`[edits].show_write_diff`. **Inputs:** `from`, `to` (required), `overwrite`,
`dirty_ok`.

### `transaction_apply`
Multi-file edits with verified rollback (up to 50 ops). Validates everything
and saves recovery snapshots before writing under per-path locks. A failed
write or diagnostic gate restores files that still match the version published
by this transaction and reports files left untouched or unrecovered. The
journal records the staged version before the file is published. Recovery
checks the contents, modification time and file identity before restoring,
so a later atomic save with identical contents is preserved. The response
lists per-file unified diffs when `[edits].show_write_diff` is enabled.

The workspace needs a `.plumb` directory (`plumb init`). Each preimage must
fit the 10 MiB journal limit. Pass `allow_nondurable: true` to opt out of
crash recovery explicitly. In-process rollback still checks for intervening
changes. **Inputs:** `operations` (array of `{file_path, edits,
expected_mtime?, expected_sha?}`), `dirty_ok`, `allow_nondurable`,
`await_diagnostics`, `fail_on_new_errors`.

### `change_set`
A private draft of a change to several files. While your set is open, `edit_file`,
`write_file` and `transaction_apply` **stage** their result instead of writing it, so
no peer agent, editor or build sees a half-finished refactor. `commit` lands every file
at once, or none. For Go workspaces with a `.plumb` directory; other files can be in the
set, but only Go is checked.

| `action` | What it does |
|---|---|
| `begin` | Opens your set. One per agent and workspace; a second `begin` reports the first. |
| `status` (default) | Lists the staged files, says for each that changed on disk since what `commit` will do about it, and names the files peers are drafting. `path` shows one file's diff. |
| `check` | Brings the drafts up to date with the disk (below), then compiles the tree with them laid over it: the changed packages with their tests, and every package of the module that imports them. Runs no test. |
| `commit` | Does the same again, then writes all files as one crash-safe transaction. |
| `discard` | Drops the set, or with `path` one file of it, whose diff it prints. |
| `override` | Lifts, for you, the hold on `path` that refused your write. Needs no set of your own. |

- **While a set is open.** `read_file` and `read_multiple_files` answer with your draft
  and say so. Tools that read the disk (`run_task`, `git`, `diagnostics`, searches, …)
  start with a line saying your drafts are not in the result. Other tools that change
  files (`delete_file`, `rename_symbol`, `find_replace`, …) are refused, and so are the
  `git` subcommands that rewrite working files.
- **When a staged file changes on disk meanwhile.** `check` and `commit` rebuild your
  draft on the file as it is now, so both changes are kept, and compile the result. The
  answer names the file and the functions that changed on disk. You have not seen those
  lines yet: read the file again before you edit it further.
- **What refuses a commit.** An error the tree does not already have, wherever it is; a
  check that could not be made (`verdict UNKNOWN`, with the reason); or a **conflict**. Two
  changes conflict when they change the same or neighbouring lines, when they change the
  same function or type on different lines (which could compile and still be wrong), or
  when the file was deleted, or created by both. A Go file plumb has no symbols for
  always conflicts. Documents and data (Markdown, JSON, YAML, TOML, XML, HTML), and other
  files plumb has no symbols for, are compared by line only: two rows added in different
  places under one heading are both kept. A key you both added in different places is then
  in the file twice. While one file conflicts, no draft is rebuilt and nothing is written.
  `force: true` skips the check, never the conflict. For a conflict, `discard` that
  `path`, read the file and re-apply.
- **Where drafts live.** In plumb's state directory, outside the workspace, so they
  survive a daemon restart. A set untouched for 14 days is removed. A set belongs to the
  agent that opened it; no other agent can read or commit it through plumb.
- **Holds.** With [`[collab] hold_minutes`](configuration.md) set, a peer's write to a
  function your set changes is refused (`held_by_peer`) and says who holds it and until
  when; you get one message saying who waits, and they get one when you commit or
  discard. The other functions of the file stay free, and imports are never held. In a
  file plumb cannot parse, the changed lines are held instead. The hold ends when the set
  has been idle for `hold_minutes` or you disconnect. After an `override`, whichever
  change lands second has to be re-applied. Writes made outside plumb are not held.

**Inputs:** `action`, `path`, `timeout_seconds` (default 300), `force`.

### `undo_edit`
Revert plumb's most recent write to a file — the safe alternative to a whole-file
`git checkout`/`git restore`, which discards every uncommitted change in the file.
Restores only what the last `edit_file`/`write_file` changed (deleting the file if
that write created it), and **refuses by default** when the file has changed since
plumb wrote it (an external or peer edit), so it never silently clobbers someone
else's work. Single-level per file (a fresh write re-arms it); undo history is
per session and cleared on a workspace switch. Pre-write content over 1 MiB is
not snapshotted, so undo is unavailable for very large files. Both branches — the
restore and the removal of a file the write created — return a diff of what the
undo changed, gated by `[edits].show_write_diff`. **Inputs:**
`file_path`, `force` (override the changed-since-write guard).

---

## Memory

Per-workspace markdown notes at `<workspace>/.plumb/memories/`, also exposed as
MCP resources. Names are constrained to `[A-Za-z0-9_-]+`. Markdown files are the
source of truth; `<workspace>/.plumb/memory.db` is only a rebuildable search index.

Agents should call `write_memory` for durable project knowledge: conventions,
architecture decisions, gotchas, validation commands, or resolved bugs. Pass
workspace-relative `paths` globs when the note applies to specific files; those
frontmatter globs drive `relevant_memories` and automatic path hints. The
`plumb-memory` skill walks the whole lane — search before re-deriving, the
search modes and when each is wrong, what belongs in a memory, and deleting one
that has gone false.

| Tool | Purpose | Inputs |
|---|---|---|
| `list_memories` | List all memory names + descriptions. | `workspace` (optional) |
| `read_memory` | Read one memory. | `name` (required), `workspace` |
| `write_memory` | Create or overwrite a memory. | `name`, `content` (required), `description`, `paths` (globs), `workspace` |
| `delete_memory` | Remove a memory. | `name` (required), `workspace` |
| `search_memories` | Ranked FTS search with grep fallback across memory bodies. | `pattern` (required), `mode` (`auto` default \| `fts` \| `grep`), `use_regex`, `case_sensitive`, `workspace` |
| `relevant_memories` | Memories whose `paths:` frontmatter matches a file path. | `path` (required), `workspace` |

`workspace` is an absolute path and defaults to the connection's resolved
workspace. `search_memories` is smart-case; `auto` ranks full-text hits first (user-written
memories above generated ones, labelled `source=memory-fts`) when the index is fresh,
and otherwise, or on no hit, falls back to a grep that names the memory and line.
Full-text matching is whole-token and grep is substring, so `use_regex` or
`case_sensitive` force grep. To search code, docs and memories together, use
`workspace_search`.

When `[memory] generated_summaries = true`, plumb also writes conservative,
redacted generated memories for idle sessions that touched workspace files. These
are named `episodic-*`, carry generated provenance, and are pruned by
`[memory] generated_memory_keep` (default 50; 0 disables pruning). They summarise
activity only; they do not infer architectural lessons. Each conversation on a
connection several agents share gets a memory of its own, written when it has made
a call since its last summary: its file is named for the conversation
(`episodic-<time>-<connection>-<agent id>`, or
`…-unattributed-<connection>` for calls nobody can claim), opens with that
conversation's session name, and holds only its calls and its subagents'; the
connection's own conversation keeps the plain
`episodic-<time>-<connection>` name. The oldest are pruned once per idle spell.

### Resources and prompts

Beyond tools, plumb answers `resources/list`, `resources/read`, `prompts/list` and
`prompts/get`. Resources are every memory as `plumb-memory://<name>` plus the
workspace orientation text as `plumb://workspace/context` (the `.plumb/context.md`
the workspace loads on every session). Four built-in prompts give clients that
surface MCP prompts as slash commands a one-step entry. Each expands into a user
message that tells the model which plumb tools to call: `orient` (call
`session_start`, then summarise the project), `whats-broken` (list current LSP
errors and warnings, then triage them), `recent-changes` (summarise recent commits
and flag new diagnostics) and `selftest` (exercise every plumb tool against a
disposable sandbox and report PASS, FAIL or SKIP).

---

## Topology

A persistent SQLite/FTS5 semantic index at `<workspace>/.plumb/topology.db`.
On by default (`[topology] enabled = false` opts out); all tools degrade
gracefully when it's off. See the [Topology guide](topology.md).

### `topology_status`
Index health: file count, entity count, DB size, indexed languages, last sync,
last error, and a `FAILING` flag while the last indexing cycle has errored
(the indexer retries with backoff; meanwhile `topology_search`, `topology_explore`,
`topology_impact`, `topology_affected`, `topology_routes` and `structural_query`
lead every answer with a `⚠ STALE INDEX` notice, and with `⚠ INCOMPLETE INDEX`
while the first full pass is still running). **Inputs:** `workspace` (optional;
the report is always of your own session's index and is labelled with that
index's real root, so naming another workspace adds a note saying so and never
relabels the figures).

An agent pinned away from the connection's root is not left without an index:
the first topology call opens one for that root, on demand, under that project's
`[topology]` settings. A caller's on-demand open is refused once four indexes are
already open (a shared serve can carry agents on several projects; attach and
re-pin are not affected, so this caps the on-demand opens, not the pool). At the
limit a call answers with no index, naming the possible causes — the project's
`[topology] enabled = false`, the limit, or an index that could not be opened —
rather than closing one another agent is using. The idle drain closes the ones no
connection holds to free the slots again.

### `topology_search`
FTS5 ranked symbol/file search. **Inputs:** `query` (required), `kinds`
(filter), `language` (filter), `limit` (default 20), `include_snippets`
(default true), `rerank` (optional). When `[semantics]` is enabled (opt-in; an
embedding API or a self-run OpenAI-compatible endpoint), results are re-ranked
by semantic similarity to the query — the output is annotated
`mode=fts+semantic`. FTS5 stays the authoritative spine: re-rank only re-orders
its candidates and falls back to plain FTS5 (`mode=ranked`) on any error. Pass
`rerank:false` to force the plain ranking, `rerank:true` to force re-rank when
configured.

### `workspace_search`
Ranked discovery **broker** across the workspace's indexed corpora: **code**
and **docs** (Markdown/HTML sections) via the topology FTS5 index, and
**memory** via the memory FTS5 index. Results are ranked within each corpus and
interleaved round-robin by per-corpus rank (raw FTS5 scores are not comparable
across indexes); every hit is labelled `corpus`, `source`, `field`, `score`,
and `why`, and the header reports per-corpus index freshness
(`fresh|stale|building|missing|skipped`) plus `exact_match=false` — this is
discovery, never proof of absence. A stale memory index still serves (honestly
labelled) and kicks an async reindex. Decision rule: use `workspace_search`
for conceptual questions ("where is daemon locking handled?"); use
`search_in_files` for exact literal/regex matches over current file contents.
Ladder: `workspace_search` → topology/LSP → `search_in_files` → bounded
`read_file` — the `plumb-explore` skill teaches the same ladder, with the
signal for leaving each rung. The ladder is for a concept whose code you do not
yet know; when you already know the files or symbols a task is about, skip it and
start with [`context_for_task`](#context_for_task). **Inputs:** `query` (required), `corpora`
(optional subset of `code`/`docs`/`memory`; default all), `limit` (default 20,
max 100).

### `topology_explore`
BFS neighbourhood around a named symbol. **Inputs:** `name` (required), `depth`
(default 2, max 4), `max_nodes` (default 50, max 200), `max_bytes` (default
30000, max 100000), `include_source` (`none` = name only | `signatures`
(default) | `docstrings` = signature plus docstring; `snippets`/`full` accepted as
aliases; complete function bodies belong to `read_symbol`), `edge_kinds`, `path`, `kind`.
Exploring a type/class node also lists its member methods (`members (N)`).
N counts every member found; members cut by `max_bytes` are reported as
`… K more member(s) omitted`, and a type with more than 50 members reads
`members (50+)` with a pointer to `workspace_symbols` (a Go type's methods can
span files, so one file's outline is not the whole set).
Budgeting is on **symbol boundaries**: each whole symbol is costed against
`max_bytes` for the chosen source mode and added only if it fits in full, so a
truncated result is always a set of whole, coherent symbols — never a fragment
of a function. `none` omits the signature bytes, so more neighbours fit under
the same budget.

### `topology_impact`
Bidirectional blast-radius: what a symbol depends on and what depends on it.
**Inputs:** `name` (required unless `mode="reachability"`), `depth` (default 3, max 4),
`max_nodes` (default 100, max 200), `max_bytes` (default 30000), `edge_kinds` (default
`["imports","calls"]`).

`mode: "reachability"` selects full closure from entry points. `granularity` defaults
to `package` (directory import edges) and accepts `function` (Go callable call edges).
Package mode asks what a `package main` directory or `topology_routes` candidate pulls in;
function mode asks what exact callable roots pull in. See
[Topology → Package-level reachability](topology.md#package-level-reachability) for
scoping, root rules, shape details, and correctness limits. **Inputs (reachability mode;
`roots`/`path_to`/`layers` are rejected outside this mode, not silently ignored):**
`granularity` (`package` default | `function`), `roots` (package directories or
`file.go#Symbol`, plus `"main"`; defaults to package-main and route candidates), `path_to`
(a directory in package mode or `file.go#Symbol` in function mode — one root→target
chain), and `layers` (boolean — SCC condensation instead of the summary). Package
responses open with `package-level (import edges, production imports only — Go _test.go
importers excluded)`; function responses open with `function-level (static call edges,
Go only; production callers; lower bound)`. Both are capped at 4,800 bytes. Package
mode is Go-only because it needs the Go package/import shape; function mode is admitted
only for the Go call graph and refuses clearly when that admission is unavailable.

### `topology_affected`
Given changed files/symbols, return likely affected files and tests. **Inputs:**
`files` (array), `symbols` (array), `max_results` (default 50), `detail` (`detailed`
default, includes individual test names for changed packages | `compact` package-only
summary with test counts, reasons, and `run_task` targets).

`max_results` caps **packages**, not test rows, and the changed package always
sorts first, so a cap never drops the package the edit landed in. A list cut at
the cap says so in a leading `⚠ TRUNCATED` banner naming `max_results` as the way
to the rest. A separate cut applies to dependent discovery, whose traversal has
its own node budget: packages reached only through the dropped part of the graph
are not listed, the banner and a trailing note say so, and raising `max_results`
does not recover them; narrow the change set instead. On an index still on its
first build the answer leads with `⚠ INCOMPLETE INDEX`, so an empty result is
not read as "nothing affected".

A changed file inside a linked git worktree, which the index leaves out, is
answered from the same file in its main checkout; a leading note says so and gives
the `run_task` `path` that runs the targets in the worktree. When the main checkout
is not above the worktree in the workspace, the note says `NOT INDEXED` instead.
A Go importer with no `go.mod` in or above its directory cannot be run by
`go test`, so it is left out and counted, unless the change is in no module either.

### `topology_routes`
Recovers entry points from registration sites in the topology index: route →
handler for Go `net/http`, gorilla/mux, chi, gin and echo and for Python
Flask/FastAPI decorators, plus the Cobra command tree (`Use` → `Run`/`RunE`,
linked through `AddCommand`). A site counts only when its file imports the
framework. Handlers are labelled `resolved` / `same-package` / `decorated` /
`name-match` / `ambiguous` / `external` / `unresolved` — not type-checked; router
group/mount prefixes are not composed. Swift, and frameworks with no recovered
site, fall back to name/signature candidates labelled `name-match`. See
[Route recovery](topology.md#route-recovery). **Inputs:** `framework` (optional:
`net/http` | `mux` | `chi` | `gin` | `echo` | `cobra` | `flask` | `fastapi` |
`vapor` | `argument-parser`), `path_prefix` (optional: a route prefix or a Cobra
command path), `limit` (per list, default 50).

### `structural_query`
Find symbols by **shape**, not name — a curated set of named structural checks
over the topology index, complementing `topology_search` (by name) and
`search_in_files` (by text). No raw tree-sitter S-expression queries are exposed
(an LLM cannot reliably name per-grammar node types); the surface is a small
vetted set. **Inputs:** `query` (required, one of `undocumented-exports` |
`long-functions` | `unused-context`), `language` (optional filter), `min_lines`
(long-functions threshold, default 80), `limit` (default 50). The checks:
- `undocumented-exports` — exported functions/methods/types/constants with no
  doc comment (index-only; "exported" = leading-uppercase, or non-`_`-prefixed
  for Python).
- `long-functions` — functions/methods spanning ≥ `min_lines` lines, longest
  first — decomposition candidates (index-only).
- `unused-context` — Go functions taking a `context.Context` parameter whose
  body never references it (reads the body under the pinned workspace; skips
  grouped/anonymous params rather than false-flag).
Results are `source=topology` (approximate). Returns a clear message when the
index is disabled or empty.

### `context_for_task`
Read-only context pack for a task, grown from **seeds**: the one-call start for
a task. It is pinned and in the lean profile. Pass the files and symbols you
know, or only `task` prose (see *Seeds from task prose* below); with explicit
seeds, `task` only re-ranks. A request with neither is refused. It runs no LLM, no
network call and no mutation, and never attaches or moves the connection's
workspace pin: relative paths resolve against the calling agent's pinned
workspace, and an unpinned call is refused with a `session_start` handoff. Each
agent is answered from the topology index and the memories of the root it is
pinned to, never from another agent's.

**Inputs:** `files` (files only; a directory is scope, not a seed, and is
refused), `symbols` (code selectors: `path#Recv.Method` or a bare selector;
`path#Selector` after a document path such as a `.md` file is refused, because
documents come through `corpora`), `intent` (`understand` (default) | `change`),
`task`, `within` (paths or globs that narrow the pack and never widen it: a
literal selects itself and everything beneath it, a glob with `/` is anchored at
the root, a glob without `/` matches one path segment anywhere, a leading `**/`
matches from any depth; an entry outside the workspace is refused), `corpora`
(subset of `code` | `docs` | `memory`; default all permitted), `max_bytes`
(default 12000, cap 32000; a larger value is clamped and the header says so; a
value below 1536 is refused) and `have` (`[{symbol, content_sha256}]`, bodies you
still hold; see *Acknowledgements* below).

**Seeds from task prose.** A request with no `files` or `symbols` proposes seeds
from `task` (then at most 4000 bytes; beside explicit seeds, prose only re-ranks
and is not limited). Code the text names outright is resolved first: a
backticked selector such as `` `Cart.Total` `` and a path to an existing file
(`api/checkout.go`, with or without backticks). A lexical search of the index then
fills the slots left, up to 3 resolved seeds in all, with functions, methods,
types and classes whose **names** carry the task's words (stop words dropped,
identifiers split at case boundaries, plurals and inflections folded); a word
that only a path or docstring carries never seeds, and a declaration in a test
file ranks below production code unless the task is about tests. Discovery never
proposes a seed in a sensitive file (name it in `files` or `symbols` to ask for
it). Each proposed seed says how it was found (`named in the task`, or
`found by search on:` the words it matched), the seeds heading says they were
proposed, and up to 5 next-best matches are listed as candidates, never seeds.
`within` and `corpora` narrow the search as they narrow the walk. A proposal that
would refuse an explicit seed is reported as unresolved, with the reason, rather
than failing the call; a cancelled call is still an error. When nothing is
seeded, the pack names the reason: no searchable words, no proposal that
resolved, matches left outside `within`/`corpora` or in sensitive files, or no
name that carries the words. A path-shaped token that is no file here is listed.

**Limits.** Up to 8 seeds (further ones are reported unresolved); a walk of two
hops and 60 nodes under a 2 s deadline, with the scope filter (`within`,
`corpora`, the root, `.plumb/`) applied at every hop; complete bodies for the seeds
and for the 8 best-ranked related declarations, as the budget allows; source reads
of at most 4 × `max_bytes` bytes in all, shared by the bodies, the memories and the
documents (the sibling files read for same-package callers, at most 4 MiB, are
parsed and not delivered); at most 3 memories (out of at most 200 memory files scanned) and 4
document sections, each quoted at most 200 bytes; up to 16 acknowledgements; and
the language-server step below. Every cut is stated in the pack, with its count.

`max_bytes` bounds the **whole** served response: the pack is rendered into
`max_bytes` minus a 1024-byte reserve for the text the connection layer appends
(mailbox preview, policy notes), and that appended text is itself held to the
reserve (a long message preview is shortened, or becomes a one-line pointer at
`check_messages`). When the pack does not fit, the least important lines are
dropped first, a line is never cut in half, and a final line reports the exact
count omitted by class.

**Output.** A header (tool, root, intent, budget), then **seeds**, each symbol
seed followed by its body; **related** declarations, ranked, the best few with
their body; **gap candidates**; **affected tests**; **constraints**; **gaps**;
and **next** calls. A selector that matches several declarations is *ambiguous*:
the candidates are listed (at most five, as `path#Selector` ready to paste back)
and none is chosen. A selector that matches nothing is reported as unresolved and
nothing is invented; candidates shown under it are labelled and are never seeds.
A file in a language the index has no extractor for is accepted as a seed and
labelled as a coverage gap: its symbols are unknown, not absent. When the byte
budget is tight, the gap candidates (unconfirmed names) are dropped before the
affected tests: the caller census line and the `gaps` section already say that
open calls exist, and what to run matters more than the names. Their section
still prints ahead of the affected tests.

**Bodies and edit guards.** A body is the declaration's exact lines, sliced from
one snapshot of the file, with its `content_sha256` (the SHA-256 of exactly the
delivered text, without the line-number gutter). Once per file, a separate guard
line carries the file's mtime and SHA-256 in the shape `read_symbol` prints, so
`edit_file`'s `expected_mtime` and `expected_sha` can be copied; a content hash is
never an edit guard. The index's line span is used only when the index had parsed
the very bytes of the snapshot when the span was read; otherwise the declaration is
found again in the snapshot, and if it cannot be found exactly once the body is
withheld with the reason. A body is never split: it degrades to a status line with
the signature, then to a counted omission, and one larger than the whole budget
becomes a `read_symbol` handoff naming its size and hash. Only a body that was
actually delivered is recorded as a read, once per file and per agent, so it
satisfies strict mode's read-before-edit check and nothing else does. A body in a
file matching `[history] sensitive_globs` that the walk reached (rather than the
caller named) is reduced to its location and a label.

**Uses (Go, Python, TypeScript, JavaScript).** A body delivered whole, of a seed
or of a related declaration, is followed by a `uses, declared in this file:`
record. It lists the file-level constants and variables of the same file that the
body names, with their declaration lines from the same snapshot as the body, so no
second read is needed. In Python and TypeScript/JavaScript a binding inside a class
or enum (an attribute, a member) is not file-level and is not listed.
- **Long values.** A Go declaration's end is found with Go's own scanner; the other
  languages' extractors record the whole statement. Either way a value continued
  over several lines is shown whole, and one that runs past 12 lines is shown by
  its first line and a `read_symbol` handoff.
- **Names matched.** Names are matched as text, so one in a comment, a string or
  a struct-literal key is listed too. A name reached through a selector is not
  listed, nor is one the body declares itself (Go `:=` or `var`; Python an
  assignment or a `for` target; TypeScript and JavaScript `let`, `const` or
  `var`). A parameter of the same name is not detected.
- **Cap and budget.** At most 8 names are listed per body, and the rest are
  counted. The record ranks below every seed body and best-ranked related
  declaration, and shrinks to names and line numbers under a tight budget.
- **When there is no record.** None is shown when the body is cut to a status
  line, and a dropped record is counted as `uses` in the omission footer. A body
  in `have` gets no record.

**Evidence labels.** Every related declaration carries the class of the
relationship that reached it, and the pack never presents a weaker class as a
stronger one: `e4` a call the language server confirmed (call hierarchy); `e3` an
extractor edge (a containment, a same-file call, an import); `e2` a derived edge
from the call or import resolver, followed only around a subject whose language a
resolver serves (Go; Python, TypeScript and JavaScript through import-resolved
edges, see [Topology](topology.md#import-resolved-call-edges-python-typescript-javascript));
`e1` a heuristic edge (an intra-file call matched by name, with confidence 0.8) or a
same-package name match (below); `e0` a gap candidate. The Go
call graph is syntactic, so a method's callers are shown as the resolved callers
plus gap candidates (the declarations of files that import the method's package),
marked "not a resolved caller"; an empty, short or cut caller list is never
reported as "no callers", and a walk that was cut says so before it says anything
about the index.

**Caller completeness (Go).** The index keeps the call resolver's outcome for
every recorded call, so for each Go function or method seed, and each top
declaration of a file seed, the pack states its callers against the index rather
than the walk: `callers of X: complete (every recorded call of X resolves): N in
the index, M found by the walk` when no call of the name is left open, or `N in the
index, M found by the walk; K unresolved call(s) of X may also be it: a.go:12
(receiver), …` naming the open calls that could be this declaration (a receiver
whose type no declaration states, a bare name in the same package or in a file
that dot-imports one, a name the calling function also declares in some block, a
same-file call where the file declares the name twice, a call outside any
function), so the caller checks those sites rather than the whole tree. Calls
only: a function used as a value, or a method called through an interface, is
not a call of it, and the pack says so once. Checked against the Go type
checker's static callers on this repository and on golang.org/x/tools, no
"complete" claim missed a caller.

**Same-package callers.** The Go call resolver links bare same-package calls,
calls on a method's own receiver, calls on a typed parameter, and calls on a local
variable of evident type, so those callers arrive as resolved `e2` edges. A local
has an evident type when the function declares it once, as `x := T{}`, `x := &T{}`,
`new(T)`, `var x T`, `x := y.(T)` or from a function's declared result. A name
the function declares more than once (a loop variable re-declaring a parameter,
say) is resolved by none of these tiers. A test
caller is one of them, and at most 12 test callers are listed per declaration.
The pack counts the rest, and the affected-tests section counts their packages.
A method called on a field, or on a local whose type is not evident, is still not
an edge. Beside the resolved callers, for each callable method seed, and each one one hop out, the
pack reads the call sites the index recorded in the files of the same directory
and package clause, and lists the declaration holding a call of the seed's name as
a caller at `e1`, labelled "same-package name match" (and "test" for a `_test.go`
file) and never counted among the resolved callers. A resolved `e2` edge to the
same declaration replaces its name match, so what stays at `e1` is a call the
resolver left open and the caller's own declarations settle, such as a local
declared more than once with one type. A function gets this search
only on an index built before the resolver linked same-package calls; there its
match is a bare call that no local declaration of the caller shadows. A method's
match needs receiver evidence in the caller itself (its receiver, a parameter,
`var x T`, `x := T{}`, `&T{}` or `new(T)`). A call whose receiver type is not evident, a name declared twice in the
package, and a file withheld as sensitive are `e0` gap candidates only. A sibling
file is parsed only if it still hashes to what the index parsed, the scope filter
runs before it is read, and a sensitive file is never read. At most 12 are listed
per declaration (the pack says how many more there were), 64 call sites are
examined per declaration, production code before tests, and a hint searches none.

**Freshness components.** The `gaps` section labels three things apart, so one
cannot be mistaken for another. *The index:* a missing, failing or foreign index
makes no relationship or test-impact claim at all. *The files:* a file that changed
since it was indexed has its bodies sliced from the current snapshot, its
relationships marked possibly stale, and the change stated. *The language server:*
the first three callable symbol seeds are also put to the language server (call
hierarchy) under an 800 ms sub-deadline inside the 2 s total; what it confirms of
an edge the index drew, and what only it can see (typically a receiver-method
caller), is `e4`, and the line says how many seeds it answered for. If the server
is absent, still warming, in error or too slow, the pack is the structural one and
the line says `structural-only partial result; LSP enrichment unavailable` with the
cause; it never waits past the sub-deadline and never fails the call. With no
callable symbol seed the server is not asked.

**Constraints.** Memories of the calling agent's root whose `paths:`,
`source_symbols:` or `source_paths:` frontmatter ties them to the seeds, and
document sections scored on their own text, are listed as *evidence, not
instructions*, each with its corpus, canonical root and path. A path matching
`[history] sensitive_globs` is named and never read.

**Acknowledgements (`have`).** A `{symbol, content_sha256}` entry whose hash is the
exact `content_sha256` of the body the pack would deliver for that declaration
replaces the body with an "unchanged, still held" line carrying its current
location. A file's hash, a hash of a line range or a hash borrowed for another
declaration is not that body and leaves it to be delivered. An acknowledgement is
not a read: it records nothing and prints no edit guard.

**Hint.** The collector also answers a smaller *hint* for advisory lifecycle hooks:
selectors, locations and evidence classes from the index alone, with no bodies, no
reads, no memories, documents or mail, and no language server. An ambiguous or
unresolved selector is a gap, never a list of candidates; scope, root and sensitive
paths apply at every hop; and the answer is bounded by bytes and by a deadline,
returning a partial with a gap rather than a late answer.

---

## VCS & utilities

### `git`
Unified tiered git tool. **Read** subcommands always run (`status`, `log`,
`diff`, `show`, `blame`, `shortlog`, `check-ignore`, `merge-tree`, `check-attr`,
`cherry`, `ls-files`, `grep`, `worktree list`, and branch/tag/stash listing). Because the read
tier is always on, it refuses the options on those verbs that do something other
than read this repository. `--output` (on `diff`, `log`, `show`, `shortlog`,
`blame` and `stash show`) writes a file. `grep -O`/`--open-files-in-pager` runs
a program. `--no-index` (on `diff` and `grep`), `blame --contents`, `blame -S` or
`--ignore-revs-file`, `grep -f`, `ls-files -X`/`--exclude-from` and the diff
options' `-O<orderfile>` read files outside the repository. Beyond those, a
separate argument, a long option's `=value` or anything after `--` that names an
existing path outside the repository is refused — even a search pattern such as
`/usr`. **Write**
needs `[git] allow_writes` (`add` via `files`, `commit` via `message`, `switch`,
`mv`, `merge`, `worktree add/remove/lock/unlock`, branch/tag create, stash push/pop, the everyday `rebase` below).
**Destructive** (`reset`, `clean`, `checkout`, `restore`, every other
`rebase`, `revert`, `cherry-pick`, `worktree move/prune/repair`, …) needs
`allow_destructive` + `confirm:true`.
**Network** (`push`, `fetch`, `pull`) needs `allow_push` + `confirm:true`.
Force-push to a protected branch (a refspec is compared without regard to
case, since the remote may not tell `Main` from `main`) and ad-hoc URL pushes are
always refused. See
[Configuration → `[git]`](configuration.md#git--tiered-git-tool-gating). The
`plumb-git` skill covers the tiers from the caller's side, including the
narrower plumb tool to prefer over a destructive git command (`undo_edit`,
`file_status`, `minimal_diff_review`).

**Ambiguous subcommands are classified by their arguments**, biased towards the
safer-to-deny higher tier, and read the way git's own parser reads them:
abbreviated long options (`--disc` is `--discard-changes`), bundled short flags
(`-dr`) and option values (`tag -m -d` is a message) all count as git counts
them.

- `checkout -b` (branch creation) is **write**; any other `checkout` is
  **destructive** (it can discard the working tree or detach HEAD), including
  `-b` with `-f`. `-B <name>` is **write** when `<name>` is a new branch and
  **destructive** when it resets an existing one (a new branch means a plain
  name given once; see the last bullet below). Prefer `switch` for safe branch
  changes.
- `switch` is **write**, but `switch -f`/`--force`/`--discard-changes` is
  **destructive**, and so is `-C`/`--force-create` on a branch that already
  exists (on a new one it is a write).
- `restore --staged` (index only) is **write**; `restore --worktree` (or no
  flag) is **destructive**.
- `branch`: creating, renaming (`-m`) or copying (`--copy`) is **write**, as are
  the upstream and description options. Every forced form is **destructive**
  whether or not the branch exists: `-f`/`--force`, `-M` (`--move --force`),
  `-C` (`--copy --force`, also inside a bundle such as `-qC`) and
  `-D`/`-d`/`--delete`. List mode (`--list`/`-a`/`-r`/`--contains`/…, or no
  arguments) is **read**, and a later `--no-list` cancels it. `-v` alone does
  not list once a name is given.
- `tag`: creating is **write**; `--delete`/`-d` is **destructive**, and so is
  `-f`/`--force` when the tag already exists (on a new one it is a write); list
  mode is **read**.
- `--end-of-options` ends option parsing exactly as `--` does.
- `commit` with `own_changes: true` commits what the calling agent wrote through plumb and
  nothing else, for agents that share one working tree. See
  [below](#committing-your-own-changes).
- A `subcommand` that carries more than the verb (`worktree add`, `status -s`,
  `git diff --stat`) is read as the verb plus leading `args`, with a note naming
  the canonical form; every tier above is decided on the result. Text with
  quotes, a backslash, `$` or backticks is refused instead of split, and so
  are extra words after `add` or `commit`, which take their arguments in
  `files`, `message` and `amend`, never in `args`.
- A `checkout -B`, `switch -C` or `tag -f` call is lowered to **write** only
  when the tool can show it creates a ref; `branch` is never lowered, because
  its option grammar defeated every attempt to tell a creation from a reset. The
  option appears exactly once, however it is spelled, because git keeps the last
  of a repeated `-B`. The name is plain:
  ASCII letters, digits and `.` `_` `-` `/`, with no leading `-`, no `@` or `{`,
  no `..`, and not ending in `.lock` or `/`, because git expands `@{-1}`,
  `@{u}`, `@{push}` and `<branch>@{upstream}` to an existing branch. `git
  check-ref-format` accepts the name and prints it back unchanged. And git,
  asked in the target repository just before the call, says the ref does not
  exist. Any other call, including one git cannot answer, is **destructive**.
- `stash`: bare `git stash`, `push`, `pop`, `apply`, `save`, `create`, `store`
  are **write**; `list`/`show` are **read**; `drop`/`clear` are **destructive**;
  an unknown `stash` sub-subcommand is rejected with the valid list.
- `merge` (`--no-ff`, `--ff-only`, `--no-edit`, `-m`, a ref) is **write** and
  runs `pre-merge-commit`/`commit-msg` as `commit` runs its hooks; `--abort` and
  `--quit` (also abbreviated, as git expands them) are **destructive**.
  `--continue`, `--no-verify`, `-e`/`--edit` and `-F`/`--file` are refused —
  conclude a merge with `commit` and a message. A merge that stops on conflicts
  fails naming the conflicted files, with each file's hunk count and line
  ranges, and leaves git's merging state (`MERGE_HEAD`) to resolve, `add`, and
  `commit`.
- `rebase` is **destructive** as classified, and lowered to **write** on
  evidence read from the repository just before the call. `rebase <upstream>`
  and `rebase --onto <newbase> <upstream>`, with no other option and neither
  revision dash-leading, `^`-negated or a range, are a write when HEAD is on a
  branch that `[git] protected_branches` does not name (read as the full ref,
  so a tag of the same name changes nothing; compared without regard to case
  where `core.ignoreCase` is on, because there `Main` is the same ref as
  `main`), `core.logAllRefUpdates`
  is not false, and no commit in `<upstream>..HEAD` is reachable from a remote
  branch other than the branch's own published copy (its upstream or push
  destination, when that is the same-named branch on its remote). Rebasing your
  own pushed PR branch is therefore a write; publishing it is still a force
  push at the network tier. A lowered start runs with `rebase.updateRefs`,
  `rebase.autoStash` and `rebase.rebaseMerges` forced off, so the repository's
  config cannot make it move another branch, stash uncommitted edits, or keep
  merges: on a dirty tree git refuses it. `--continue` is a write while a
  rebase is in progress, the index has no unmerged paths and the rebase was not
  started with `--update-refs`, and `--abort` while one is in progress.
  `--abort` puts the branch back and discards every uncommitted change to a
  tracked file in the worktree, not only conflict resolutions. `--skip`,
  `--quit`, `-i`, `--exec`, `--root`, `--autosquash`, a strategy,
  `--update-refs`, `--rebase-merges`, `--autostash`, `--no-verify`, a second
  positional and anything else stay **destructive**, and the refusal ends
  with `(this rebase stays destructive: …)` naming the disqualifier. A finished
  rebase adds `# plumb-note: rebased <branch> from <old-sha>; undo: reset --hard
  <old-sha>`, plus the `push --force-with-lease <remote> <branch>` that updates
  a published copy the new history no longer contains. A rebase that stops on
  conflicts lists each file's hunks and line ranges, and says that the
  `<<<<<<<` side is the upstream and the `>>>>>>>` side the commit being
  replayed. Any call that fails after moving HEAD (a rebase stopped on
  conflicts, or on an untracked file the next commit would overwrite) is
  recorded as a HEAD move, so a peer session's next write is refused until it
  re-checks, as after any other move.

A file plumb wrote this session and then changed on disk through this tool (a
`switch`, `merge`, `restore`, `stash pop`, `reset`, `pull`, …) is re-recorded
afterwards, so the next `read_file` does not report it as a peer's edit. A file a
peer had already changed before the operation, or changes after it, still warns.
When a tier is off because this workspace's untrusted project config asked for
it, the refusal says so and names the `plumb trust` command for the path.

`add` and `commit` are **typed, not pass-through**: `commit` only ever runs
`commit -m <message>`, plus `-- <files>` when `files` is passed to limit the
commit to those paths, and `--amend` only through the typed `amend` input (so
`--no-verify`, `-F`, and the editor are unreachable). An amend is refused when
`HEAD` is already reachable from a remote-tracking ref, since rewriting a
published commit is a force-push for everyone else; the refusal names the refs.
`add` only runs `add -A -- <files>` (no globs, no free-form
paths; `-A` stages deletions of the named paths, which is why removing a tracked
file needs no `git rm`). Pre-commit hooks always run. Every non-read call consumes one
write-rate-limit slot. Output is capped (200 lines for `log`/`blame`, 100 KiB
overall); `add` and `commit` return a concise summary (staged file count, or
`<short-hash> <subject>`) rather than raw git output. A stage too large to list
(over 40 paths, or 12 KiB) answers with the cut notice, a count for each status
(`A`, `M`, `D`, `R`) and the first 40 paths; `git diff --cached --name-status`
lists the rest.

A `commit` with `files` also stages the named files that are **new** (untracked
and not git-ignored), because a path-limited commit cannot match a file git has
never seen; the result then adds `staged N new file(s) before committing: <paths>`.
Only the exact paths named are staged: never a directory, a pattern, or an
unnamed file. A call naming a path that does not exist is still refused with
nothing staged. If the commit then fails within the call (a hook, including
one that reformats the file, the ref guard, an unstageable sibling path), the
files it staged are unstaged again and the error says so: the index is left as
it was. If git fails after the commit landed, the index is left as the commit
made it and the error says so; a commit still running when the call detaches
(below) is not unstaged if it later fails.

**Slow writes do not outlive the call.** A write- or destructive-tier call still
waiting after `[git] detach_after` (default 45 s, below the usual MCP client
call timeout) returns a success result saying the operation is **still running
in the background** — pid, start time, the session that started it, HEAD at that moment — instead of blocking until
the client gives up while the commit lands anyway. The child is not killed. A call
that passes `wait: true` is held open for the real result instead (including a
refusing hook's own output), still bounded by `[git] write_timeout`; a client
that asked for progress hears from it every 15 seconds while it waits.
Until it finishes, further non-read calls on that repository are refused (reads
still run, with a note); afterwards the next call from each session reports
`landed as <sha>` or the failure with git's output.

**Waiting for a detached write.** The still-running result says how: call `git`
again with `wait: true` and any read (`status` will do). It waits up to the same
`detach_after` for the running write, then leads its output with the outcome, or
says the write is still running and you call again. Each wait is bounded, ends at
once when the call is cancelled, and reports progress when the client asked for
it. Without `wait` a read answers immediately with a note. See
[Configuration → When the call stops waiting](configuration.md#when-the-call-stops-waiting).

No git child opens an editor or a credential prompt: each runs with
`GIT_EDITOR=true`, `GIT_SEQUENCE_EDITOR=true` and `GIT_TERMINAL_PROMPT=0`, so
`rebase --continue`, `cherry-pick -e` and `revert --edit` keep the message git
prepared and `rebase -i` runs its todo list unchanged. A value under
`[git] env` wins (see
[`configuration.md`](configuration.md#the-git-childs-environment)).

Every git child plumb starts also runs with `safe.bareRepository=explicit`: the
`git` tool and its auxiliary queries, `session_start`'s branch and log, the
dirty-file guard, `minimal_diff_review` and `mutation_test`. git then refuses a
bare repository it would only have found by walking up from its working
directory, and still opens one named with `--git-dir`. The setting is passed as
command-line-scope configuration (`GIT_CONFIG_COUNT`, appended to any entries
already set), so a repository's own config cannot turn it off. git before 2.38
ignores it. A command `run_task` or `run_command` runs is the user's own and is
not changed.

**Which policy applies.** The `[git]` tiers are the **pinned workspace's**: the
global config plus that workspace's `.plumb/config.toml`, or the tiers it
inherits (see [Configuration → `[git]`](configuration.md#git--tiered-git-tool-gating)).
`repo` chooses where git runs, not which policy decides. When `repo` names a
different repository inside the workspace boundary and a disabled tier refuses
the call, the refusal says the pinned workspace's policy is in force and that the
target's own policy applies only once that repository is pinned with
`session_start` (add `force: true` if the connection already holds an explicit
pin; the workspace boundary moves with the pin). A `repo` outside the boundary
gets the plain refusal, with no path named.

**Attribution:** with `[git] commit_trailer = true` (default off) every
plumb-mediated commit is stamped with a `Plumb-Session: <session-name>`
trailer naming the agent that made the call (on a connection shared by several
agents, each has its own session name, and an agent with none is stamped with
nothing rather than with another agent's); regardless of that knob, `workspace_sessions` always lists recent
commits per session (short SHA, subject, repository) from its recent-writes
feed. See [Configuration → `[git]`](configuration.md#git--tiered-git-tool-gating).

With `[collab] intents = true`, a **repo-state op** — every destructive-tier op,
plus the write-tier HEAD movers `commit`/`switch`/`checkout`/`merge` — also surfaces any
live peer `share_intent` claims covering the repository as an advisory
`# plumb-warning:` block naming the peer and the claim.

Coverage is **tier-aware**. A destructive op can clobber anything in the
repository, so any live claim whose paths lie inside it counts. A write-tier op
(`commit`/`switch`) warns only for a claim that is genuinely repo-wide — an
unscoped broadcast, or globs such as `**` that cover the repository root — so a
narrowly scoped claim like `site/**` no longer fires on every commit.

Informational only: it never blocks the op, never requires `confirm`, and
index-only writes (`add`, `restore --staged`) stay silent.

**Inputs:** `subcommand` (required), `args` (array), `files` (array: the paths
`add` stages, or the only tracked paths `commit` commits), `message` (string, for
`commit`), `amend` (bool, `commit` only — fold the staged changes into `HEAD`;
omit `message` to keep `HEAD`'s), `repo` (a path inside the target repository;
default the pinned workspace; for a submodule pass a path inside it, since run
from the superproject git records only its pointer), `confirm` (bool),
`expected_head` (a revision `HEAD` must resolve to, or a write, destructive or
network call is refused), `wait` (bool — wait for a mutating git child instead of
detaching it, bounded by `[git] write_timeout`; on a read, wait up to
`[git] detach_after` for a write left running in the background and report its
outcome), `clean_clone` (bool, `merge-tree`
only — preview the merge in a clean clone, as a fresh checkout would see it), and
for the read tier an output window: `start_line` / `end_line` (1-based; counted in
the command's own output, so for `show <rev>:<path>` they window that file's
lines) or `pattern` (matching output lines instead of a range; literal unless
`use_regex`, smart-case unless `case_sensitive`).

**Cross-session guard.** A write is refused when a *different* session moved `HEAD`
since this one last looked, so a peer's commit or checkout is never built on
blind; `confirm: true` overrides it, and `expected_head` is the explicit form.

#### Committing your own changes

`git(subcommand="commit", message=…, own_changes=true)` takes the changes the caller made
with plumb's write tools since the last commit, limited to `files` when given. Everything
else stays on disk, uncommitted. The result lists what stays behind in the paths it looked
at (all of them, or those in `files`) with its writer's name.

- **A file two agents changed** is divided by line. The commit holds the committed version
  plus the caller's lines, a version that never was on disk; the other agent's own commit
  later adds the rest.
- **What decides whose a line is** is the write history (`[history]`, on by default),
  followed hash by hash from the file on disk back to a committed version. Changes made by
  a shell command, a formatter or a native edit are not in it. Lines the caller moved, within
  a file or to another, are the caller's from then on, whoever wrote them first.
- **When it refuses.** Nothing is committed if a file with a change of the caller's cannot
  be divided: both agents changed the same lines, the caller inserted beside lines the
  other deleted or below a line break the other added to the end of the file, the file
  changed outside plumb, the other agent created it and has not committed it, its history
  is withheld (a sensitive or oversized file), or the caller renamed or copied it from a
  file that held another agent's uncommitted change. The refusal names each file and the
  reason. Commit those files whole with `files` once you have agreed who does, or name
  only the others.
- **Go is compiled as committed**, without what stays behind. If the caller's part needs a
  function a peer has not committed, the commit is refused. `[edits] compile_gate = false`
  turns the check off.
- **Hooks run in the working tree**, as for every commit, so they see the peers'
  uncommitted changes as well. A hook that stages files itself (a formatter with `git add`)
  would put the other agent's lines in the commit; plumb then takes the commit back and
  says so.
- **The index.** The commit is built in a private one. In the shared index only the
  committed paths are updated. Other files a peer staged stay staged, and so does a file
  you share when it is staged as it is on disk. An older staged version of a shared file is
  unstaged, because it lacks your lines and committing it would take them out again; the
  content on disk is not touched.
- It cannot be combined with `amend` or used during a merge, rebase, cherry-pick or revert.

### `git_init`
Initialise a git repository at a path. **Inputs:** path, `init_plumb` (bool —
also creates `.plumb/context.md`).

### `find_replace`
Text/regex find-and-replace across files; **dry-run by default.** **Inputs:**
`pattern`, `replacement` (required), `path`, `glob`, `use_regex`, `dry_run`
(default true), `dirty_ok`, `format_after` (run the workspace formatter),
`case_sensitive`, `max_files`, `max_file_bytes`. For identifier refactors use
`rename_symbol` (scope- and type-aware); `find_replace` is the plain-text lane.
When `[edits].show_write_diff`
is on (default), the response appends a per-file unified diff in both preview and
applied modes, for up to the first 20 changed files, with a `+N more file(s)`
summary beyond that.

### `file_diff`
Unified diff between two arbitrary files (system `diff -U`), for files git does
not track; for tracked files use the `git` tool's `diff`, which understands refs
and the index. **Inputs:** `file_a` (the *before* side) and `file_b` (the *after*
side), both required; `context_lines` (default 3); `ignore_whitespace` (bool —
skip whitespace-only differences).

### `write_history`
Reviews file write history recorded across plumb write tools. Supports listing recent changes with session, agent, tool, and file filters, and showing full diffs and tool-call metadata by sequence number or call ID. Withheld content (sensitive, binary, too large, overflow) displays markers rather than file content, and a recorded diff is re-checked against the current sensitive globs before it is shown. A call's diffs share a 128 KiB budget, and its whole response is capped at 192 KiB. **Inputs:** `mode` (`list` (default) or `show`), `seq` (integer, show mode), `call_id` (string, show mode), `session` (string, or `"self"` for the caller's own writes; on a shared connection, only this agent's, which excludes rows written before the connection became shared), `agent` (string), `tool` (string), `file` (string), `limit` (integer: default 20 when listing; for a `call_id`, default all; max 100; a listing asks for one row past the page, so it says more exist (`next page offset=N`) only when one does, and a page that exactly holds the rest carries no notice), `offset` (integer, default 0), `max_diff_bytes` (integer, default 32768), `workspace` (string, optional).

### `minimal_diff_review`
**Advisory** review of a git diff for signs of over-building — findings **never
block a write**, they are hints. Deterministic (no LLM): it flags a **single-use
abstraction**, a **thin forwarding wrapper**, a **new dependency with a
well-known stdlib equivalent**, a **possible duplicate helper**, and a **logic
change with no accompanying test change**. Evidence is *asymmetric* — a check
stays silent unless it can point at concrete evidence and (where defensible) a
smaller alternative, so **silence is not proof a change is minimal**. Every
finding is confidence-labelled: `high` = proven from the diff text; `low` =
leans on the topology index, which is *approximate* (cross-file call edges are
followed only for subjects the index admits, dynamic dispatch is not counted —
unlike `find_references`' exact lookup — and it may be a few edits stale). The
single-use check counts calls, not callers: a helper called several times from
one function is no finding, and one call is reported at its own line with the
caller named. Reviews the working-tree diff vs `base_ref`; scope it with `files`
in a shared worktree so unrelated peer-agent edits are excluded.

**Which work tree.** With `files`, the diff runs in the work tree that holds
them, so a linked worktree or a submodule checkout under the pinned workspace is
reviewed against its own HEAD and index with no re-pin. Files from two work trees
in one call are refused, naming both; review each checkout in its own call. A
deleted file, even one whose directory is gone, is reviewed from the work tree
that held it, and a submodule directory named in `files` is reviewed by its
contents rather than as a gitlink pointer. With no `files` it reviews the pinned
repository. Degrades cleanly
outside a git repository, and each response carries a *not analysed / limits*
section listing the review's blind spots. **Inputs:** `base_ref` (default
`HEAD`), `files` (array, optional scope), `mode` (`changed` (default) = working
tree vs `base_ref` | `staged` = index vs `base_ref`), `max_findings` (default
20, max 100), `include_suggestions` (default true).

### `run_task`
Run a stored per-language `[tasks.<lang>]` command — no shell, bounded output
(100 KiB/200 lines) and timeout — from the workspace root, or from the task's
`working_dir` when `[tasks.<lang>] working_dir` sets one. **Inputs:** `slot`
(`build`/`lint`/`test`/`e2e`/`verify` or a slot the project defined;
`verify` runs build then test; an unconfigured slot is refused with the list of
configured ones), `path` (optional — run in this directory instead, absolute or
workspace-relative and inside the workspace; the way to run a slot in a linked
work-tree), `target` (optional, fills a `{target}` placeholder;
one or more shell-safe arguments separated by spaces, each its own positional,
in practice packages: `"./a/ ./b/"`), `run`
(optional test-name filter for a `{run}`
placeholder — `go test -run`, `pytest -k`, cargo's libtest filter — e.g.
`TestA|TestB`), `verbose` (optional, fills a `{verbose:<flag>}` placeholder, e.g.
`go test -v` to see skipped tests), `language` (optional, see below), `env` and
`unset` (optional, per-call environment changes — see below). The shipped
go/python test defaults carry all three placeholders (rust: `{target}` and
`{run}`); a `run` on a command without `{run}` is refused, an unplaceable
`verbose` is noted — see
[`configuration.md`](configuration.md#run-and-verbose--a-test-name-filter-and-verbose-output).
Commands run with the language's `[tasks.<lang>] env`, which the response lists
(`env: GOTMPDIR=…`, credentials redacted). A project-supplied
command must be trusted first (`plumb trust`); defaults and global-config
commands always run. Pairs with `topology_affected` (which says *which* tests to
run) — the `plumb-testing` skill walks the whole post-edit loop.

A failing, timed-out or cancelled child returns an MCP tool error with the
captured command report and an error kind, and the failure is recorded in stats
under that kind. A run that exits zero is `ok` only if it ran something: with
`run` set, a direct `go test` command (`go test` itself, not a `make` target
that calls it) that reports `[no tests to run]` or `[no test files]` in every
package returns `task_no_match`, naming the filter, even though Go exits zero.
A custom command can communicate failure by exiting nonzero.

**`env` and `unset` change the environment, never the command.** `env` sets
variables for that call only (`{"MODE": "experiment"}`; `{workspace}` and
`{working_dir}` expand exactly as they do in `[tasks.<lang>] env`), and `unset`
removes names from it — an inherited entry and a configured one alike, so
`unset: ["GOTMPDIR"]` runs the stored command under the system temporary
directory instead of the checkout-local one the project mirrors CI with. The
response lists both (`env: …`, `unset: …`), and says so when a value replaced a
configured entry or removed one. A name that decides *which program or code* the
stored command runs (`PATH`, `GOFLAGS`, `GOWORK`, `GIT_*`, `NODE_OPTIONS`,
`MAKEFLAGS`, `LD_PRELOAD`, …) is refused in BOTH directions — setting one
replaces what runs, and removing a configured `GOFLAGS=-mod=vendor` or
`GOWORK=off` changes what the command builds just as surely. A project that needs
such a name writes it into `[tasks.<lang>] env`, where `plumb trust` lists it and
flags it. That list is a guard rail rather than a boundary — `make` reads any
variable, so no enumeration of "names that steer execution" is ever complete —
and what `run_task` actually promises is the argv: the stored command, with no
shell and no agent-supplied command line. See
[`configuration.md`](configuration.md#env--the-environment-the-commands-run-with).

**Polyglot workspaces.** Without `language`, resolution uses the workspace's
primary — the one `session_start` reports. A repo with Python and TypeScript has
only one primary, so the other language's commands, *including the shipped
defaults*, used to be unreachable through this tool. Pass
`language: "python"` to run `[tasks.python]` regardless of what the primary is.
Eligibility is whether `[tasks.<lang>]` configures anything, not whether that
language's server is installed or was detected, so the defaults stay reachable
on exactly the repos this exists for. A language with no configured commands is
refused, naming the ones that have them — never silently resolved against the
primary, which would run a different language's tests and report them as yours.
The `plumb build/test/lint` CLI subcommands remain primary-only.

**Two things run_task does to your call, and says so in the response.** A stored
command that is plumb's own default with the `{target:<D>}` placeholder *written
out as D* — `[tasks.go] test = "go test ./..."` — has the placeholder **restored**
so a scoped call works instead of being refused forever. It is an exact
equivalence, not a guess (both spellings build the same argv unscoped), it fires
only on that exact match, and the response names the command it rewrote; see
[`configuration.md`](configuration.md#a-stored-command-with-the-placeholder-spelled-out).
And a **composite** slot (`verify`) has no single command for a target to land
in, so a target passed to one is accepted, **not applied**, and the response says
so and names the sub-slot to call instead — it runs the full suite, and never
reports that as a scoped run.

### `run_command`
Run a named entry from the workspace's `[[command]]` allow-list under an OS
sandbox. **Inputs:** `name` (the allow-list entry), `target` (optional, fills the
entry's single `{target}` token with one shell-safe argument
(`[A-Za-z0-9._/:@-]`); refused if the entry has no `{target}`). It runs only the
exact fixed argv the user configured — no shell, no agent-supplied command line.
An entry from a project's `.plumb/config.toml` must be trusted first (`plumb
trust`); a global-config entry always runs. Output and runtime are bounded. For
an ordinary build/lint/test, prefer `run_task` — its `[tasks.<lang>]` slots ship
with defaults.

The sandbox is **integrity-only**: it confines writes, not reads or environment.
Each entry sets its own `deny_network`, so the response reports `network=on/off`;
an entry with `require_sandbox` is refused outright rather than run unsandboxed
when no OS sandbox is available.

**There is no ad-hoc-shell tool.** `run_command` and `run_task` are plumb's only
two execution surfaces — plumb registers no `sh -c` equivalent, so anything an
agent can run is something a human first wrote into config. See the
`[[command]]` / `[commands]` section of
[`configuration.md`](configuration.md) and
[`threat-model.md`](threat-model.md).

### `mutation_test`
Verify that tests actually assert what they appear to: apply an explicit mutant,
prove it still **compiles**, run a scoped test set, classify the result, and
restore the file. **Inputs:** `mutants` (array, 1–20, each `{file_path,
old_string, new_string, label?}` — an exact-once `str_replace` in the style of
`edit_file`; it does **not** generate mutants), `test_task` (slot, default
`test`), `test_target` (fills the stored test command's `{target}` — the way to
scope the run; ask `topology_affected` what to name; several packages go
space-separated, as in `run_task`), `test_run` (fills the test
command's `{run}` test-name filter, as `run_task`'s `run` does, so each mutant runs
only the tests that should kill it — seconds instead of a whole package),
`compile_task` (slot,
default `build`), `timeout_seconds` (per step, default 600).

**Three outcomes.** `killed` — the mutant compiled and a test failed, so the
assertion is real. `survived` — the mutant compiled and every test still passed,
so the assertions covering that line are **vacuous**; this is the finding that
matters. `invalid` — the mutant did not apply, did not compile, or the run timed
out, or a command could not be started; it proves nothing and is **never**
reported as a kill. That last distinction is the tool's reason to exist: a
mutant that does not compile, a `sed` that silently matched nothing, or a test
runner that is not installed all make the test command fail, and a hand-rolled
harness reads any of those failures as a kill.

The compile gate cannot be disabled — a workspace with no `build` command
configured is refused rather than served unverifiable verdicts. The gate always
runs unscoped, because a whole-module compile catches breakage a package-scoped
test never reaches.

**The workspace must be green before the run starts.** A kill means "passed
before this change, failed after it", so both halves have to be checked: the
compile and test commands are run once on the **unmutated** tree, and the whole
run is refused if either fails. Otherwise a suite that was already red — a
peer's edit elsewhere in the tree, a pre-existing failure, a missing test
dependency — reports every mutant `killed` for a reason that has nothing to do
with any mutant. The dirty-file refusal below does not cover this: it guards the
file being mutated, not the rest of the workspace. The cost is one extra
compile+test cycle per run, not per mutant; scope it with `test_target`.

**The commands run in the work-tree that holds the mutated file.** The stored
compile and test commands are resolved for the connection's workspace and run from
its directory, so a mutant in a **git worktree** of the same repository — the
recommended isolation setup, usually a directory inside the workspace — used to be
tested against the *main checkout*: every mutant read `survived` with `compile ok`
and `tests ok`, which is indistinguishable from vacuous assertions, and worse than
no verdict. plumb now asks git which work-tree holds each file, and which holds
the commands' directory, and compares git's answers (never two spellings of a
path). A file in a **submodule** is placed by its outermost superproject: the
submodule checked out inside a worktree is that worktree's copy, and re-roots like
any other file in it. Per command:

- every file is in the commands' own work-tree, in **no** repository, or in the
  **main** work-tree of a different repository (a submodule, a sibling module a
  `go.work` or `make -C` reaches): nothing changes — those files have no other
  copy for the commands to reach instead, and a file in no repository still gets
  the "no git safety net" warning;
- every file is in **one other work-tree of the commands' repository** (a
  worktree, or the main checkout when the session is in a worktree): the command
  runs from the same relative directory there, and the report says `ran in: …
  re-rooted from …`; the baseline runs there too and names that directory if it
  is red.

Anything else is **refused before anything runs, mutates, or spends the write
budget**, with the file, the tree the commands would have run in, and the reason:

- the mutants need more than one work-tree (one call per tree);
- a file is in a **linked worktree** the commands cannot be moved into — of a
  different repository, or when their directory is in no repository — because that
  worktree's twin is what the commands would reach;
- the destination has no directory at the same relative path, or reaches it
  through a symlink that leads somewhere else;
- a command argument holds an absolute path into the tree being left (compared by
  path component after resolving links; relative arguments move with the
  directory). Best effort by construction: a path assembled inside a script cannot
  be seen.

When git cannot answer (a checkout owned by another user without a
`safe.directory` entry, or no git on the daemon's `PATH`), the `.git` links on disk
are read instead: a run that stays where it is proceeds as it always did, and one
that would need moving is refused with git's own message. A worktree usually sits
under a `go.work` that lists the main checkout and not the worktree; every task
command (re-rooted or not, `run_task` included) gets `GOWORK=off` there by the
rule in [`configuration.md`](configuration.md#the-git-childs-environment), the
report says so, and a `GOWORK` you set is never overridden.

**Restoration is guaranteed** on every exit path (pass, fail, compile error,
timeout, panic, cancellation): the pre-mutation bytes are snapshotted in memory,
rewritten under the same per-path lock the write tools use, and verified by
SHA-256 before the run reports clean. A file with **uncommitted changes is
refused with no override** — a clean file is what makes `git checkout` a
guaranteed recovery if the daemon dies mid-run. So is one in a git work tree that
git cannot say is clean (git missing, or a repository it cannot read), by the
same decision the write tools' `dirty_ok` guard makes; only a file in no work
tree runs, with a warning that there is no `git checkout` to fall back on. Both
refusals carry the error kinds the write tools use (`dirty_file`,
`dirty_check_failed`) but a remediation class of `none`, since this tool has no
`dirty_ok` to pass: commit or stash the file, or fix git, then call again. One run at a time per daemon;
concurrent runs would read each other's breakage as their own result, so a second
call **waits its turn** instead of being sent away to poll. Calls are served first
in, first out, and the slot is handed straight to the next in line, so a late
arrival cannot jump the queue and two runs never overlap. A waiting call reports
progress (`queued, 2 of 3 waiting; in front: a run at mutant 3/5 (about 12m left at
its pace so far)`) every minute to a client that asked for it, and gives way to a
cancel or a closed connection like a running one. It waits at most ten minutes
(four for a call that asked for no progress, which a client's idle timeout could
drop without a cancel), and at most eight calls wait: past either it ends with nothing run and nothing touched,
naming the run in front (its session name and id, workspace, how long ago it
started, and its progress: checking its mutants, the unmutated baseline, or mutant
*k* of *n* and the step it is on), its place in the line and an estimate from that
run's pace. The slot stays per daemon, not per workspace: workspaces nest (a
superproject and its submodule are two workspaces over one tree), so two of them
can mutate and build the same files.

A run its caller abandons is cancelled (the file is restored as on any
cancellation) and the slot released, rather than holding it for a report nobody
can receive. That covers a client that cancels the call
(`notifications/cancelled`, which Claude Code sends when the user interrupts a
tool, keeping the connection) and a connection that closes. No progress is sent
after a cancel, and the write-budget slots charged for mutants that never ran
are given back.

A long run stays alive through progress. A client that asks for it (a
`progressToken`, which Claude Code always sends) gets a `notifications/progress`
at the start of each compile and test step, and again every minute while a step
runs. Each one resets an idle-timeout client's window. Claude Code drops a call
that is silent for 30 minutes (5 for an http/sse server), checking every 30
seconds, and sends no cancel when it does. A client that asks for no progress
hears nothing until the report, so a run the baseline says would take longer
than 25 minutes is refused before anything is mutated, with a batch size that
fits. The baseline can understate the cost, because Go may serve the unmutated
suite from its test cache, so the run is also stopped between mutants once
their real cost shows it would pass the budget. The report covers the mutants
that ran and says why the rest did not. The budget is fixed at 25 minutes. A
client that asks for progress is never refused or stopped by it.

The `test_run` filter refuses a leading inline flag that `go test -run` would
apply to part of the pattern only (see `{run}` in
[configuration](configuration.md)): `(?i)a|b` is case-insensitive for `a` alone.
It is limited to 1000 characters (the most a Go regular expression's repeat count
allows), a limit the parameter description states and a refusal names.

**The report leads with the verdict.** The first line is the count (`summary: 3
killed · 1 survived · 0 invalid`), then which mutants survived or were invalid and
the restoration check, then each mutant's result, and last how the run was
configured (the compile gate, the test command, the directory it ran in and the
`GOWORK` decision). Paths inside the work tree print relative to it, and a Go test's
temporary directory (`.testcache/<test>/001`) prints as `$TMP`; a line of test
output over 240 characters is cut with `…`. An invalid mutant says why and where to
look:

- a mutant whose `old_string` matched nothing names the line of the file nearest
  to it and shows the difference, and when only the indentation differs says so
  (`line 2 of old_string has 2 tabs where file line 3 has 3 tabs`), the usual
  fault in a multi-line `old_string`; a file whose content a response withholds
  (`[history] sensitive_globs`) gets the position and the lines to compare against,
  and the one retry a mutant has (a corrected `old_string`). An `old_string` that
  matched more than once lists the lines it matched at;
- a mutant that does not compile because it left a variable or import unused
  names the symbol and the line (`leaves "total" declared and not used
  (pkg/x.go:42)`) and the usual repair: keep it referenced with `_ = total`.

### `agent_config`
Read and (when the user enabled `[agent_config_writes]`) write a small allowlist
of config keys on the user's behalf. **Inputs:** `op` (`describe`, the default,
or `set`), `set`
(map of dotted key → value for `op=set`), `scope` (`project` only). Writable:
the `[tasks.<lang>]` slots + `log_level`, `ui.theme`, `ui.path_style`,
`topology.exclude_patterns`. Guardrails (git tiers, roots, strict mode, API
keys, `quality.bin`, the enable knob itself) are never agent-writable, and
`quality.analysers` was withdrawn because `[quality]` is read from the global
config — a project-scope write to it could only ever be a no-op reported as
success. A batch is validated and applied atomically, tagged `provenance=agent`,
and revertible with `plumb config unset`.
