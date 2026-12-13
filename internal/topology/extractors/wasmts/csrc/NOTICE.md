# Vendored C sources — provenance

`ts.wasm` (committed in the parent directory) is built from the C sources in this
directory by `make ts-wasm` (see `build.sh`). It bundles:

- **tree-sitter runtime** (the `*.c`/`*.h` at the root of `csrc/` plus `lib.c`) —
  MIT, https://github.com/tree-sitter/tree-sitter
- **tree-sitter-typescript** grammars (`typescript/typescript/` and
  `typescript/tsx/`) — MIT, https://github.com/tree-sitter/tree-sitter-typescript

`swift.wasm` is built from the same tree-sitter runtime plus:

- **tree-sitter-swift** grammar + C external scanner (`swift/`) — the canonical
  alex-pinkus grammar, MIT, https://github.com/alex-pinkus/tree-sitter-swift
  (`parser.c`/`scanner.c` generated from the `0.7.4-with-generated-files` tag,
  `82bb3a533e08`, ABI 14; the `0.7.4` tag itself ships no generated parser).
  Built by `make swift-wasm` (`build-swift.sh`). Rationale: the pure-Go
  gotreesitter Swift path still extracts a different symbol set on a small
  number of real files, so the canonical grammar stays the reference (and, for
  now, the production path). Its two original triggers — `var x: T!` and a `#`
  directive after a statement — are both fixed upstream and are no longer the
  reason.

These were packaged for a WASM build by https://github.com/malivvan/tree-sitter
(MIT, see `LICENSE`); plumb owns the wazero binding (`../runtime.go`) and the
extractor (`../extractor.go`) and does not depend on that module at runtime.

The two `parser.c` files are large generated parse tables and are stored
gzip-compressed (`parser.c.gz`); `build.sh` decompresses them to a temp dir
before invoking `zig cc`. Only `zig` is needed to regenerate `ts.wasm`; building
or running plumb itself needs only Go + wazero.
