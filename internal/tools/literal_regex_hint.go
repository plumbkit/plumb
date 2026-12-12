package tools

import (
	"errors"
	"fmt"
	"regexp"
	"regexp/syntax"
	"strings"
)

// The literal-mode regex nudge, shared by search_in_files, read_file's pattern
// mode, and find_replace.
//
// Every one of those tools defaults to use_regex:false and runs the pattern
// through regexp.QuoteMeta, so "foo\.bar" or "a|b" is matched as literal text.
// The result is a clean, confident wrong answer — the reason this hint exists.
//
// Two tiers, because the hint now fires on a NON-EMPTY result too and a single
// broad detector would then flag ordinary literal searches constantly:
//
//   - STRONG syntax is rare in real source text but standard in a regex, so it
//     is worth flagging whether or not the search matched something.
//   - WEAK syntax — character classes, groups, counted quantifiers, a trailing
//     `$` — is far too common in ordinary code ("args[0]", "func main()",
//     "${VAR}") to flag on a successful search. It is reported only on a
//     ZERO-match result, where the alternative reading is a false "these don't
//     exist". As a one-line HINT that costs nothing, because the answer stays
//     as it was. It must not drive the regex RETRY (regexRetryMatcher): a retry
//     changes the answer, and read as a regex `args[0]` matches `args0`,
//     `foo(bar)` matches `foobar` and `[x]` matches any line with an x.
//
// Deliberately never flagged in either tier: a bare `.`, `+`, `?`, or `*`.

// strongRegexEscapes are backslash escapes that only mean something in a regex.
// `\n`, `\t`, `\\` and `\"` are excluded — they are ordinary string-literal
// escapes that appear constantly in code being searched literally.
var strongRegexEscapes = []string{`\.`, `\d`, `\D`, `\w`, `\W`, `\s`, `\S`, `\b`, `\B`}

// weakQuantifier matches a counted quantifier such as {2} or {1,4}. Requires
// digits so an ordinary brace in code ("{}", "${VAR}") does not qualify.
var weakQuantifier = regexp.MustCompile(`\{\d+(,\d*)?\}`)

// hasSingleBar reports a `|` that is not part of a `||`. Boolean-or is ubiquitous
// in Go, C, JS and shell (`err != nil || retry`), and as a REGEX it means
// something quite different from what such a search asked for — so nudging
// towards use_regex there is not just noisy, it is wrong advice. A lone `|` is
// still flagged: that is the alternation the original hint existed for.
// Implemented by run PARITY rather than by pairing bars as it scans. The
// scanning version swallowed odd runs of three or more ("|||" reported false):
// after consuming a pair it saw the next bar's left neighbour was also a bar and
// skipped it as "already paired", even though that neighbour was the tail of the
// pair just consumed. A run of odd length always contains one bar that is not
// part of a `||`, which is the whole question.
func hasSingleBar(pattern string) bool {
	for i := 0; i < len(pattern); {
		if pattern[i] != '|' {
			i++
			continue
		}
		run := 0
		for i < len(pattern) && pattern[i] == '|' {
			run++
			i++
		}
		if run%2 == 1 {
			return true
		}
	}
	return false
}

// strongRegexSyntax names the first unambiguous regex construct in pattern, or
// "" if there is none.
func strongRegexSyntax(pattern string) string {
	switch {
	case hasSingleBar(pattern):
		return "| alternation"
	case strings.Contains(pattern, ".*"), strings.Contains(pattern, ".+"):
		return ".* wildcard"
	case strings.HasPrefix(pattern, "^"):
		return "^ anchor"
	}
	for _, esc := range strongRegexEscapes {
		if strings.Contains(pattern, esc) {
			return esc + " escape"
		}
	}
	return ""
}

// weakRegexSyntax names the first regex construct that is also common in
// ordinary code, or "" if there is none.
func weakRegexSyntax(pattern string) string {
	if weakQuantifier.MatchString(pattern) {
		return "{n,m} quantifier"
	}
	if i := strings.IndexByte(pattern, '['); i >= 0 && strings.IndexByte(pattern[i:], ']') > 1 {
		return "[...] character class"
	}
	if i := strings.IndexByte(pattern, '('); i >= 0 && strings.IndexByte(pattern[i:], ')') > 1 {
		return "(...) group"
	}
	if len(pattern) > 1 && strings.HasSuffix(pattern, "$") {
		return "$ anchor"
	}
	return ""
}

// literalRegexHint returns the one-line nudge, or "" when there is nothing to
// say. matched reports whether the call found anything: a zero-match result
// widens the detector to the weak tier (see the file comment).
func literalRegexHint(pattern string, useRegex, matched bool) string {
	if useRegex {
		return ""
	}
	syntax := strongRegexSyntax(pattern)
	if syntax == "" && !matched {
		syntax = weakRegexSyntax(pattern)
	}
	if syntax == "" {
		return ""
	}
	// "Pass use_regex: true" is no advice for a pattern RE2 cannot compile: say why
	// instead, so the reader fixes the pattern rather than the flag.
	if _, err := regexp.Compile(pattern); err != nil {
		return "\nNote: the pattern contains regex syntax (" + syntax + "), but as a regex it does not compile (" +
			regexProblem(err) + "), so it was matched literally." + re2Advice(pattern)
	}
	return "\nNote: the pattern contains regex syntax (" + syntax +
		") but use_regex is false, so it was matched literally. " +
		"Pass use_regex: true to treat it as a pattern."
}

// regexProblem says what RE2 objected to and where: "missing closing ) at `(beta`"
// for a *syntax.Error, whose message otherwise buries it after "error parsing
// regexp", and the error's own text for anything else.
func regexProblem(err error) string {
	if se, ok := errors.AsType[*syntax.Error](err); ok {
		return fmt.Sprintf("%s at `%s`", se.Code, se.Expr)
	}
	return err.Error()
}

// re2Gaps are constructs agents carry over from PCRE or grep that Go's RE2 reads
// differently or refuses outright, each with what to write instead.
var re2Gaps = []struct{ token, advice string }{
	{`\|`, `in RE2 \| is a literal bar; alternation is a bare |`},
	{`\<`, `RE2 has no \< or \>; use \b for a word boundary`},
	{`\>`, `RE2 has no \< or \>; use \b for a word boundary`},
	{`(?=`, `RE2 has no lookahead or lookbehind`},
	{`(?!`, `RE2 has no lookahead or lookbehind`},
	{`(?<=`, `RE2 has no lookahead or lookbehind`},
	{`(?<!`, `RE2 has no lookahead or lookbehind`},
	{`\1`, `RE2 has no backreferences`},
}

// re2Advice is the one-sentence reminder for the first re2Gaps construct pattern
// uses, with a leading space, or "" when it uses none.
func re2Advice(pattern string) string {
	for _, g := range re2Gaps {
		if strings.Contains(pattern, g.token) {
			return " " + strings.ToUpper(g.advice[:1]) + g.advice[1:] + "."
		}
	}
	return ""
}

// invalidRegexError is the refusal for a use_regex pattern RE2 cannot compile. It
// names what RE2 objected to and where, says what RE2 lacks when the pattern
// reaches for a PCRE or grep construct, and offers the literal reading: the
// shared message of every tool that compiles a pattern through compileToolPattern.
func invalidRegexError(tool, pattern string, err error) error {
	return badArgument(fmt.Errorf("%s: invalid regex %q: %s (Go RE2 syntax).%s To match this text literally instead, "+
		"omit use_regex (literal is the default) or escape the operators ( ) [ ] { } * + ? . | ^ $ with a backslash",
		tool, pattern, regexProblem(err), re2Advice(pattern)))
}

// escapedRegexMeta matches a backslash-escaped metacharacter such as `\(`. It is
// in neither of the hint's tiers, but a pattern that spells one out and matched
// nothing literally was almost certainly written as a regex.
var escapedRegexMeta = regexp.MustCompile(`\\[(){}\[\]*+?|^$]`)

// regexFallbackLabel leads a result that a literal search missed and a regex retry
// found, so the reader knows the matcher changed and how to keep it literal.
const regexFallbackLabel = "no literal match; matched as a regex instead " +
	"(pass use_regex:true to say so, or use_regex:false to keep the search literal)."

// triedBothNote closes a no-match answer for a search that ran twice: the literal
// text found nothing, so the pattern was retried as a regex (see regexRetryMatcher),
// and that found nothing either. Without it the literal-mode hint ("matched
// literally, pass use_regex: true") invites a third call that cannot differ.
const triedBothNote = "\nNote: the pattern has regex syntax, so it was tried both as literal text and as a Go RE2 regex; neither matched."

// noMatchHint is the note that follows a "No matches" answer: triedBothNote when
// the regex retry ran and found nothing too, else the literal-mode hint.
func noMatchHint(pattern string, useRegex, retried bool) string {
	if retried {
		return triedBothNote
	}
	return literalRegexHint(pattern, useRegex, false)
}

// useRegexOn reports whether the caller asked for regex matching. use_regex is a
// *bool on the tools that retry, so that "absent" (nil: eligible for the retry)
// stays distinguishable from an explicit false (literal, and kept literal).
func useRegexOn(useRegex *bool) bool { return useRegex != nil && *useRegex }

// regexRetryMatcher returns the regex to retry a literal search with once that
// search matched nothing, or nil when a retry is not warranted. Agents routinely
// send `a|b` or `^x` without use_regex, get a confident "No matches", and spend
// a call repeating the search; the retry answers it in the first. The caller
// runs it only after a ZERO-hit literal search, so a pattern that matched as text
// keeps its literal meaning. It stays out of the way when use_regex was sent at
// all (an explicit false is a decision to search literally, and true needs no
// retry), when the pattern carries no unambiguous regex syntax, does not compile
// as RE2 (today's message and hint stand), or matches the empty string (`a|`,
// `(x)?`), which would match every line and bury the answer.
//
// "Unambiguous" is the hint's strong tier or an escaped metacharacter such as
// `\(`. The weak tier (`[..]`, `(..)`, `{n}`, a trailing `$`) is deliberately
// excluded: those are ordinary code fragments, and a retry that reads `args[0]`
// as a character class answers with lines containing `args0`: a wrong answer
// where today's "No matches" plus the hint is the honest one. So is a `|` with
// space on both sides: `flags | mask` is a bitwise or or a shell pipe, and the
// retry would answer with lines holding `flags ` or ` mask`, neither the text.
func regexRetryMatcher(pattern string, useRegex, caseSensitive *bool) *regexp.Regexp {
	if useRegex != nil {
		return nil
	}
	// Twice: adjacent bars (`a | | b`) share the space between them, which the
	// first pass consumes with the first bar.
	judged := spacedBar.ReplaceAllString(spacedBar.ReplaceAllString(pattern, "$1 $2"), "$1 $2")
	if strongRegexSyntax(judged) == "" && !escapedRegexMeta.MatchString(judged) {
		return nil
	}
	re, err := compileToolPattern("", pattern, true, caseSensitive)
	if err != nil || re.MatchString("") {
		return nil
	}
	return re
}

// spacedBar is a single `|` (not part of `||`) with whitespace on both sides.
var spacedBar = regexp.MustCompile(`(\s)\|(\s)`)
