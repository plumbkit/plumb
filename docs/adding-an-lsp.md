# Adding an LSP Adapter

Plumb adapters translate between the generic `lsp.Client` interface
(`internal/lsp/client.go`, 23 methods) and the quirks of a specific language
server binary.

**An adapter is small.** Everything identical across servers — the JSON-RPC
plumbing behind all 23 methods, the negotiated-capability cache, the
notification fan-out, the server-request handler that records watcher
registrations, and the `"<server> <label>: <cause>"` error labelling — lives in
`internal/lsp/adapters/base`. A language adapter embeds `*base.Adapter` and adds
only what its server genuinely does differently. The minimal adapter
(`internal/lsp/adapters/rust`) is 46 lines.

Three worked examples, in increasing order of difficulty:

| Example | Shows |
|---|---|
| `internal/lsp/adapters/rust` | The minimal case: embed the base, declare `DefaultInitParams`, done. |
| `internal/lsp/adapters/typescript` | Adding an optional capability (the document-pull surface) in the adapter's own package. |
| `internal/lsp/adapters/swift` | Lazy document opening via `base.OpenTracker`, plus a union decode over `base.CallRaw`. |

---

## Why the shape is what it is

Read this before writing code; two of the three rules below are non-obvious and
cost real debugging time when a reader gets them wrong.

### The promotion hazard — never add an exported method to `base.Adapter`

`base.Adapter` exposes **exactly** the 23 methods of `lsp.Client` and nothing
more. This is a hard constraint, not a style preference.

Go promotes every exported method of an embedded type into its embedder, and
plumb resolves optional adapter capabilities **structurally**, not by
declaration:

- `internal/cli/pool_adapters.go` type-asserts `lsp.PullInitializer`
  (`EnablePullDiagnostics`);
- `internal/cli/routing_proxy_pull.go` and
  `internal/lsp/conformance/conformance.go` assert the document-pull shape
  (`SupportsPullDiagnostics` + `Diagnostic`) and the workspace-pull shape
  (`WorkspaceDiagnostic`).

So one extra exported method on the base is promoted into **all nine adapters
at once**. A single stray `SupportsPullDiagnostics` would opt every language
server that answers `-32601` to `textDocument/diagnostic` into the pull model —
a regression that compiles, changes no call site, and surfaces only as broken
diagnostics at runtime.

That is why every escape hatch the base offers is a package-level **function**,
never a method: `base.Call[T]`, `base.CallPtr[T]`, `base.CallRaw`, `base.Notify`,
`base.Wrap`. Functions are never promoted. An adapter that needs a method beyond
`lsp.Client` declares it **in its own package**, implemented over those helpers —
see `typescript.Adapter.Diagnostic`.

The same reasoning applies to `base.OpenTracker`: the lazy-open adapters
hold it as a **named field** (`open *base.OpenTracker`), never embedded, because
embedding would promote `Ensure`, `Hold` and `Refresh` into the adapter's exported
surface. `base.LazyAdapter` is the one exception that proves it: it embeds
`*base.Adapter` and holds the tracker as a named field, and exports exactly
`lsp.Client` (`TestLazyAdapter_ExportsExactlyTheLSPClientSurface`), so embedding
it promotes nothing beyond what embedding `*base.Adapter` does.

Five tests catch a breach:

| Guard | Where | What it pins |
|---|---|---|
| `TestExportedSurface_IsExactlyLSPClient` | `internal/lsp/adapters/base/base_test.go` | The base's exported method set is exactly `lsp.Client`. |
| `TestLazyAdapter_ExportsExactlyTheLSPClientSurface` | `internal/lsp/adapters/base/lazy_test.go` | `base.LazyAdapter`'s exported method set is exactly `lsp.Client`. |
| `TestAdapters_OptionalInterfaceSurface` | `internal/lsp/conformance/optional_interfaces_test.go` | Which adapters expose the optional pull surfaces — in **both** directions. |
| `TestLazyOpenAdapters_LanguageIDAndExportedSurface` | `internal/lsp/conformance/lazyopen_guard_test.go` | The lazy-open adapters' `languageId` and exported surface. |
| `TestLazyOpenAdapters_DidOpenMatrix` | `internal/lsp/conformance/lazyopen_guard_test.go` | The per-method `didOpen` count for each lazy-open adapter, asserted in **both** directions. |

### `base.New` installs both transport handlers

`base.New(conn, "<server>")` registers the notification fan-out **and** the
server-request handler. `dispatch` and `handleServerRequest` are unexported, so
although they are promoted into an embedder they are not selectable from another
package: an adapter cannot forget to wire them, and cannot re-wire them
incorrectly. The old "forgot `SetRequestHandler`, server stalls waiting for a
`client/registerCapability` reply" bug is now unrepresentable.

The handshake advertises `textDocument.callHierarchy` and `window.workDoneProgress`,
and the shared handler (`lsp.HandleServerRequest`) answers
`window/workDoneProgress/create` for every adapter, because a server that
receives no answer to it may never send its progress. The conformance harness
holds both: the `handshake capabilities` row fails when the recorded `initialize`
params lack either capability, and the `work-done progress` row fails when a
`create` request goes unanswered or the begin and end of a progress token are not
observed through `Subscribe`. A new adapter needs no code for progress: the pool
subscribes one `lsp.ProgressTracker` per server, which is what the
`call_hierarchy` note reads to say a server is still indexing.

### The ensure-open set is deliberately asymmetric

Some servers answer a per-document request only for a document opened via
`textDocument/didOpen`: sourcekit-lsp replies `-32001 "No language service for
<uri> found"`, zls resolves an unopened file to nothing, and
vscode-html-language-server has no filesystem access at all. plumb drives servers
with `didChangeWatchedFiles` rather than the open-document lifecycle, so those
adapters open lazily on first query and drop the copy when the file changes on
disk.

A caller can also hold the copy itself: `find_references` and push-mode
`diagnostics` open the file for a request and close it again, because a server
serves an open document from its in-memory copy and a later write to the file
does not update it. On **every** adapter `DidOpen` and `DidClose` go through a
tracker (`OpenTracker.Open`, `OpenTracker.Close`; `base.Adapter` owns one, so a
new adapter gets this with no work), which counts the callers holding each
document. The first holder's `didOpen` goes out; a later holder shares that copy
and sends nothing; the `didClose` goes out when the last holder lets go. A call
ending therefore cannot close a document from under another call still using it,
whichever server it is. A `didOpen` the transport refused is closed again at once,
because the transport finishes a write its caller gave up on and the open may have
reached the server.

The lazy-open adapters also keep the document open for their own queries, and take
the tracker from `base.NewOpenTracker`, which names the `languageId` their
`didOpen`s carry. The first holder's `didOpen` goes out under it, the last
holder's close forgets the document so the next query reopens it, and that close
also drops a copy the tracker had opened for an earlier query. A query holds its
document for as long as the server takes to answer (`OpenTracker.Hold`, released
by the adapter when the request returns): while a request is in flight on a
document, no caller's close is sent for it. A query that only ensured the
document held nothing, and a call finishing between its open and its request took
the document from it. `find_references` by `symbol_name` is the case that showed
it: its `documentSymbol` request ran before it held the file itself.
`TestLazyOpenAdapters_ADocumentClosedByACallerIsReopened`,
`TestLazyOpenAdapters_OverlappingCallsShareTheirDocument`,
`TestLazyOpenAdapters_EveryEnsuringRequestHoldsItsDocument` and
`TestAdapters_OverlappingCallsShareOneOpen` pin it.

pyright and typescript-language-server need the same six requests held
(`documentSymbol`, `definition`, `references`, `hover`, `prepareCallHierarchy`
and `rename`): measured against both, a closed document gets no symbols, no
definition, no references, an empty rename edit and (typescript) a hover reply
that does not decode, while `prepareRename` answers the same either way and
neither implements the type hierarchy. They embed `base.LazyAdapter`, which
holds those six and refreshes on a change on disk, so the set lives in one
place; before it, `find_references` by `symbol_name` answered "No symbol named"
for a symbol that exists, because the file's symbols were asked for before the
file was open. gopls, rust-analyzer and jdtls answer from the project for a
closed document and need nothing. The per-adapter `languageId` is a function of
the document's URI (`base.NewOpenTrackerFor`, `protocol.LanguageIDForPath`), as
typescript-language-server serves TypeScript and JavaScript, each with and
without JSX, and wants each opened under its own.
`TestEveryAdapter_DocumentSymbolsOnADocumentNobodyOpened` runs `documentSymbol`
on a document nothing opened against **every** adapter, with a server that
answers only for an open one, so a new adapter with the same need fails it.

The documents a lazy-open adapter opens for its own queries are bounded and kept
current. At most 64 (`maxUnheldDocuments`) are kept open that nothing holds: a query
that opens a 65th closes the least recently used, and the close is announced like any
other. Before the bound, 600 `documentSymbol` calls left 600 documents open on the
server, and its resident memory grew by hundreds of megabytes (pyright 75 to 216 MB,
typescript-language-server 321 to 748 MB). The file is also statted at each query: a
copy whose file changed (modification time or size) is closed and opened again. The
file watcher tells the tracker of a change except under the directories it skips
(vendor, node_modules, dist, the other build output, dot directories, anything outside
the workspace) and for an event it loses, so without the check a document there was
served stale for as long as it stayed open. A second holder that arrives after a
refresh closed the first holder's copy opens the document again; it used to share a
copy the server no longer had.

A server that analyses only open documents (pyright by default) answers a close
by clearing the document with an empty `publishDiagnostics`. The diagnostics
cache treats that as the answer to the close, not as an analysis of the file: a
document plumb closes is no longer tracked, the first empty publish after it is
not recorded, and the next `diagnostics` call verifies it again (open, wait,
close). A server that republishes real diagnostics after a close (gopls) is
recorded as before. A call straight after another, on the same file, reopens the
document before the server has answered the earlier close; a server that puts a
document version on the analysis of an open document and none on the answer to a
close (pyright, rust-analyzer) is told apart by it. One that sets no versions (zls,
typescript-language-server, sourcekit-lsp) gives nothing to tell them by, so an
empty publish for a reopened document is recorded but not believed clean until the
server has said nothing more about it for two seconds (a close's answer is
followed by the analysis within milliseconds; sourcekit-lsp never answers a close,
so its clean file costs the two seconds and no more).

The cache hears of every `didOpen` and `didClose` from the adapter itself. The
tracker is the one place either leaves the adapter, and it hands subscribers a
`$/plumb/documentOpened` or `$/plumb/documentClosed` notification just before it
sends the real one (`protocol.MethodPlumbDocumentOpened`,
`MethodPlumbDocumentClosed`), so the invalidator, subscribed like any other
handler, never hears of a close that was not sent (callers share one open, and a
caller that lets go while another holds the document sends nothing) and never
sees the server's answer before it knows the close is coming. A server restart
clears what the cache knew (`Invalidator.ResetDocuments`), and a close nobody
answered is forgotten after ten minutes. gopls publishes a document's
diagnostics in stages: a versioned empty list for the version just opened (the
syntax pass), then the type errors, so a versioned publish is no more an answer
than an unversioned one. The cache therefore believes an empty report only after
the server has been quiet about the document for 200 ms (a report with
diagnostics in it is given out at once). Matching a publish's version against
the version last opened was tried and rejected: gopls sends its partial list with
the current version. This needs no work in a new adapter; it holds for any server
whose publishes reach the invalidator.

A server can also go quiet about a document that is open, and a call waiting for its
diagnostics then waits out its whole timeout. typescript-language-server publishes a
document's report only when it differs from the empty report it last held for the
file, and it holds one for a file it has closed: a document whose analysis finished
after plumb closed it (a short-lived open, a busy server) is analysed to the same
empty report when it is opened again, and nothing is published for as long as it stays
open. The server drops the report when the document is closed, so
`base.WithPublishWatch(base.PublishWatch{After: time.Second, Max: 2})` makes a
`LazyAdapter` close and open again, from the file, a document that has stayed open for
`After` with no publish for it, at most `Max` times before it gives up. The close and
the open are announced like any other, and the holders of the document and the
requests in flight on it are not told: a document with a request in flight is looked
at again later, since a server cancels the work on a document that closes. A publish
for the document, or its close, ends the watch. Measured against the real server
under load (every core busy), the parallel diagnostics test timed out in 4 of 8 runs
before the watch and in none of 25 after it (the slowest answer 3.4 s: the second
the watch waits, the server's analysis, and the two seconds the cache holds an empty
report that could be a close's answer). The server publishes 0.3 to 0.4 s after an
open, so a second is generous. A server that does not drop reports
needs no watch, and should not have one: it costs a close and an open on a document
the server is slow to analyse. `TestPublishWatch_*` (`internal/lsp/adapters/base`)
pin the watch, `TestAdapter_ADocumentTheServerGoesQuietAboutIsClosedAndOpenedAgain`
pins the typescript adapter's use of it, and the `typescript-language-server`
scripted model in `internal/tools/diagnostics_servers_test.go` (with its control, which
runs without the watch and stalls) pins it through the tools.

**Which methods need the open differs per server**, and that is why each
hold site is written out in the concrete adapter rather than hidden in the
base. sourcekit-lsp needs it for `Rename` (a caller may skip `PrepareRename`);
zls deliberately does not. The HTML server needs it for the queries but not for
the rename or hierarchy prepares, which it answers from the document it already
holds. Copying another adapter's set without checking your server is how this
goes wrong.

Since the `base.Adapter` migration the asymmetry is carried by method
**absence** — an adapter that does not shadow a method inherits the base's plain
forward, with no ensure-open — so making the adapters "consistent" looks
like tidying and is not: it changes what plumb puts on the wire to the real
servers, under cover of a refactor.
`TestLazyOpenAdapters_DidOpenMatrix`
(`internal/lsp/conformance/lazyopen_guard_test.go`) is the record of what each
server actually needs. It pins the `didOpen` count of every `lsp.Client` method
on every lazy-open adapter in **both** directions: a 0 that becomes a 1 fails as
loudly as a 1 that becomes a 0. Read its doc comment before you change an
ensure-open set — including your own adapter's.

---

## Validation levels

| Level | What it means | Example |
|---|---|---|
| **Validated** | Integration tests spawn the real binary and pass. | `internal/lsp/adapters/gopls`, `.../rust` |
| **Experimental** | Real Go code, unit-tested with a mocked transport; the integration test exists but has not run green against a real binary. | none currently shipped — the tier is where a new adapter starts |

The tiers describe **evidence**, not reach. An adapter is Validated when its
round-trip has been proven against a real binary; what that server can and
cannot answer is a separate matter, recorded per adapter in the table below and
in its `doc.go`. HTML is the case that forces the distinction: its round-trip
passes, and it still has no filesystem access of its own.

**The promotion rule.** An adapter stays *experimental* until the diagnostics
round-trip runs green against a real server binary **by whichever model that
server advertises** — push, via `DidChangeWatchedFiles`+`DidOpen` →
`publishDiagnostics`; or pull, via `textDocument/diagnostic` returning real
items. A mock-transport test never promotes anything, whichever model it uses.

The rule used to name `publishDiagnostics` alone, which was accurate while every
server plumb spoke to pushed. kotlin-lsp is the first that does not push at all
(measured: zero notifications in 75 s on a file with real errors, with the client
capability advertised, while a pull answered in 0.8 s), so the push wording would
have left a demonstrably working server permanently unpromotable. What the rule
is for is evidence from a real binary, not a particular notification.

Real-binary validation was exercised on macOS only until 2026-08-21, when **all
nine adapters** were run against real binaries on Linux (CachyOS/Arch, kernel
7.1.8, x86_64, Go 1.26.5) as part of the #9 hardening pass: `gopls`, `pyright`
1.1.413, `rust-analyzer` 1.97.0, `sourcekit-lsp` (Swift 6.3.3),
`typescript-language-server` 6.0.0 with TypeScript 5.9.3, `zls` 0.16.0,
`vscode-html-language-server` 4.10.0, `jdtls` (on a Temurin 26 runtime) and
`kotlin-lsp` all pass their integration tests there. Windows is not yet
supported.

Three toolchain traps that pass-count as adapter failures on Linux, all worth
checking before filing a bug:

- **`npm i -g typescript` now installs TypeScript 7**, the Go-native rewrite,
  which ships no `tsserver`. `typescript-language-server` then fails to
  initialize with "Could not find a valid TypeScript installation", and its
  integration test skips. Install `typescript@5` for the tsserver the language
  server drives.
- **`rust-analyzer` on PATH may be the rustup shim**, which is present even when
  the component is not installed and exits with "Unknown binary". Run
  `rustup component add rust-analyzer`. The integration test probes `--version`
  for exactly this reason rather than trusting `LookPath`.
- **The Kotlin fixture needs a JVM target it can actually compile.** Its Gradle
  project pins `kotlin("jvm") version "2.2.20"` and `jvmToolchain(21)`, and both
  are load-bearing on a modern JDK. On JDK 26 the previous fixture (2.1.0, no
  toolchain) failed with *"Inconsistent JVM-target compatibility"* — `compileJava`
  inherits the host JDK while the Kotlin plugin caps `jvmTarget` at 23 — and
  merely adding the toolchain then failed with *"Internal compiler error"*,
  because 2.1.0 cannot run on 26. Gradle auto-provisions the pinned toolchain, so
  it does not have to be installed.

Current status of every shipped adapter (details in the *Adapter reference*
below):

| Adapter | Language | Status |
|---|---|---|
| `gopls` | Go | **Validated** — mock-transport unit tests + real-binary integration; `client/registerCapability` answered, `workspace/didChangeWatchedFiles` confirmed. gopls v0.25 debounces that notification (`watchedFileDelay`, 50 ms) instead of applying it before the next message, so before a pull the adapter opens and closes the file to flush it (`internal/lsp/adapters/gopls/watched_sync.go`); a new adapter whose server defers it the same way needs the same ordering guarantee before its pull. A document left open defeats that flush for every file but the one pulled, so a tool that opens a document for a request closes it again when the call ends (`find_references` does, through `lsp.CloseDocument`, which the flush itself uses too). |
| `pyright` | Python | **Validated** — same coverage as gopls, against the real pyright-langserver binary. |
| `jdtls` | Java | **Validated** — needs *both* `DidChangeWatchedFiles` and `DidOpen` (sent after the server's `ServiceReady`) for reliable diagnostics after external writes. |
| `rust-analyzer` | Rust | **Validated** — cold start loads the sysroot + runs `cargo metadata` (minutes on a large workspace); the topology fallback keeps Rust symbol queries working while it warms. |
| `sourcekit-lsp` | Swift | **Validated** — ships with the Swift toolchain / Xcode. |
| `zls` | Zig | **Validated** — real-binary retest (2026-06-17, zls 0.16) passes both integration tests once the `publishDiagnostics` client capability is advertised. |
| `typescript-language-server` | TypeScript / JavaScript | **Validated** — publishes nothing unless the client advertises `textDocument.publishDiagnostics` (now in `DefaultClientCapabilities`); does not implement pull diagnostics. |
| `kotlin-lsp` | Kotlin | **Validated (pull)** — JetBrains' Kotlin/kotlin-lsp 262.9593.0, 2026-08-11, on a resolvable Gradle project. The only adapter whose server never pushes: diagnostics come from `textDocument/diagnostic`. No Kotlin Multiplatform. |
| `vscode-html-language-server` | HTML | **Validated** — 4.10.0 (vscode-langservers-extracted), Linux, 2026-08-21; both integration tests pass and CI now installs the binary. Capability caveat, unrelated to the tier: no filesystem access — it answers only from documents the client has opened, so a query against an unopened file returns nothing rather than reading it from disk. |

Promote from experimental to validated by getting the integration test (step 6)
green against a real server binary, then updating **all** of: the adapter's
`doc.go` status comment, the status table above, the tier table in `README.md`,
and `adapterCatalogue` in `internal/cli/config_adapters.go` — that last one is
what `plumb config show --adapters` renders, it is the easiest to miss, and
typescript and zig sat there as *experimental* for months after being promoted
everywhere else. `TestAdapterCatalogueTiersMatchTheDocumentedStatus` now pins
it. Record the binary version and the date tested: "validated" with no build
behind it ages into a claim nobody can check.

---

## Step-by-step checklist

### 1. Create the package

```
internal/lsp/adapters/<name>/
```

Use the language name as the directory name (e.g. `rust` for rust-analyzer,
`typescript` for typescript-language-server).

### 2. Write `doc.go`

```go
// Package <name> is the plumb adapter for <binary-name>, the <description>.
//
// Validation status: experimental — unit-tested with mocked transport.
// No integration test against a real <binary-name> binary has run green yet.
// To promote to validated, get the integration test in this package green
// against a real binary and update this comment.
package <name>
```

### 3. Write `adapter.go`

Four things, in this order. Nothing else is required.

```go
package <name>

import (
	"github.com/plumbkit/plumb/internal/lsp"
	"github.com/plumbkit/plumb/internal/lsp/adapters/base"
	"github.com/plumbkit/plumb/internal/lsp/jsonrpc"
	"github.com/plumbkit/plumb/internal/lsp/protocol"
)

// Adapter implements lsp.Client for <binary-name>.
//
// Document the server's workspace model and any quirk a reader would otherwise
// have to rediscover from a wire trace.
//
// Concurrency: all exported methods are safe for concurrent use.
type Adapter struct{ *base.Adapter }

// Compile-time contract check: a mis-signed method fails here, in this package,
// rather than as a confusing error wherever the adapter is used as an lsp.Client.
var _ lsp.Client = (*Adapter)(nil)

// New creates an Adapter wired to conn. The caller must call Initialize before
// any query method.
func New(conn jsonrpc.Caller) *Adapter {
	return &Adapter{Adapter: base.New(conn, "<binary-name>")}
}

// DefaultInitParams returns InitializeParams suitable for <binary-name>.
// rootURI must be a file:// URI pointing to the <server's> workspace root.
func DefaultInitParams(rootURI string) protocol.InitializeParams {
	return protocol.InitializeParams{
		ProcessID:    protocol.ProcessID(),
		ClientInfo:   &protocol.ClientInfo{Name: "plumb", Version: "dev"},
		RootURI:      rootURI,
		Capabilities: protocol.DefaultClientCapabilities(),
	}
}
```

The string passed to `base.New` is the server label — normally the binary name.
It prefixes every error the adapter returns, so it is user-visible and pinned by
`conformance.RunErrorContract`; pick the name an operator would recognise
(`sourcekit-lsp`, not `swift`; `pyright` for `pyright-langserver`) and do not
change it casually.

`DefaultInitParams` is the one genuinely per-server function. Most servers need
no `initializationOptions` at all (rust-analyzer, sourcekit-lsp, zls,
typescript-language-server, vscode-html-language-server, kotlin-lsp
all send none). When a server does need them, declare an unexported options
struct next to it:

```go
// goplsOptions holds gopls-specific initialization options.
// See https://github.com/golang/tools/blob/master/gopls/doc/settings.md
type goplsOptions struct {
	Analyses    map[string]bool `json:"analyses,omitempty"`
	StaticCheck bool            `json:"staticcheck,omitempty"`
}
```

A user-configured `[lsp.<lang>] initialization_options` table replaces these
defaults verbatim (`internal/cli/pool_adapters.go`, `defaultInitParamsFor`), so
keep the adapter's own defaults conservative.

### 4. Shadow only what your server does differently

Every method not shadowed is inherited from the base. When you do shadow one,
call through with `a.Adapter.X(ctx, params)` so the base still does the
transport, the labelling, and the watcher filtering.

**Pre-flight before the base call** (lazy open, swift/zig/html/kotlin):

```go
type Adapter struct {
	*base.Adapter

	// open is held as a NAMED field, never embedded: embedding it would promote
	// Ensure, Hold and Refresh into this adapter's exported surface.
	open *base.OpenTracker
}

func New(conn jsonrpc.Caller) *Adapter {
	b := base.New(conn, "<binary-name>")
	return &Adapter{Adapter: b, open: base.NewOpenTracker(b, "<languageId>")}
}

func (a *Adapter) Hover(ctx context.Context, params protocol.HoverParams) (*protocol.Hover, error) {
	release, err := a.open.Hold(ctx, params.TextDocument.URI)
	if err != nil {
		return nil, err
	}
	defer release()
	return a.Adapter.Hover(ctx, params)
}
```

`<languageId>` is the LSP `languageId` the server expects (`swift`, `zig`,
`html` for the three above) — servers key their parser off it, so a wrong one
compiles and fails silently at runtime rather than at build time.

Pair it with a `DidChangeWatchedFiles` shadow that calls
`a.open.Refresh(ctx, params.Changes)` before delegating — and pass the
**unfiltered** change list: plumb's copy of a document is stale whatever the
server's watcher globs say.

If your server needs exactly the six requests pyright and
typescript-language-server do (`documentSymbol`, `definition`, `references`,
`hover`, `prepareCallHierarchy`, `rename`), do not write the overrides: embed
`*base.LazyAdapter` instead of `*base.Adapter`, built with
`base.NewLazyAdapter(conn, "<binary-name>", languageIDFunc)`, and add the adapter
to the conformance matrix. A server with a different set keeps the pattern above.

**A reply shape the base cannot decode** (union types) — use `base.CallRaw` and
label your own decode failure with `base.Wrap`:

```go
raw, err := base.CallRaw(ctx, a.Adapter, "definition", protocol.MethodDefinition, params)
if err != nil {
	return nil, err
}
locs, err := protocol.DecodeLocations(raw)
if err != nil {
	return nil, base.Wrap(a.Adapter, "definition", err)
}
return locs, nil
```

**An optional capability beyond `lsp.Client`** — declare it here, never on the
base (see the promotion hazard):

```go
func (a *Adapter) SupportsPullDiagnostics() bool {
	caps := a.Capabilities()
	return caps != nil && caps.PullDiagnosticsEnabled()
}

func (a *Adapter) Diagnostic(ctx context.Context, params protocol.DocumentDiagnosticParams) (*protocol.DocumentDiagnosticReport, error) {
	return base.CallPtr[protocol.DocumentDiagnosticReport](ctx, a.Adapter, "diagnostic", protocol.MethodDiagnostic, params)
}
```

If the adapter implements an interface `internal/cli` resolves structurally, add
a compile-time assertion for that too — gopls asserts
`_ lsp.PullInitializer = (*Adapter)(nil)` alongside `_ lsp.Client`.

Pick the helper by return shape: `base.Call[T]` for a value (a `null` reply
still yields a nil slice for a slice `T`), `base.CallPtr[T]` for a pointer to a
decoded struct, `base.CallRaw` for an undecoded reply, `base.Notify` for a
notification, `base.Wrap` for an adapter-side failure that never reached the
transport.

### 5. Write tests

Three harnesses, all in `package <name>_test`. No real binary is needed for any
of them.

**Unit tests** (`adapter_test.go`) — use `internal/lsp/jsonrpc.MockCaller` as the
transport. Do **not** re-test the inherited base methods method-by-method: the
base has its own suite. Test what this adapter adds — its
`DefaultInitParams`, each shadowed method, and any optional capability.
`internal/lsp/adapters/swift/adapter_test.go` is the reference for a lazy-open
adapter.

```go
mock := jsonrpc.NewMockCaller()

// Register a handler that returns a canned response.
mock.HandleOK(protocol.MethodDocumentSymbols, []protocol.DocumentSymbol{ /* … */ })

// Register a handler that returns an error.
mock.HandleErr(protocol.MethodHover, errors.New("not supported"))

// Simulate a server-initiated notification.
_ = mock.Push(protocol.MethodPublishDiagnostics, protocol.PublishDiagnosticsParams{ /* … */ })

// Inspect recorded calls.
calls := mock.Calls() // []jsonrpc.RecordedCall{{Method: "...", Params: ...}, ...}
```

**Protocol conformance** (`conformance_test.go`) — `conformance.RunConformance`
drives the adapter against the deterministic fake server in
`internal/lsp/lsptest`, covering lifecycle, document queries and the
diagnostics round-trip in the mode your server actually uses:

```go
func TestConformance_PushBaseline(t *testing.T) {
	conformance.RunConformance(t,
		func(c jsonrpc.Caller) lsp.Client { return rust.New(c) },
		rust.DefaultInitParams, rustConformanceScenario(t))
}
```

Build the `lsptest.Scenario` around a fixture written to disk with
`conformance.WriteFixture` — a lazy-open adapter reads the document itself, so an
in-memory-only URI fails on a read error before reaching the contract under test.

**Error contract** (`errorcontract_test.go`) — `conformance.RunErrorContract`
drives every `lsp.Client` method against an always-failing transport and asserts
the exact `"<server> <label>: <cause>"` string plus `errors.Is`. These strings
are what plumb surfaces to agents and nothing else pins them:

```go
func TestErrorContract(t *testing.T) {
	conformance.RunErrorContract(t,
		func(c jsonrpc.Caller) lsp.Client { return swift.New(c) },
		swift.DefaultInitParams, "sourcekit-lsp", "main.swift", "print(\"hello\")\n")
}
```

A **lazy-open** adapter adds one more, pinning the `open <uri>` label the
request-label pass deliberately cannot reach:

```go
func TestLazyOpenErrorContract(t *testing.T) {
	conformance.RunLazyOpenErrorContract(t,
		func(c jsonrpc.Caller) lsp.Client { return swift.New(c) },
		"sourcekit-lsp", "absent.swift")
}
```

Call it from the lazy-open adapters and nowhere else: the per-adapter call is
what makes an adapter's participation visible at its own call site.

**Two shared guard tables also need a row.** Each hard-gates on its own row
count, so a partial edit — the row without the gate bump, or the bump without
the row — fails with a directive message. Skipping a table entirely does NOT
fail on its own: a row-count gate cannot see a package it was never told
about. The row is not optional paperwork — it is the only thing pinning your
adapter's optional capability surface (and, for lazy-open adapters, its
didOpen matrix) against future drift:

- `internal/lsp/conformance/optional_interfaces_test.go` — add a case to
  `TestAdapters_OptionalInterfaceSurface` stating which optional pull surfaces
  the adapter exposes, and bump the gate (`if want := 9; len(cases) != want`,
  ~line 90). Every adapter goes here, whether or not it has any capability.
- `internal/lsp/conformance/lazyopen_guard_test.go` — **lazy-open adapters
  only**: add a row to `lazyOpenAdapters` with the adapter's `languageId` and
  its fixture document, state its expected `didOpen` count in every row of
  `lazyOpenMethods`, and bump the gate (`if want := 3; len(adapters) != want`,
  ~line 86).

### 6. Add integration tests

Put them in `integration_test.go`, gated with `//go:build integration` so they
are excluded from the default `go test ./...` run:

```go
//go:build integration

package rust_test
```

The test should:

1. Check the binary is on PATH and usable; skip if not. Prefer probing
   `--version` over a bare `exec.LookPath` — `requireRustAnalyzer` in
   `internal/lsp/adapters/rust/integration_test.go` explains why (a rustup shim
   is on PATH even when the component is absent).
2. Spawn the binary via `exec.Command` and pipe stdin/stdout into
   `jsonrpc.NewConn`.
3. Wrap the conn in the adapter, `Initialize` + `Initialized`.
4. Assert `DocumentSymbols` against a file in the language's fixture. Fixtures
   live at the **repo root** — `testdata/<lang>-fixture/`, not a package-local
   `testdata/`; there is none anywhere under `internal/lsp/adapters/`. Reach it
   with the per-package `repoRoot(t)` helper, which walks up to `go.mod`:
   `filepath.Join(repoRoot(t), "testdata", "<lang>-fixture")` — see
   `internal/lsp/adapters/rust/integration_test.go`. Copy the fixture into a
   temp workspace first if the test mutates it, so a run cannot dirty
   `testdata/`.

   **Unless a checked-in fixture cannot be made real.** Kotlin has no
   `testdata/kotlin-fixture/`: kotlin-lsp derives its classpath from the build,
   so the fixture has to be a project that actually *resolves*, and making that
   work offline would mean vendoring the Kotlin compiler plugin and stdlib. It
   generates the project at test time and **skips** when the build tool is
   missing or the build fails — see `gradleFixture` in
   `internal/lsp/adapters/kotlin/integration_test.go`. Prefer a checked-in
   fixture; reach for this only when "real enough to resolve" and "small enough
   to commit" genuinely conflict, and skip rather than fail, because a negative
   result against an unresolved classpath proves nothing.
5. Assert the diagnostics round-trip. **This is the promotion gate** (see the
   rule in *Validation levels* above and in
   `.claude/skills/add-lsp-adapter/SKILL.md`). Write the external change, send
   `DidChangeWatchedFiles` + `DidOpen`, then complete it by whichever model the
   server advertises: wait for `publishDiagnostics`, or call
   `textDocument/diagnostic` and assert real items back (see
   `internal/lsp/adapters/kotlin/integration_test.go`). Gate a pull assertion on
   `SupportsPullDiagnostics` so a server that stops advertising it fails loudly
   rather than silently taking the other path.

   Poll; do not sample once. A server whose workspace has not finished resolving
   answers a pull instantly with zero items, which is indistinguishable from
   "no errors" — and a fixture whose build never resolved does the same thing
   forever.

```sh
go test -tags integration ./internal/lsp/adapters/<name>/...
```

### 7. Register the adapter

Four places, all mechanical — on top of the two shared guard tables in step 5:

- `internal/langsupport/langsupport.go` — add a `Language` row with the
  extensions and the `LSPAdapter` binary name. This is the single source of
  truth for extension → language routing (`langsupport.ByPath`).
- `internal/cli/pool_adapters.go` — add a case to `newAdapter` (constructor) and
  to `adapterInitParams` (`DefaultInitParams`).
- `internal/cli/conn_attach_language.go` — add a case to `adapterForLanguage`
  for the display name.
- `internal/arch/layers.go` — add the package to the transport layer
  (`LayerTransport`, alongside the existing `internal/lsp/adapters/*` entries).
  `TestEveryPackageHasALayer` fails until you do, and the layering violations
  cascade into `TestFoundationIsSelfContained`.

If the tree-sitter language name differs from the config LSP key, fold it in
`normaliseLangName` (`internal/cli/pool_detect.go`) — that is how the
`tsx`/`jsx`/`javascript` dialects fold onto the `typescript` adapter.

> **New language vs new server.** The list above assumes the *language* is new
> to the tree. A new `Language` row also trips two more gates:
> `TestLanguageAndClientSourceCountsPinned`
> (`internal/cli/doc_counts_test.go`) — bump `wantLanguages` and update the
> language counts in `README.md` and `site/index.html` per that test's
> directive — and `TestBuildExtractorsCoversRegistry`
> (`internal/cli/topology_pool_test.go`), which needs a tree-sitter extractor
> entry (`extractorCtors`) for the language; without a grammar for it in the
> tree that gate is not mechanical. If the language already HAS a `Language`
> row (an existing language gaining its first server), edit that row's
> `LSPAdapter` field instead of adding a duplicate.

> **Primary vs secondary.** A workspace root may bind several language servers at
> once (e.g. Go + HTML). Routing keys the pool by `(root, language)` and sends
> each file to the server that owns its extension. An adapter needs nothing extra
> to work as a *secondary* in a root whose primary is another language: it starts
> lazily the first time a file of its language is touched.

### 8. Add the config defaults

Add an `LSPConfig` entry to `internal/config/config_defaults.go`:

```go
"rust": {
	Command:     "rust-analyzer",
	Args:        []string{},
	RootMarkers: []string{"Cargo.toml"},
	Enabled:     true,
},
```

Every language is enabled by default and activates automatically when its server
binary is on PATH; `enabled = false` is the knob a user reaches for to exclude
one. Use `WeakRootMarkers` for promiscuous markers that must not identify the
language of an *ancestor* directory (`package.json`, `index.html`).

### 9. Document it

Add a row to the adapter reference below and to the validation table above
("## Validation levels"), describing any server-specific behaviour: workspace
model, sync requirements, cold-start cost, and any per-document quirk that
forced a shadowed method.

---

## Adapter reference

### gopls (Go)

- **Binary**: `gopls` — install with `go install golang.org/x/tools/gopls@latest`
- **Status**: validated — integration tests in `internal/lsp/adapters/gopls/`
- **Workspace model**: requires `rootUri` pointing to the module root (the
  directory containing `go.mod`); `go.work` is also a strong root marker, since
  it mounts a multi-module workspace whose modules may live in subdirectories.
- **Init options**: `analyses` (`unusedresult`, `unusedparams`) on by default,
  `staticcheck` off, `diagnosticsDelay = "0s"` (gopls's 1s default held each
  post-write diagnostics pass back by 1.4-1.7s); `pullDiagnostics` is
  set only under a forced pull mode.
- **Adapter-specific surface**: the only `lsp.PullInitializer` in the tree
  (`EnablePullDiagnostics`), plus `SupportsPullDiagnostics`, `Diagnostic` and
  `WorkspaceDiagnostic`. `Diagnostic` normalises a gopls v0.23 wire quirk (a
  clean full report arrives with no `kind`).
- **Notifications**: emits `textDocument/publishDiagnostics` after each document
  change; plumb's cache invalidator uses this to evict stale entries.

### pyright (Python)

- **Binary**: `pyright-langserver` — install with `npm install -g pyright`
- **Status**: validated — integration tests in `internal/lsp/adapters/pyright/`
- **Root markers**: `pyproject.toml`, `setup.py`, `pyrightconfig.json`.
- **Workspace model**: requires `rootUri` pointing to the Python project root.
  Reads configuration from `pyrightconfig.json` or `pyproject.toml` if present.
- **Init options**: `pythonVersion: "3.12"`, `typeCheckingMode: "basic"`.
- **Sync**: pyright requires full-document sync (`SyncFull`); the base sends the
  complete text in every `DidChange`, so nothing adapter-specific is needed.
- **Adapter-specific surface**: **lazy open** through `base.LazyAdapter`.
  pyright answers `documentSymbol`, `definition`, `references`, `hover`,
  `prepareCallHierarchy` and `rename` for a document that is not open with
  nothing (no symbols, no locations, an empty edit), so the adapter opens it for
  those six and holds it for the request. `prepareRename` and the type hierarchy
  are forwarded as they are.
- **Notifications**: emits `textDocument/publishDiagnostics`.

### jdtls (Java)

- **Binary**: `jdtls` — install jdtls and ensure it is on PATH. Requires Java 21 or later.
  macOS: `brew install jdtls`. SDKMAN: `sdk install java 21-tem`.
  Other platforms: download from https://download.eclipse.org/jdtls/ (`milestones/`
  for stable builds, `snapshots/jdt-language-server-latest.tar.gz` for the rolling
  latest). The GitHub repo does not publish language-server tarballs as releases.
- **Binary name on non-Homebrew installs**: the compiled default is
  `command = "jdtls"`. A manual install may ship the launcher under a different
  name or only as a script — `jdtls.sh` (Linux), `jdtls.bat`/`jdtls.exe`
  (Windows), or an absolute path inside the extracted tarball. Point plumb at it
  with a `command` override:
  ```toml
  [lsp.java]
  command = "/opt/jdtls/bin/jdtls"   # or "jdtls.bat" on Windows
  ```
- **Status**: validated — unit-tested with mocked transport and integration-tested
  against a real jdtls binary in `internal/lsp/adapters/jdtls/` (gated with
  `//go:build integration`).
- **Root markers**: `pom.xml`, `build.gradle`, `build.gradle.kts`, `.classpath`
- **Workspace model**: requires `rootUri` pointing to the project root (where
  `pom.xml` or `build.gradle` lives). Unlike gopls and pyright, jdtls also
  requires a `-data <dir>` process argument pointing to an Eclipse workspace
  storage directory. Plumb computes a per-workspace data directory automatically
  at `~/.cache/plumb/jdtls-data/<root-hash>` — this is handled in
  `internal/cli/pool_adapters.go argsFor`; no manual configuration is needed.
- **Init options**: `settings.java.home` is populated from `$JAVA_HOME` when
  set; otherwise jdtls uses its own JDK detection. Leave `JAVA_HOME` unset to
  let jdtls discover the JDK (recommended with SDKMAN).
- **Diagnostics**: jdtls publishes `textDocument/publishDiagnostics` for open
  documents. Unlike gopls and pyright, `DidChangeWatchedFiles` alone updates
  the project model but does not reliably trigger immediate diagnostics — a
  subsequent `DidOpen` is needed to request analysis of a specific file.
- **Notifications**: sends `client/registerCapability` during init to register
  file-watcher patterns. The base answers `null` (OK) so jdtls's project model
  stays consistent with on-disk state.
- **Cold-start warning**: jdtls starts a JVM and loads Eclipse plugins on first
  run. Initial startup can take 30–60 seconds. Subsequent runs within the same
  daemon lifetime are fast because the JVM stays alive.
- **Resource budget**: jdtls is heavyweight (~0.8–1.5 GB RSS per project), so the
  pool reclaims idle JVMs. After `[lsp.java] idle_timeout` (default 20 m) without
  a tool call, the server is *hibernated* — its process is stopped while the warm
  cache is kept, and the next tool call restarts it transparently. `max_workspaces`
  (default 2) caps concurrent Java JVMs, hibernating the least-recently-used one
  before starting another. Inspect live servers with `plumb debug lsp` (state,
  PID, RSS, idle time); stale `jdtls-data` dirs are pruned after 30 days unused.
  Both knobs are read at pool construction — change them and restart the daemon.

### rust-analyzer (Rust)

- **Binary**: `rust-analyzer` — install with `rustup component add rust-analyzer`
  (the rustup proxy at `~/.cargo/bin/rust-analyzer` dispatches to the toolchain
  component; a bare proxy without the component installed errors).
- **Status**: validated — integration tests in `internal/lsp/adapters/rust/`
  (repo-root `testdata/rust-fixture/`).
- **Root markers**: `Cargo.toml`.
- **Workspace model**: requires `rootUri` pointing at the Cargo workspace root
  (the directory containing `Cargo.toml`). Reads configuration from
  `rust-analyzer.toml` and the Cargo manifest.
- **Init options**: none — rust-analyzer reads its configuration from the
  workspace, so `DefaultInitParams` sends no `initializationOptions`.
- **Adapter-specific surface**: none. This is the minimal adapter: 46 lines,
  every `lsp.Client` method inherited from `base.Adapter`.
- **Notifications**: emits `textDocument/publishDiagnostics`. Syntax errors are
  reported from rust-analyzer's own front end (no `cargo check` needed); the
  slower `cargo check` flycheck supplies type/borrow diagnostics.
- **Cold-start warning**: rust-analyzer loads the sysroot and runs
  `cargo metadata` on first attach. On a large workspace this can take
  **minutes** — the canonical "unavailability" case the structural (tree-sitter)
  layer covers while the server warms. The adapter tolerates a long `initialize`
  by not imposing its own deadline on the handshake.

### sourcekit-lsp (Swift)

- **Binary**: `sourcekit-lsp` — ships with the Swift toolchain (Xcode or a
  standalone swift.org toolchain). On macOS it lives at `/usr/bin/sourcekit-lsp`.
- **Status**: validated — integration tests in `internal/lsp/adapters/swift/`
  (repo-root `testdata/swift-fixture/`, a SwiftPM package).
- **Root markers**: `Package.swift`, `*.xcodeproj`, `*.xcworkspace` (the last two
  glob-matched, for Xcode-app projects with no SwiftPM manifest).
- **Workspace model**: requires `rootUri` pointing at the SwiftPM package root.
  sourcekit-lsp derives per-file compiler arguments from the package build plan;
  for Xcode projects it can use a build-server `compile_commands.json` instead.
- **Init options**: none — `DefaultInitParams` sends no `initializationOptions`.
- **Adapter-specific surface**: **lazy open**. sourcekit-lsp replies
  `-32001 "No language service for <uri> found"` for an unopened document, so
  `DocumentSymbols`, `Definition`, `References`, `Hover`, `PrepareRename`,
  `Rename`, `PrepareCallHierarchy` and `PrepareTypeHierarchy` each
  `open.Hold` the document for the request. `Rename` is included deliberately — a caller may invoke it
  without a preceding `PrepareRename` (zls, by contrast, does not need it).
  `Definition` also decodes the `Location | Location[] | LocationLink[] | null`
  union over `base.CallRaw`.
- **Notifications**: emits `textDocument/publishDiagnostics`. Syntax errors are
  reported from the Swift front end once a file is opened.

### zls (Zig)

- **Binary**: `zls` — install from https://github.com/zigtools/zls (or
  `brew install zls`).
- **Status**: validated (promoted 2026-06-17) — unit-tested with a mocked
  transport, and the integration test (`internal/lsp/adapters/zig/`, repo-root
  `testdata/zig-fixture/`) runs green against a real zls 0.16: document-symbol
  extraction plus the `DidChangeWatchedFiles`+`DidOpen` → `publishDiagnostics`
  round-trip both pass, once plumb advertised the `textDocument.publishDiagnostics`
  client capability (the earlier "zls is pull-only" hypothesis was wrong).
- **Root markers**: `build.zig`, `build.zig.zon`.
- **Workspace model**: requires `rootUri` pointing at the project root (the
  directory containing `build.zig`); zls resolves the build graph from it.
- **Init options**: none by default. Real compile/semantic diagnostics need
  build-on-save, which a user opts into via `[lsp.zig] initialization_options`
  (e.g. `enable_build_on_save`); without it zls surfaces only its ast-check
  syntax diagnostics.
- **Adapter-specific surface**: **lazy open** (an unopened file resolves to
  nothing), a `Definition` union decode, and the optional document-pull surface.
  zls does not implement `prepareCallHierarchy`; `call_hierarchy` for Zig falls
  back to the topology call graph.
- **Notifications**: emits `textDocument/publishDiagnostics`.
- **Maintenance note**: Zig is pre-1.0; `zls` and `tree-sitter-zig` track the
  language version, so this adapter (and the tree-sitter Zig extractor) are an
  ongoing maintenance surface.

### typescript-language-server (TypeScript / JavaScript)

- **Binary**: `typescript-language-server` — install with
  `npm install -g typescript-language-server typescript`.
- **Status**: validated (promoted 2026-06-16) — unit-tested with a mocked
  transport, and the integration test (`internal/lsp/adapters/typescript/`,
  repo-root `testdata/typescript-fixture/`) runs green against a real
  typescript-language-server 5.3.0. It publishes nothing unless the client
  advertises `textDocument.publishDiagnostics` — it does not implement pull
  diagnostics despite the earlier assumption.
- **Root markers**: `tsconfig.json`, `jsconfig.json`; `package.json` is a *weak*
  marker.
- **Serves both languages**: this one server provides the semantic GPS for
  TypeScript *and* JavaScript, so both the `typescript` and `javascript`
  `langsupport` rows name it. A JS-only project (just `package.json`) resolves to
  the `typescript` daemon language and is served fine.
- **Workspace model**: requires `rootUri` at the project root; drives `tsserver`
  underneath.
- **Init options**: none — `DefaultInitParams` sends no `initializationOptions`.
- **Adapter-specific surface**: the optional document-pull surface
  (`SupportsPullDiagnostics` + `Diagnostic`), declared in the adapter's own
  package. In practice the server advertises no `diagnosticProvider` and answers
  `-32601`, so the capability check keeps it on the push path.
- **Lazy open**: the same six requests as pyright (`documentSymbol`,
  `definition`, `references`, `hover`, `prepareCallHierarchy`, `rename`) answer
  nothing for a document that is not open, so the adapter embeds
  `base.LazyAdapter`, with the `languageId` worked out from each file's
  extension (`typescript`, `typescriptreact`, `javascript`, `javascriptreact`).
- **Notifications**: emits `textDocument/publishDiagnostics`.
- **Package-name note**: the adapter package is `typescript`, which collides by
  name (not import path) with the topology `typescript` *extractor* package; the
  daemon imports the adapter aliased as `tsls` in `internal/cli/pool_adapters.go`.

### kotlin-lsp (Kotlin)

- **Binary**: `kotlin-lsp` — JetBrains' Kotlin/kotlin-lsp (Apache 2.0), built on
  the IntelliJ platform. Install with `brew install --cask kotlin-lsp`
  (JetBrains also publish `JetBrains/utils`; both resolve to the same CDN
  artifact). **1.3 GB installed.**
  **macOS — always run
  `xattr -dr com.apple.quarantine /opt/homebrew/Caskroom/kotlin-lsp` after
  installing.** The downloaded binary is unsigned and carries
  `com.apple.quarantine`; Gatekeeper DELETES it on first execution and the error
  lies — *"No such file or directory"* for a file that was just there. Observed
  on macOS 27 and not retested per release; stated unconditionally because the
  command is a no-op where it is not needed, and the failure it prevents is one
  nobody debugs quickly.
  `kotlin-lsp` is a deprecated shim that `exec`s `bin/intellij-server` with the
  same arguments and warns on stderr at every start. It stays the configured
  default because it is the only PATH-portable name, but plumb resolves it at
  every spawn to the `bin/intellij-server` beside the shim (or `intellij-server`
  on PATH once the shim is gone), so the shim never runs. To run the shim itself
  (say, a copy edited to export `JAVA_HOME`), set `[lsp.kotlin] command` to its
  absolute path, which plumb launches as given.
- **Status**: **validated (pull)** — kotlin-lsp 262.9593.0, 2026-08-11,
  macOS/arm64. `TestIntegration_DocumentSymbols` and
  `TestIntegration_PullDiagnostics` both run green against the real binary on a
  resolvable Gradle project (Gradle 8.13, Kotlin 2.1.0).
- **Args**: `--stdio`, plus a per-root `--system-path <dir>` appended by
  `internal/cli/pool_adapters.go argsFor` (the same mechanism as jdtls's `-data`)
  and pruned by the pool janitor. **`--stdio` is mandatory**: the server defaults
  to a TCP socket on `127.0.0.1:9999` and **ignores unknown flags silently**, so
  a wrong invocation presents as a hang, not an error.
- **Root markers**: `settings.gradle.kts`, `build.gradle.kts`. ⚠️ `build.gradle.kts`
  is **also one of Java's**, and marker matching resolves a contested directory
  by language order — alphabetical — so **`java` wins, and a Kotlin Gradle
  project's workspace primary is jdtls**. Per-file routing is unaffected (a
  `.kt` file reaches this adapter by extension whatever owns the root), but
  URI-less queries (`workspace_symbols`, the hierarchies) go to the primary.
  Force Kotlin with `session_start({"language": "kotlin"})` or
  `[lsp.java] enabled = false`. Deciding a contested root by what the project
  actually contains is tracked separately: a first attempt was withdrawn after
  review showed it misrouted the commonest Kotlin layout
  (`src/main/kotlin/com/example/demo/`) and regressed polyglot Go repos.
  Deliberately NOT widened to `pom.xml` / `build.gradle`: that would contest
  every Java project's root for the sake of the rarer Kotlin-Maven one.
- **Workspace model**: requires `rootUri` at the project root and derives the
  classpath from the build, so a bare directory of `.kt` files resolves nothing.
  Cold `--system-path`, small single-module project, Gradle's dependency cache
  already warm (n=3): `initialize` **1.7–3.8 s**, first real diagnostics
  **5.7–8.0 s** — a stable ~4 s gap, with no rust-analyzer-style multi-minute
  warmup. A cold Gradle cache adds its own network resolve on top. The gap is
  small but not zero, and until it closes a pull returns instantly with zero
  items — indistinguishable from "no errors".
- **Init options**: none — `DefaultInitParams` sends no `initializationOptions`.
- **Adapter-specific surface**: the optional document-pull surface
  (`SupportsPullDiagnostics` + `Diagnostic`), and **lazy open for
  `DocumentSymbols` only** — unopened, the server fails that one method outright
  with *"no stub serializer for kotlin.PACKAGE_DIRECTIVE"*, while `Definition`,
  `References`, `Hover`, `PrepareCallHierarchy` and the pull diagnostics all
  resolve for a document plumb never opened.
- **Diagnostics**: **pull only.** This is the one adapter whose server never
  pushes — zero `publishDiagnostics` in 75 s on a file with two real errors, with
  the client capability advertised, while `textDocument/diagnostic` answered in
  0.8 s with severity, code (`RETURN_TYPE_MISMATCH`), source `"Kotlin"`,
  `relatedInformation` and a FIR diagnostic class in `data`. It advertises
  `diagnosticProvider` with `interFileDependencies: true`,
  `workspaceDiagnostics: false`.
- **Sync**: advertises `textDocumentSync: 2` (Incremental) but **accepts
  plumb's full-document sync** — verified by pushing whole-document changes and
  seeing diagnostics track text that exists only on the wire.
- **Not supported**: **Kotlin Multiplatform** (do not claim it), and
  `textDocument/prepareRename` has no handler despite `renameProvider` being
  advertised (harmless — `rename_symbol` calls `Rename` directly). The bundled
  `java` plugins serve JVM interop and JDK resolution; **jdtls remains the Java
  adapter**.

### vscode-html-language-server (HTML)

- **Binary**: `vscode-html-language-server` — ships with
  `vscode-langservers-extracted` (`npm install -g vscode-langservers-extracted`).
- **Status**: validated — 4.10.0 (vscode-langservers-extracted) passes both
  integration tests (`internal/lsp/adapters/html/`), and CI installs the
  binary (see the status table above).
- **Root markers**: `index.html`, as a *weak* marker only.
- **Workspace model**: the server has **no filesystem access** — it answers only
  from documents the client has opened.
- **Init options**: none — `DefaultInitParams` sends no `initializationOptions`.
- **Adapter-specific surface**: **lazy open** for the per-document queries, plus
  a `DocumentSymbols` union decode (the server answers the legacy
  `SymbolInformation` shape). The rename and hierarchy prepares are *not*
  wrapped: the server answers those from the document it already holds.
- **Coverage**: document symbols, hover, completion, embedded-CSS/JS validation.
  It implements no `workspace/symbol`, call hierarchy, or type hierarchy — those
  forward and return the server's empty/unsupported response, which satisfies
  `lsp.Client` structurally. Its rename is document-local (the server scopes
  renames to matching tag pairs within one document), so a "workspace-wide"
  rename here only ever edits one file. Its
  `documentSymbol` output is noisy and its legacy ranges land at line 1, so HTML
  is flagged `PreferStructuralOutline` and the topology Map remains the better
  HTML outline.

---

## Common pitfalls

**Do not add an exported method to `base.Adapter`.** It is promoted into all nine
adapters and can silently opt them into a capability `internal/cli` resolves
structurally. Declare it in your own package over the `base.Call*` helpers. See
*The promotion hazard* above.

**Do not embed `base.OpenTracker`.** Hold it as a named field. Embedding promotes
`Ensure`, `Hold` and `Refresh` into the adapter's exported surface, the same hazard.

**Do not copy another adapter's ensure-open set.** Which methods need the
document open first differs per server, and getting it wrong shows up as an
empty result or a `-32001`, not as a test failure in the adapter you copied.

**Root markers vs. root URI**: Many language servers expect `rootUri` to be the
workspace root (where the manifest file lives), not an arbitrary subdirectory.
Use `RootMarkers` for markers that identify the language, `WeakRootMarkers` for
promiscuous ones that must not claim an ancestor directory.

**Full vs. incremental sync**: plumb sends full-document changes for every
adapter (`base.Adapter.DidChange`). Check
`ServerCapabilities.TextDocumentSync` after `Initialize` if you need to know what
the server negotiated, but do not send incremental diffs.

**BoolOrOptions capabilities**: LSP capability fields can be `true` (boolean) or
a detailed options object. `protocol.BoolOrOptions` handles both; the field is a
pointer, so check `caps.HoverProvider != nil && caps.HoverProvider.Enabled`.

**Handler registration is not yours to do.** `base.New` installs both the
notification handler and the server-request handler before any LSP method can
run. There is no `SetRequestHandler` call to forget — and no way to add one, as
the handler methods are unexported.

**Test binary path (macOS + Airlock Digital)**: On macOS with Airlock Digital,
`go test` compiles test binaries to a temp directory that is blocked.  Run
tests with `GOTMPDIR=$(pwd)/.testcache go test ./...`.  The Makefile `test`
and `test-race` targets already set this.
