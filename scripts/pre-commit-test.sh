#!/bin/sh
# pre-commit-test.sh — run scripts/pre-commit against a stub golangci-lint.
#
# Why: the hook runs on every commit of every agent sharing this checkout, and
# two of its failure modes only show under that sharing (#545):
#
#   - a peer's golangci-lint holding the lock made the hook fail with "parallel
#     golangci-lint is running", failing a commit whose code was fine; and
#   - `run --fix` rewrote files AFTER the commit's content had been chosen, so a
#     commit could pass the hook while the tree it left behind was dirty, and the
#     reformatting drifted into whichever unrelated commit swept it up next.
#
# The stub stands in for golangci-lint (and for go), so this is hermetic and
# fast: it checks the HOOK's behaviour, not the linter's. Each expectation that
# asserts "the tree was not changed" has a control proving the stub WOULD have
# changed it under --fix, so the assertion cannot pass vacuously.
#
# Usage: scripts/pre-commit-test.sh [hook]   (default: scripts/pre-commit)
set -eu

ROOT="$(cd "$(dirname "$0")/.." && pwd)"
HOOK="$(cd "$(dirname "${1:-$ROOT/scripts/pre-commit}")" && pwd)/$(basename "${1:-$ROOT/scripts/pre-commit}")"

work="$(mktemp -d "${TMPDIR:-/tmp}/pre-commit-test.XXXXXX")"
trap 'rm -rf "$work"' EXIT INT TERM

# ── stubs ────────────────────────────────────────────────────────────────────
mkdir -p "$work/bin"
cat >"$work/bin/go" <<'EOF'
#!/bin/sh
# `go list` answers for buildability filtering; a tagonly directory has no
# default-build files, so it prints nothing for that target.
case "${1:-}" in
list)
	case "$*" in *tagonly*) exit 0 ;; esac
	echo ok
	;;
esac
exit 0
EOF
# STUB_PEER: another golangci-lint holds the lock (refused unless the caller
# passes --allow-parallel-runners). STUB_UNFORMATTED: a.go is not formatted
# (--fix rewrites it; a check reports it). STUB_LINTFAIL: an ordinary finding.
cat >"$work/bin/golangci-lint" <<'EOF'
#!/bin/sh
printf '%s\n' "$*" >>"$STUB_LOG"
case "${1:-}" in
--version) echo "golangci-lint has version ${STUB_VERSION:-2.14.0} built with go1.27.1"; exit 0 ;;
run) ;;
*) exit 0 ;;
esac
fix= par=
for a in "$@"; do
	[ "$a" = "--fix" ] && fix=1
	[ "$a" = "--allow-parallel-runners" ] && par=1
done
if [ -n "${STUB_PEER:-}" ] && [ -z "$par" ]; then
	echo 'level=error msg="Running error: parallel golangci-lint is running"'
	exit 5
fi
if [ -n "${STUB_UNFORMATTED:-}" ]; then
	if [ -n "$fix" ]; then
		printf 'package p\n\nfunc F() {}\n' >a.go
		exit 0
	fi
	echo 'a.go:3:1: File is not properly formatted (gofumpt)'
	echo '1 issues:'
	exit 1
fi
if [ -n "${STUB_LINTFAIL:-}" ]; then
	echo 'b.go:7:2: ineffectual assignment to err (ineffassign)'
	exit 1
fi
exit 0
EOF
chmod +x "$work/bin/go" "$work/bin/golangci-lint"

# ── a throwaway repository the hook runs in ─────────────────────────────────
repo="$work/repo"
mkdir -p "$repo/scripts"
for s in check-file-size.sh check-agents-brief.sh check-changelog-headings.sh; do
	printf '#!/bin/sh\nexit 0\n' >"$repo/scripts/$s"
	chmod +x "$repo/scripts/$s"
done
UNFORMATTED='package p

func  F() {}
'

total=0
failed=0
fail() {
	failed=$((failed + 1))
	echo "FAIL: $1" >&2
	[ -n "${2:-}" ] && printf '%s\n' "$2" | sed 's/^/    /' >&2
	return 0
}

# run_hook <env assignments...>: runs the hook in a fresh a.go; sets rc/out.
run_hook() {
	printf '%s' "$UNFORMATTED" >"$repo/a.go"
	: >"$work/log"
	set +e
	out="$(cd "$repo" && env PATH="$work/bin:$PATH" STUB_LOG="$work/log" "$@" sh "$HOOK" 2>&1)"
	rc=$?
	set -e
}

unchanged() { [ "$(cat "$repo/a.go")" = "$(printf '%s' "$UNFORMATTED")" ]; }

echo "pre-commit-test: $HOOK"

# 1. A peer's lint holding the lock must not fail this commit.
total=$((total + 1))
run_hook STUB_PEER=1
[ "$rc" -eq 0 ] || fail "a peer's golangci-lint made the hook fail (rc=$rc)" "$out"

# 2. Unformatted code FAILS the commit, names the file and the fix, and leaves
#    the tree exactly as it was.
total=$((total + 1))
run_hook STUB_UNFORMATTED=1
[ "$rc" -ne 0 ] || fail "an unformatted file passed the hook" "$out"
unchanged || fail "the hook rewrote a.go instead of failing" "$(cat "$repo/a.go")"
printf '%s' "$out" | grep -q 'not formatted' || fail "the hook did not say the failure is formatting" "$out"
printf '%s' "$out" | grep -q '^  a\.go$' || fail "the hook did not list a.go as unformatted" "$out"
printf '%s' "$out" | grep -q 'golangci-lint run --fix' || fail "the hook did not say how to fix it" "$out"

# 2c. Control for 2: the stub really does rewrite a.go under --fix, so the
#     unchanged() assertion above can fail.
total=$((total + 1))
printf '%s' "$UNFORMATTED" >"$repo/a.go"
(cd "$repo" && PATH="$work/bin:$PATH" STUB_LOG="$work/log" STUB_UNFORMATTED=1 golangci-lint run --fix ./...)
if unchanged; then fail "control: the stub's --fix did not change a.go, so check 2 is vacuous"; fi

# 3. A clean run passes the lock-sharing flag and never asks for a rewrite.
total=$((total + 1))
run_hook
[ "$rc" -eq 0 ] || fail "a clean tree failed the hook (rc=$rc)" "$out"
grep -q -- '^run .*--allow-parallel-runners' "$work/log" || fail "golangci-lint run was not given --allow-parallel-runners" "$(cat "$work/log")"
if grep -q -- '--fix' "$work/log"; then fail "the hook asked golangci-lint to rewrite files" "$(cat "$work/log")"; fi

# 4. An ordinary lint finding still fails, and is not mislabelled as formatting.
total=$((total + 1))
run_hook STUB_LINTFAIL=1
[ "$rc" -ne 0 ] || fail "a lint finding passed the hook" "$out"
printf '%s' "$out" | grep -q 'ineffassign' || fail "the lint finding was not shown" "$out"
if printf '%s' "$out" | grep -q 'not formatted'; then fail "a non-formatting finding was reported as formatting" "$out"; fi

# 5. With a CI pin, a mismatched golangci-lint first on PATH gives way to a
#    matching one in $GOBIN (the daemon's PATH found a package
#    manager's newer linter, which failed commits through the git tool on
#    findings in files they never touched). HOME and GOPATH are throwaway so
#    the developer's own ~/go/bin cannot answer for the stub.
mkdir -p "$repo/.github/workflows" "$work/gobin" "$work/home" "$work/gopath"
printf 'env:\n  GOLANGCI_LINT_VERSION: v2.14.0\n' >"$repo/.github/workflows/ci.yml"
printf '#!/bin/sh\necho "gobin $*" >>"%s/who"\nSTUB_VERSION=${GOBIN_STUB_VERSION:-2.14.0} exec "%s/bin/golangci-lint" "$@"\n' "$work" "$work" >"$work/gobin/golangci-lint"
chmod +x "$work/gobin/golangci-lint"
pinned_env="HOME=$work/home GOPATH=$work/gopath GOBIN=$work/gobin STUB_VERSION=2.15.0"

total=$((total + 1))
: >"$work/who"
# shellcheck disable=SC2086 # pinned_env is word-split on purpose
run_hook $pinned_env
[ "$rc" -eq 0 ] || fail "the hook failed with a matching linter in GOBIN (rc=$rc)" "$out"
grep -q '^gobin run ' "$work/who" ||
	fail "the GOBIN linter matching the pin was not the one run" "$(cat "$work/who")"
if printf '%s' "$out" | grep -q 'does not match the CI pin'; then fail "a mismatch was reported although a matching linter was used" "$out"; fi

# 5c. Control: when the GOBIN copy does not match either, the PATH linter is
#     kept and the mismatch is reported, so check 5 cannot pass by always
#     preferring GOBIN.
total=$((total + 1))
: >"$work/who"
# shellcheck disable=SC2086
run_hook $pinned_env GOBIN_STUB_VERSION=2.13.0
grep -q '^gobin run ' "$work/who" && fail "control: GOBIN ran lint although it does not match the pin" "$(cat "$work/who")"
printf '%s' "$out" | grep -q 'does not match the CI pin' || fail "control: the mismatch was not reported" "$out"
rm -rf "$repo/.github"

# ── scoped linting and tagged files ─────────────────────────────────────────
# A commit lints the packages it stages, not the whole repository; the full
# sweep is `make verify`. These cases drive a real index in the throwaway repo —
# the cases above rely on the fallback that a stage which cannot be read lints
# ./... (their repo is not a git repository).
gitc() { (cd "$repo" && git "$@" >/dev/null 2>&1); }
gitc init -q
gitc config user.email t@example.com
gitc config user.name T
mkdir -p "$repo/sub"
printf 'package sub\n\nfunc F() {}\n' >"$repo/sub/b.go"

# 6. A one-package stage lints that package, not the repository.
total=$((total + 1))
gitc add sub/b.go
run_hook
[ "$rc" -eq 0 ] || fail "a clean staged Go file failed the hook (rc=$rc)" "$out"
grep -q -- '^run .*--allow-parallel-runners ./sub$' "$work/log" || fail "the hook did not lint only the staged package's directory" "$(cat "$work/log")"
if grep -q -- '^run .*\./\.\.\.' "$work/log"; then fail "a one-package stage still linted the whole repository" "$(cat "$work/log")"; fi

# 6c. Control: a stage with no Go file falls back to the full lint, so check 6
#     cannot pass by always narrowing.
total=$((total + 1))
gitc rm -r --cached -q . || true
printf 'docs\n' >"$repo/README.md"
gitc add README.md
run_hook
[ "$rc" -eq 0 ] || fail "a non-Go stage failed the hook (rc=$rc)" "$out"
grep -q -- '^run .*\./\.\.\.' "$work/log" || fail "a stage with no Go file did not fall back to the full lint" "$(cat "$work/log")"

# 7. A module file can change every package's build: full lint.
total=$((total + 1))
printf 'module example.com/x\n\ngo 1.22\n' >"$repo/go.mod"
gitc rm -r --cached -q . || true
gitc add go.mod
run_hook
[ "$rc" -eq 0 ] || fail "a go.mod stage failed the hook (rc=$rc)" "$out"
grep -q -- '^run .*\./\.\.\.' "$work/log" || fail "a go.mod stage did not fall back to the full lint" "$(cat "$work/log")"

# 8. A staged build-tagged file gets the tagged sweep, which the plain lint
#    cannot see. Both helper scripts are stubbed, so this checks the wiring only.
total=$((total + 1))
printf '#!/bin/sh\necho stub\n' >"$repo/scripts/build-tags.sh"
printf '#!/bin/sh\necho "tags-run $*" >"%s/tagslog"\n' "$work" >"$repo/scripts/lint-with-retry.sh"
chmod +x "$repo/scripts/build-tags.sh" "$repo/scripts/lint-with-retry.sh"
printf '//go:build integration\n\npackage sub\n' >"$repo/sub/tagged.go"
gitc rm -r --cached -q . || true
gitc add sub/tagged.go
run_hook
[ "$rc" -eq 0 ] || fail "a staged tagged file failed the hook (rc=$rc)" "$out"
grep -q 'tags-run --build-tags=stub' "$work/tagslog" 2>/dev/null || fail "a staged build-tagged file did not run the tagged lint" "$(cat "$work/tagslog" 2>/dev/null)"

# 8c. Control: an untagged Go stage does not run the tagged sweep.
total=$((total + 1))
: >"$work/tagslog"
gitc rm -r --cached -q . || true
gitc add sub/b.go
run_hook
[ "$rc" -eq 0 ] || fail "a clean untagged stage failed the hook (rc=$rc)" "$out"
if [ -s "$work/tagslog" ]; then fail "an untagged stage ran the tagged lint" "$(cat "$work/tagslog")"; fi

# 9. A package two or more directories deep is passed as ONE argument. The first
#    version rebuilt awk's $0 with its default OFS and split `./internal/tools`
#    into `./internal tools`, so every nested staged file failed the commit while
#    a one-level case still passed.
total=$((total + 1))
gitc rm -r --cached -q . || true
mkdir -p "$repo/pkg/deep"
printf 'package deep\n\nfunc F() {}\n' >"$repo/pkg/deep/x.go"
gitc add pkg/deep/x.go
run_hook
[ "$rc" -eq 0 ] || fail "a nested staged package failed the hook (rc=$rc)" "$out"
grep -q -- '^run .*--allow-parallel-runners ./pkg/deep$' "$work/log" || fail "a nested package path was not passed as one argument" "$(cat "$work/log")"
if grep -qE '^run .*--allow-parallel-runners \./pkg deep' "$work/log"; then fail "the nested package path was split into two arguments" "$(cat "$work/log")"; fi

# 10. A package whose only files are behind build tags has nothing for the default
#     build: `golangci-lint` on it fails with "build constraints exclude all Go
#     files", so it must be left to the tagged sweep.
total=$((total + 1))
: >"$work/tagslog"
gitc rm -r --cached -q . || true
mkdir -p "$repo/tagonly"
printf '//go:build integration\n\npackage tagonly\n' >"$repo/tagonly/x.go"
gitc add tagonly/x.go
run_hook
[ "$rc" -eq 0 ] || fail "a tag-only staged package failed the hook (rc=$rc)" "$out"
if grep -q -- '^run .*tagonly' "$work/log"; then fail "the plain lint was given a package the default build excludes" "$(cat "$work/log")"; fi
grep -q 'tags-run --build-tags=stub' "$work/tagslog" 2>/dev/null || fail "a tag-only stage did not run the tagged sweep" "$(cat "$work/tagslog" 2>/dev/null)"

echo "pre-commit-test: $total cases, $failed failed assertion(s)"
[ "$failed" -eq 0 ]
