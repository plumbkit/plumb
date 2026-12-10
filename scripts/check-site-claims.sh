#!/bin/sh
# check-site-claims.sh — fail when site copy's claims drift from the code.
#
# Why: the same three drift classes were fixed twice (the June production
# review, then again in PR #429) before a guard existed. The web ui freshness
# check cannot see them because they are claims-VS-CODE drift, not stale-file
# drift: the site is current, it just says something the code no longer does.
# Greppable pairs, no rendering:
#
#   1. the footer carries the version stamp the site deploy rewrites
#   2. hero languages count vs the extractor-case table
#   3. tool-grid ×N sums vs docs/tools.md and vs the site's own tool stat
#   4. no Validated adapter described as experimental/beta in site copy
#   5. no phantom CLI subcommand in code-context site copy
#   6. counts the page restates in prose (tools, languages, clients, the lean
#      list, the tools behind lsp_query, skills, adapters), each of which must
#      still be found
#
# Runs from make verify, not the pre-commit hook: check 5 shells out to the
# module once, and the hook must stay fast.
set -eu

ROOT="$(cd "$(dirname "$0")/.." && pwd)"
SITE="$ROOT/site/index.html"
fail=0

bail() {
	echo "check-site-claims: FAIL: $1" >&2
	fail=1
}

# 1. Footer stamp. It drifted twice while it was bumped by hand, so the site
# deploy (.github/workflows/pages.yml) now writes the latest release tag into
# it and fails if it cannot. What is checked here is that the markup the
# deploy rewrites is still present: anchored to its wording, with a
# vMAJOR.MINOR.PATCH value, so a stray version in prose cannot stand in.
version=$(tr -d '[:space:]' < "$ROOT/VERSION")
stamp=$(sed -n 's/.*set in Australian English · v\([0-9][0-9]*\.[0-9][0-9]*\.[0-9][0-9]*\)<\/span>.*/\1/p' "$SITE")
if [ -z "$stamp" ]; then
	bail "no footer version stamp (looked for 'set in Australian English · vX.Y.Z</span>', which the site deploy rewrites)"
fi

# 2. Hero languages stat vs the extractor table. Each entry in
# allExtractorCases declares exactly one constructor, so counting
# constructors counts entries.
claimed_langs=$(sed -n 's/.*data-count="\([0-9][0-9]*\)">[0-9]*<\/span><span class="facts__l">languages.*/\1/p' "$SITE")
actual_langs=$(sed -n '/func allExtractorCases/,/^}/p' \
	"$ROOT/internal/topology/extractors/treesitter/all_extractors_test.go" \
	| grep -c 'func() topology.Extractor') || actual_langs=""
if [ -z "$claimed_langs" ]; then
	bail "no languages count found in the hero stats"
elif [ "$claimed_langs" != "$actual_langs" ]; then
	bail "languages stat $claimed_langs != $actual_langs entries in allExtractorCases"
fi

# 3. Tool counts: the hero stat, docs/tools.md, and the tool-grid ×N sums
# must all agree. × appears nowhere else on the page, so the page-wide grep
# is safe. Half-updated pages (grid bumped, stat not) are the drift shape
# that recurred, so the three-way agreement is the point.
docs_tools=$(sed -n 's/.*exposes \*\*\([0-9][0-9]*\)\*\* structured tools.*/\1/p' "$ROOT/docs/tools.md")
site_tools=$(sed -n 's/.*data-count="\([0-9][0-9]*\)">[0-9]*<\/span><span class="facts__l">structured tools.*/\1/p' "$SITE")
grid_sum=$(grep -o '×[0-9][0-9]*' "$SITE" | tr -d '×' | awk '{s+=$1} END {print s+0}')
if [ -z "$docs_tools" ] || [ -z "$site_tools" ]; then
	bail "could not read the tool count from docs/tools.md or the hero stats"
elif [ "$grid_sum" != "$docs_tools" ] || [ "$grid_sum" != "$site_tools" ]; then
	bail "tool-grid ×N sums to $grid_sum; docs/tools.md says $docs_tools, hero stat says $site_tools"
fi

# 4. Tier claims. Every shipped adapter is Validated today
# (docs/adding-an-lsp.md status table); none may be described as
# experimental/beta in site copy. Checked line-scoped: a mention split
# across tags on different lines can slip past, which the release reviewer
# still owns — the guard makes the common case unrepeatable, like
# TestAdapterCatalogueTiersMatchTheDocumentedStatus does for the catalogue.
for adapter in $(sed -n 's/^| `\([a-z0-9-]*\)` *| .* \*\*Validated.*/\1/p' "$ROOT/docs/adding-an-lsp.md"); do
	if grep -i "$adapter" "$SITE" | grep -qiE 'experimental|beta'; then
		bail "site copy describes Validated adapter '$adapter' as experimental/beta"
	fi
done

# 5. Phantom subcommands. Every code-context `plumb <verb>` mention in site
# copy must name a subcommand the binary actually registers. Only mentions
# introduced by <code>, a backtick, or a $ prompt are claims about the CLI;
# prose ("plumb gives agents…") is deliberately out of scope.
# NO_COLOR plus an ANSI strip: cobra's help is colourised on a tty and the
# colour prefixes would otherwise corrupt the command column. GOWORK=off: this
# script only ever asks about the checkout it lives in, and an enclosing
# go.work that lists a different copy of this module (a worktree under the
# plumb-ops superproject) made `go run` refuse, which read as "not buildable".
allowed=$(cd "$ROOT" && GOWORK=off NO_COLOR=1 go run ./cmd/plumb --help 2>/dev/null \
	| sed "s/$(printf '\033')\\[[0-9;]*m//g" \
	| sed -n '/^Available Commands:/,/^$/p' \
	| awk 'NF > 1 && $1 != "Available" {print $1}' | sort -u)
if [ -z "$allowed" ]; then
	bail "could not enumerate subcommands from 'go run ./cmd/plumb --help' — is the module buildable?"
fi
mentions=$(cat "$SITE" "$ROOT"/site/blog/posts/*.md 2>/dev/null \
	| grep -oE '(<code[^>]*>|`|\$) ?plumb [a-z][a-z-]*' \
	| sed 's/.*plumb //' | sort -u) || mentions=""
for verb in $mentions; do
	if ! printf '%s\n' "$allowed" | grep -qx -- "$verb"; then
		bail "site copy references 'plumb $verb' — no such subcommand"
	fi
done

# 6. Restated counts. The page repeats its figures in prose ("62 tools,
# grouped", "All 62 tools", "Nineteen clients", "a lean list of 21", "9
# adapters"), and a review that changed each one by hand found the guard still
# printed OK: only the hero stats were checked. Each restatement is compared
# with the source the hero or the code gives, and each pattern must match at
# least once: a reworded claim ("a lean list: 22", "nine adapters") would
# otherwise slip past a loop with nothing to loop over.
words="zero one two three four five six seven eight nine ten eleven twelve thirteen fourteen fifteen sixteen seventeen eighteen nineteen twenty twenty-one twenty-two twenty-three twenty-four twenty-five"

# restated WHAT WANT ERE — every number ERE finds in the page must be WANT.
restated() {
	got=$(grep -oE "$3" "$SITE" | grep -oE '[0-9]+') || got=""
	if [ -z "$got" ]; then
		bail "no restatement of $1 found (pattern '$3'): reworded? update this check with it"
		return
	fi
	for n in $got; do
		[ "$n" = "$2" ] || bail "site copy restates $1 as $n; the source says $2"
	done
}
# restated_word WHAT WANT ERE — the same for a number spelled out as the first
# word of each match ("eight skills").
restated_word() {
	got=$(grep -oiE "$3" "$SITE" | awk '{print tolower($1)}') || got=""
	if [ -z "$got" ]; then
		bail "no restatement of $1 found (pattern '$3'): reworded? update this check with it"
		return
	fi
	for w in $got; do
		n=$(echo "$words" | awk -v w="$w" '{for (i = 1; i <= NF; i++) if ($i == w) print i - 1}')
		[ "$n" = "$2" ] || bail "site copy says '$w' for $1; the source says $2"
	done
}

# One pattern per phrase: an alternation would let one phrase vanish while the
# others still match.
restated "the tool count (tools, grouped)" "$grid_sum" '[0-9]+ tools, grouped'
restated "the tool count (All N tools)" "$grid_sum" 'All [0-9]+ tools'
restated "the tool count (Not all N)" "$grid_sum" 'Not all [0-9]+'
restated "the languages count" "$actual_langs" '[0-9]+ languages &amp; formats'
site_clients=$(sed -n 's/.*data-count="\([0-9][0-9]*\)">[0-9]*<\/span><span class="facts__l">AI clients.*/\1/p' "$SITE")
chips=$(grep -o '<li class="chip">' "$SITE" | grep -c .) || chips=0
if [ -z "$site_clients" ]; then
	bail "no AI clients count found in the hero stats"
elif [ "$site_clients" != "$chips" ]; then
	bail "AI clients stat $site_clients != $chips client chips"
fi
restated_word "the clients heading" "$chips" '[A-Za-z-]+ clients, one command each'
lean=$(sed -n '/^var LeanTools = map\[string\]bool{/,/^}/p' "$ROOT/internal/tools/profile.go" | grep -c '": *true') || lean=""
restated "the lean list" "$lean" 'lean list of [0-9]+'
hidden=$(sed -n '/^var DefaultHiddenTools = map\[string\]bool{/,/^}/p' "$ROOT/internal/tools/profile.go" | grep -c '": *true') || hidden=""
restated_word "the tools behind lsp_query" "$hidden" '[A-Za-z-]+ rarely used'
skills=$(find "$ROOT/internal/cli/skills" -mindepth 2 -maxdepth 2 -name SKILL.md | grep -c .) || skills=""
restated_word "the skills count" "$skills" '[A-Za-z-]+ skills \(explore'
adapters=$(find "$ROOT/internal/lsp/adapters" -mindepth 1 -maxdepth 1 -type d ! -name base | grep -c .) || adapters=""
restated "the adapter count" "$adapters" '[0-9]+ adapters'
# "Go · Python first-class · seven more validated": the named ones plus the
# rest must be every adapter.
first=$(sed -n 's/.*engines__cov">\([^<]*\) first-class.*/\1/p' "$SITE" | head -1 | awk -F'·' '{print NF}')
if [ -z "$first" ]; then
	bail "no first-class adapter line found (looked for 'engines__cov\">… first-class')"
else
	restated_word "the other validated adapters" "$((adapters - first))" '[A-Za-z-]+ more validated'
fi

if [ "$fail" -ne 0 ]; then
	echo "check-site-claims: site copy has drifted from the code — fix the claims above" >&2
	exit 1
fi
echo "check-site-claims: OK (stamp $version, $claimed_langs languages, $grid_sum tools, $(printf '%s\n' "$mentions" | grep -c . || true) command mentions)"
