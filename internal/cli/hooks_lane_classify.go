// hooks_lane_classify.go — which native Claude Code calls plumb covers (PLAN-603).
//
// The classifier is deliberately narrow. A call it calls covered may be refused
// by the lane hook, so a false positive stalls an agent on work plumb cannot
// do; a false negative only lets one native call through. Anything it does not
// fully understand — a pipe, a redirection, an expansion, an unknown flag, a
// path outside the project — is therefore not covered.

package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/plumbkit/plumb/internal/tools"
)

// laneMapping names a covered native call and the plumb call that does its job.
type laneMapping struct {
	native string // what the agent ran, briefly: "Bash grep", "Read"
	plumb  string // the plumb call to use instead, with its arguments
}

// laneScope is the project the lane covers: the nearest directory at or above
// the session's working directory that holds a .plumb or .git entry. Paths
// outside it are never covered.
type laneScope struct {
	root string
	cwd  string
}

// newLaneScope finds the scope for cwd, or reports false when cwd is in no
// project, or the project is the home directory itself (a dotfiles repository
// would otherwise put every path the user owns in scope).
func newLaneScope(cwd string) (laneScope, bool) {
	if cwd == "" || !filepath.IsAbs(cwd) {
		return laneScope{}, false
	}
	home, _ := os.UserHomeDir()
	dir := filepath.Clean(cwd)
	for {
		for _, marker := range []string{".plumb", ".git"} {
			if _, err := os.Stat(filepath.Join(dir, marker)); err == nil {
				if home != "" && dir == filepath.Clean(home) {
					return laneScope{}, false
				}
				return laneScope{root: dir, cwd: filepath.Clean(cwd)}, true
			}
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return laneScope{}, false
		}
		dir = parent
	}
}

// resolve returns p made absolute against dir (the scope's cwd when dir is
// "") and whether it lies inside the scope, outside any .git directory.
func (s laneScope) resolve(p, dir string) (string, bool) {
	if p == "" {
		return "", false
	}
	if dir == "" {
		dir = s.cwd
	}
	if !filepath.IsAbs(p) {
		p = filepath.Join(dir, p)
	}
	p = filepath.Clean(p)
	rel, err := filepath.Rel(s.root, p)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", false
	}
	for _, part := range strings.Split(rel, string(filepath.Separator)) {
		if part == ".git" {
			return "", false
		}
	}
	return p, true
}

// laneNonTextExt are files the native Read renders and plumb's read_file
// refuses (images, PDFs, notebooks): never covered.
var laneNonTextExt = map[string]bool{
	".png": true, ".jpg": true, ".jpeg": true, ".gif": true, ".webp": true,
	".pdf": true, ".ipynb": true, ".bmp": true, ".ico": true, ".svg": false,
}

// classifyLane maps one native call to its plumb equivalent, or reports false.
func classifyLane(toolName string, input map[string]any, s laneScope) (laneMapping, bool) {
	str := func(k string) string { v, _ := input[k].(string); return v }
	switch toolName {
	case "Read":
		return laneReadTool(input, str("file_path"), s)
	case "Edit", "MultiEdit":
		p, ok := s.resolve(str("file_path"), "")
		if !ok {
			return laneMapping{}, false
		}
		return laneMapping{toolName, laneCall("read_file", "file_path", p) + ", then " +
			laneCall("edit_file", "file_path", p, "edits", "[{old_string, new_string}]", "expected_mtime", "<from read_file>")}, true
	case "Write":
		p, ok := s.resolve(str("file_path"), "")
		if !ok {
			return laneMapping{}, false
		}
		return laneMapping{"Write", laneCall("write_file", "file_path", p, "content", "…")}, true
	case "Grep", "Glob":
		if toolName == "Grep" && laneGrepUnmapped(input) {
			return laneMapping{}, false
		}
		return laneSearchTool(toolName, str("pattern"), str("path"), str("glob"), s)
	case "Bash":
		return classifyLaneBash(str("command"), s)
	}
	return laneMapping{}, false
}

func laneReadTool(input map[string]any, path string, s laneScope) (laneMapping, bool) {
	p, ok := s.resolve(path, "")
	if !ok || laneNonTextExt[strings.ToLower(filepath.Ext(p))] {
		return laneMapping{}, false
	}
	args := []any{"file_path", p}
	if off, ok := input["offset"].(float64); ok && off > 0 {
		args = append(args, "start_line", int(off))
	}
	if lim, ok := input["limit"].(float64); ok && lim > 0 {
		args = append(args, "limit", int(lim))
	}
	return laneMapping{"Read", laneCall("read_file", args...)}, true
}

// laneGrepUnmapped reports whether a Grep call uses a parameter the
// search_in_files hint would drop: multiline matching, asymmetric or any
// context, a file type, or a non-default output mode (found in review).
func laneGrepUnmapped(input map[string]any) bool {
	for _, k := range []string{"multiline", "-A", "-B", "-C", "context", "type", "output_mode"} {
		if _, ok := input[k]; ok {
			return true
		}
	}
	return false
}

func laneSearchTool(toolName, pattern, path, glob string, s laneScope) (laneMapping, bool) {
	p, ok := s.resolve(laneOr(path, s.cwd), "")
	if !ok || pattern == "" {
		return laneMapping{}, false
	}
	if toolName == "Glob" {
		return laneMapping{"Glob", laneCall("find_files", "pattern", pattern, "path", p)}, true
	}
	args := []any{"pattern", pattern, "use_regex", true, "path", p}
	if glob != "" {
		args = append(args, "glob", glob)
	}
	return laneMapping{"Grep", laneCall("search_in_files", args...)}, true
}

// laneEscapeMarker lets an agent run a command the hook would refuse, with the
// reason on record in the transcript: `cat x.go # plumb-lane: read_file refused it`.
const laneEscapeMarker = "plumb-lane:"

// laneBashCommand is one command line reduced to its words and the directory
// it runs in, with paths resolved against that directory.
type laneBashCommand struct {
	words []string
	dir   string
	s     laneScope
	// env is true when NAME=value assignments preceded the command: they are
	// stripped from words, but GOOS=… go build or GIT_DIR=… git log runs
	// something no plumb call reproduces.
	env bool
}

func (c laneBashCommand) paths(ps []string) ([]string, bool) {
	out := make([]string, 0, len(ps))
	for _, p := range ps {
		abs, ok := c.s.resolve(p, c.dir)
		if !ok {
			return nil, false
		}
		out = append(out, abs)
	}
	return out, true
}

// parseLaneBash reduces a command line to ONE simple command, after an
// optional `cd DIR &&` and NAME=value assignments, or reports false.
func parseLaneBash(line string, s laneScope) (laneBashCommand, bool) {
	if strings.Contains(line, laneEscapeMarker) {
		return laneBashCommand{}, false
	}
	words, ok := laneWords(strings.TrimSpace(line))
	if !ok {
		return laneBashCommand{}, false
	}
	dir := s.cwd
	if len(words) >= 3 && words[0] == "cd" && words[2] == "&&" {
		d, ok := s.resolve(words[1], "")
		if !ok {
			return laneBashCommand{}, false
		}
		dir, words = d, words[3:]
	}
	env := false
	for len(words) > 0 && laneIsAssignment(words[0]) {
		words, env = words[1:], true
	}
	if len(words) == 0 || slices.Contains(words, "&&") {
		return laneBashCommand{}, false
	}
	return laneBashCommand{words: words, dir: dir, s: s, env: env}, true
}

// classifyLaneBash covers ONE simple command whose every path is inside the
// scope.
func classifyLaneBash(line string, s laneScope) (laneMapping, bool) {
	c, ok := parseLaneBash(line, s)
	if !ok {
		return laneMapping{}, false
	}
	words, dir, paths := c.words, c.dir, c.paths
	switch words[0] {
	case "cat", "head", "tail":
		return laneReadCommand(words, paths)
	case "sed":
		return laneSedCommand(words, paths)
	case "grep", "rg":
		return laneGrepCommand(words, dir, paths)
	case "find":
		return laneFindCommand(words, paths)
	case "go", "git":
		if c.env { // the assignments change what runs; run_task and git take none
			return laneMapping{}, false
		}
		if words[0] == "go" {
			return laneGoCommand(words, dir, s)
		}
		return laneGitCommand(words, dir, s)
	}
	return laneMapping{}, false
}

func laneReadCommand(words []string, paths func([]string) ([]string, bool)) (laneMapping, bool) {
	limit := 0
	rest := words[1:]
	if words[0] != "cat" && len(rest) >= 2 && rest[0] == "-n" {
		n, err := strconv.Atoi(rest[1])
		if err != nil || n <= 0 {
			return laneMapping{}, false
		}
		limit, rest = n, rest[2:]
	}
	if len(rest) == 0 || strings.HasPrefix(rest[0], "-") {
		return laneMapping{}, false
	}
	ps, ok := paths(rest)
	if !ok {
		return laneMapping{}, false
	}
	native := "Bash " + words[0]
	if len(ps) > 1 {
		return laneMapping{native, laneCall("read_multiple_files", "paths", ps)}, true
	}
	switch {
	case words[0] == "head" && limit > 0:
		return laneMapping{native, laneCall("read_file", "file_path", ps[0], "limit", limit)}, true
	case words[0] == "tail":
		return laneMapping{native, laneCall("read_file", "file_path", ps[0]) + " (start_line near the end)"}, true
	}
	return laneMapping{native, laneCall("read_file", "file_path", ps[0])}, true
}

func laneSedCommand(words []string, paths func([]string) ([]string, bool)) (laneMapping, bool) {
	switch {
	case len(words) == 4 && words[1] == "-n":
		r := strings.TrimSuffix(words[2], "p")
		from, to, ok := strings.Cut(r, ",")
		a, errA := strconv.Atoi(from)
		b, errB := strconv.Atoi(to)
		if !ok || r == words[2] || errA != nil || errB != nil {
			return laneMapping{}, false
		}
		ps, ok := paths(words[3:])
		if !ok {
			return laneMapping{}, false
		}
		return laneMapping{"Bash sed -n", laneCall("read_file", "file_path", ps[0], "start_line", a, "end_line", b)}, true
	case len(words) >= 4 && words[1] == "-i":
		ps, ok := paths(words[len(words)-1:])
		if !ok {
			return laneMapping{}, false
		}
		return laneMapping{"Bash sed -i", laneCall("edit_file", "file_path", ps[0], "edits", "[{old_string, new_string}]")}, true
	}
	return laneMapping{}, false
}

// laneGrepFlags are the flags whose meaning search_in_files reproduces; any
// other flag leaves the command uncovered. Not -w (whole word) or -l (names
// only): search_in_files has neither (found in review).
var laneGrepFlags = map[string]bool{
	"-r": true, "-R": true, "-n": true, "-i": true, "-F": true,
	"-E": true, "-s": true, "-H": true, "-rn": true, "-rni": true, "-ri": true, "-nr": true,
}

func laneGrepCommand(words []string, dir string, paths func([]string) ([]string, bool)) (laneMapping, bool) {
	var pattern, glob string
	var rest []string
	for _, w := range words[1:] {
		switch {
		case strings.HasPrefix(w, "--include="):
			glob = strings.TrimPrefix(w, "--include=")
		case strings.HasPrefix(w, "-"):
			// rg's -r is --replace, not recursion.
			if !laneGrepFlags[w] || (words[0] == "rg" && strings.HasPrefix(w, "-r")) {
				return laneMapping{}, false
			}
		case pattern == "":
			pattern = w
		default:
			rest = append(rest, w)
		}
	}
	if pattern == "" {
		return laneMapping{}, false
	}
	if len(rest) == 0 {
		rest = []string{dir}
	}
	if len(rest) > 1 {
		return laneMapping{}, false
	}
	ps, ok := paths(rest)
	if !ok {
		return laneMapping{}, false
	}
	args := []any{"pattern", pattern, "path", ps[0]}
	if glob != "" {
		args = append(args, "glob", glob)
	}
	return laneMapping{"Bash " + words[0], laneCall("search_in_files", args...)}, true
}

func laneFindCommand(words []string, paths func([]string) ([]string, bool)) (laneMapping, bool) {
	if len(words) < 2 || strings.HasPrefix(words[1], "-") {
		return laneMapping{}, false
	}
	ps, ok := paths(words[1:2])
	if !ok {
		return laneMapping{}, false
	}
	args := []any{"path", ps[0]}
	for i := 2; i < len(words); i++ {
		switch words[i] {
		case "-name", "-path":
			if i+1 >= len(words) {
				return laneMapping{}, false
			}
			args = append(args, "pattern", words[i+1])
			i++
		case "-type", "-maxdepth":
			i++
		default:
			return laneMapping{}, false
		}
	}
	return laneMapping{"Bash find", laneCall("find_files", args...)}, true
}

// laneGoCommand covers `go test [-v] [-run X] [PKG]` with at most one package
// (run_task's target takes one argument) and a bare `go build` or
// `go build ./...`: only the test slot has a {target}, so a build of one
// package has no run_task equivalent (found in review). -count is not
// covered: run_task has no way to pass it, and dropping it changes what runs.
func laneGoCommand(words []string, dir string, s laneScope) (laneMapping, bool) {
	if len(words) < 2 || (words[1] != "test" && words[1] != "build") {
		return laneMapping{}, false
	}
	args := []any{"slot", words[1]}
	var pkgs []string
	for i := 2; i < len(words); i++ {
		w := words[i]
		switch {
		case w == "-v" && words[1] == "test":
			args = append(args, "verbose", true)
		case w == "-run" && words[1] == "test" && i+1 < len(words):
			args = append(args, "run", words[i+1])
			i++
		case strings.HasPrefix(w, "-"):
			return laneMapping{}, false
		default:
			pkgs = append(pkgs, w)
		}
	}
	target, ok := laneGoTarget(words[1], pkgs)
	if !ok {
		return laneMapping{}, false
	}
	if target != "" {
		args = append(args, "target", target)
	}
	if dir != s.root {
		args = append(args, "path", dir)
	}
	return laneMapping{"Bash go " + words[1], laneCall("run_task", args...)}, true
}

// laneGoTarget is run_task's target for a go test or build of pkgs, or false
// when run_task cannot express it: more than one package, or a build of one
// package (only the test slot has a {target}; a build runs the whole module).
func laneGoTarget(verb string, pkgs []string) (string, bool) {
	switch {
	case len(pkgs) > 1:
		return "", false
	case len(pkgs) == 0:
		return "", true
	case verb == "build":
		return "", pkgs[0] == "./..."
	}
	return pkgs[0], true
}

// laneGitReadOnly are the read-tier subcommands the git tool always runs.
var laneGitReadOnly = map[string]bool{"status": true, "diff": true, "log": true, "show": true, "blame": true}

func laneGitCommand(words []string, dir string, s laneScope) (laneMapping, bool) {
	rest := words[1:]
	if len(rest) >= 2 && rest[0] == "-C" {
		d, ok := s.resolve(rest[1], dir)
		if !ok {
			return laneMapping{}, false
		}
		dir, rest = d, rest[2:]
	}
	if len(rest) == 0 || !laneGitReadOnly[rest[0]] || !tools.GitReadArgsAllowed(rest[0], rest[1:]) {
		return laneMapping{}, false
	}
	args := []any{"subcommand", rest[0]}
	if len(rest) > 1 {
		args = append(args, "args", rest[1:])
	}
	if dir != s.root {
		args = append(args, "repo", dir)
	}
	return laneMapping{"Bash git " + rest[0], laneCall("git", args...)}, true
}

// laneWords splits a command line into plain words and `&&` tokens. It
// reports false for anything else a shell would interpret: an expansion, a
// glob, a redirection, a pipe, a list, a subshell or a comment.
func laneWords(s string) ([]string, bool) {
	var out []string
	var cur strings.Builder
	inWord := false
	flush := func() {
		if inWord {
			out = append(out, cur.String())
			cur.Reset()
			inWord = false
		}
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c == ' ' || c == '\t':
			flush()
		case c == '\'':
			j := strings.IndexByte(s[i+1:], '\'')
			if j < 0 {
				return nil, false
			}
			cur.WriteString(s[i+1 : i+1+j])
			inWord, i = true, i+1+j
		case c == '"':
			j := strings.IndexByte(s[i+1:], '"')
			if j < 0 || strings.ContainsAny(s[i+1:i+1+j], "$`\\") {
				return nil, false
			}
			cur.WriteString(s[i+1 : i+1+j])
			inWord, i = true, i+1+j
		case c == '&' && i+1 < len(s) && s[i+1] == '&':
			flush()
			out = append(out, "&&")
			i++
		case strings.IndexByte("|;&<>()$`\\\n*?[]{}~#!", c) >= 0:
			return nil, false
		default:
			cur.WriteByte(c)
			inWord = true
		}
	}
	flush()
	return out, true
}

func laneIsAssignment(w string) bool {
	name, _, ok := strings.Cut(w, "=")
	if !ok || name == "" {
		return false
	}
	for i, r := range name {
		letter := r == '_' || r >= 'A' && r <= 'Z' || r >= 'a' && r <= 'z'
		digit := i > 0 && r >= '0' && r <= '9'
		if !letter && !digit {
			return false
		}
	}
	return true
}

func laneOr(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// laneCall renders `tool {"k": v, …}` with the keys in the order given. A
// string value that reads as a placeholder (starts with "[{", "<" or is "…")
// is written bare, so the hint shows the shape without inventing content.
func laneCall(tool string, kv ...any) string {
	var b strings.Builder
	b.WriteString(tool)
	b.WriteString(" {")
	for i := 0; i+1 < len(kv); i += 2 {
		if i > 0 {
			b.WriteString(", ")
		}
		b.WriteString(kv[i].(string))
		b.WriteString(": ")
		if v, ok := kv[i+1].(string); ok && (strings.HasPrefix(v, "[{") || strings.HasPrefix(v, "<") || v == "…") {
			b.WriteString(v)
			continue
		}
		enc, _ := json.Marshal(kv[i+1])
		b.Write(enc)
	}
	b.WriteString("}")
	return b.String()
}
