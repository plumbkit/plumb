package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/plumbkit/plumb/internal/answer"
	"github.com/plumbkit/plumb/internal/toolerror"
)

// tasks.go is the run_task MCP tool: it executes a STORED per-language command
// (build/lint/test/e2e/verify, or a project-defined slot) resolved by the daemon, never an agent-supplied
// command line. The only agent input that reaches the argv is an optional
// {target} token, shell-escaped by validation. Resolution + the per-workspace
// trust gate live in the daemon (the resolver closure); this file is the MCP
// surface and the bounded execution. No config import — the resolver bridges it.
//
// Concurrency: Execute is safe for concurrent use (no shared mutable state).

// taskSlotName bounds the slot argument to a plain lowercase identifier. It is
// INPUT HYGIENE, not the vocabulary: which slots exist is the config layer's
// answer, and this file deliberately does not import it (see the file comment)
// — the resolver bridges it. Keeping a closed set here is what made the slot
// vocabulary Go-shaped: a project whose toolchain calls its verb `check` could
// not reach run_task at all, and fell back to raw shell, losing the no-shell
// argv contract and the trust gate with it.
//
// TestTaskSlotNamePattern_MatchesConfig pins this against
// config.ValidTaskSlotName so the two cannot drift.
var taskSlotName = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,31}$`)

// maxTaskTargets bounds how many space-separated words run_task's target may
// carry: enough for a hand-picked package list.
const maxTaskTargets = 32

// validateTaskTargets accepts run_task's target: up to maxTaskTargets words
// separated by spaces, each one shell-safe. Several packages are the common
// case (`go test ./a/ ./b/`); refusing them sent agents to a native shell.
//
// Several words must all be operands. A single word keeps the old rule (it
// may begin with "-"), but with two or more a flag word could take the next
// as its value — `-o /elsewhere/file ./pkg` — which the one-word form, with
// "=" excluded, never could. A target that is only whitespace is refused
// rather than read as "no target": the old pattern refused it, and silently
// dropping a defaulted placeholder would narrow a run without saying so.
func validateTaskTargets(target string) error {
	return validateTargetWords("run_task: target", "run", target)
}

// validateTargetWords is validateTaskTargets for any tool that fills {target}:
// field names the parameter in errors ("mutation_test: test_target") and
// runField the parameter that carries a test filter instead.
func validateTargetWords(field, runField, target string) error {
	if target == "" {
		return nil
	}
	words := strings.Fields(target)
	switch {
	case len(words) == 0:
		return fmt.Errorf("%s is only whitespace; omit it, or name one or more packages", field)
	case len(words) > maxTaskTargets:
		return fmt.Errorf("%s has %d words; at most %d", field, len(words), maxTaskTargets)
	}
	for _, w := range words {
		if !targetPattern.MatchString(w) {
			return fmt.Errorf("%s word %q is not a shell-safe argument ([A-Za-z0-9._/:@-]); separate several with spaces", field, w)
		}
		if len(words) > 1 && strings.HasPrefix(w, "-") {
			return fmt.Errorf("%s word %q is a flag; a target of several words takes operands only (use %s for a test filter)", field, w, runField)
		}
	}
	return nil
}

// targetPattern bounds one {target} word to a shell-safe argument.
var targetPattern = regexp.MustCompile(`^[A-Za-z0-9._/:@-]+$`)

// runPattern bounds the {run} test-name filter (#538). The value is one argv
// element with no shell, so `|` for a Go -run alternation, `^$*+?()[]` for the
// rest of a regexp and spaces for a pytest -k expression (`a or b`) are inert
// text here. What is refused is a LEADING `-`, space or `@`: a bare {run} would put
// the value where a flag is parsed, and `-exec=…` must never reach `go test`; a
// leading `@` is an argument file to tools that read `@file` (javac, some test
// runners), which would let the value inject arguments from disk.
var runPattern = regexp.MustCompile(fmt.Sprintf(`^[A-Za-z0-9_./:|^$*+?()\[\]][A-Za-z0-9_./:@|^$*+?()\[\] -]{0,%d}$`, maxRunFilterLen-1))

// maxRunFilterLen is the longest {run} filter accepted, in characters. A Go -run
// alternation over a dozen test names, or a pytest -k expression, runs to several
// hundred; the value is one argv element, so the bound is a sanity limit, not a
// safety one. It is also the ceiling of Go's regexp repeat count (1000), which is
// why the pattern's own {0,n} cannot carry a larger one.
const maxRunFilterLen = 1000

// taskLanguageName bounds run_task's optional `language` to the shape of a
// [tasks.<lang>] key. Same alphabet as a slot name: these are TOML table keys
// and config map keys, and letting an arbitrary string through would put it
// into a refusal message quoting a key nobody could have written.
var taskLanguageName = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,31}$`)

// ValidTaskLanguage reports whether name is requestable as run_task's
// `language`. Exported for the cli seam, which builds the "languages with
// commands" remedy list: config map keys are NOT case-folded (a project may
// write [tasks.Python] and get a distinct entry), so without this filter the
// refusal could advertise a key that the shape check then rejects — a dead end
// that reads as a plumb bug rather than a config typo.
func ValidTaskLanguage(name string) bool { return taskLanguageName.MatchString(name) }

// TaskCommand is a resolved, ready-to-run task: one or more argv steps run in
// sequence (verify is build then test), with the config layer it came from.
type TaskCommand struct {
	Slot       string
	Steps      [][]string // one argv per step; empty ⇒ nothing to run
	Provenance string     // "default" | "global" | "project"
	// WorkingDir is the absolute directory to run in, already resolved and
	// boundary-checked by the resolver. Empty falls back to the workspace root,
	// which is what every caller got before [tasks.<lang>] working_dir existed.
	WorkingDir string
	// WorkingDirSource names the setting WorkingDir came from, e.g.
	// `[tasks.go] working_dir = "plumb" in /repo/.plumb/config.toml`, or "" when
	// no working_dir is set. A directory that does not exist is refused naming
	// it, so the caller fixes the setting rather than hunting for the path (#522).
	WorkingDirSource string
	// Language and Configured describe the resolution CONTEXT, and are set even
	// when Steps is empty — that is the case they exist for. "no test command
	// configured for this workspace" named neither the language it resolved for
	// nor which slots do have commands, so an agent that hit it had no way to tell
	// an unconfigured slot from an unconfigured workspace, and fell back to raw
	// shell for every build and test.
	Language   string
	Configured []string // slots that DO have a command, for the empty-slot message
	// ConfigPath is the absolute path of the project config file a command for
	// this slot would be written to. It is the difference between a remedy a
	// caller can act on and one it has to go looking for: ".plumb/config.toml" is
	// relative to a workspace root the agent may not have in hand, and an agent
	// that cannot find the file falls back to raw shell instead. Empty when the
	// resolver could not name one, in which case the relative form is used.
	ConfigPath string
	// Notes are things the resolver DID to this call that the caller did not ask
	// for and cannot see in Steps: a target accepted but not applied (a composite
	// slot has no single command for one to land in), and a stored command whose
	// {target} placeholder plumb restored to make the target land at all.
	//
	// They are notes and not refusals on purpose. Both cases used to be silent —
	// run_task(slot:"verify", target:…) ran the WHOLE suite and reported success,
	// a green over a scope nobody asked for — and the obvious fix, refusing,
	// would open a new rejection cluster, which is the failure family this whole
	// change exists to shrink. Saying so costs a line and shrinks nothing.
	Notes []string
	// Env is the language's [tasks.<lang>] env as KEY=VALUE templates, sorted by
	// key. {workspace} and {working_dir} expand where the command runs
	// (taskEnviron), not at resolution: mutation_test may move the command into
	// another work-tree first, and the placeholders must follow it there.
	//
	// This is the CONFIGURED env only. A run_task call's own env/unset arguments
	// are applied on top of it at the point of execution (taskEnvPlan), so this
	// field keeps naming what the project configured, and mutation_test — which
	// has no per-call overrides — is unaffected by them.
	Env []string
	// Root is the workspace root {workspace} expands to; empty falls back to the
	// directory the command runs in.
	Root string
	// Remedy is a workspace-specific next step for a slot that has NO command —
	// today, the project's own Makefile target for that verb (`make vuln`). It is
	// set only on the empty-Steps answer, where the resolver has established that
	// the slot is missing, and rendered by noCommandError.
	Remedy string
}

// noCommandError explains an unconfigured slot in terms the caller can act on:
// which language was resolved, what is configured for it, and how to fix it.
func noCommandError(cmd TaskCommand, slot string) error {
	have := "no slots are configured for it"
	if len(cmd.Configured) > 0 {
		have = "configured slots: " + strings.Join(cmd.Configured, ", ")
	}
	// The subject and the config KEY are separate strings on purpose. Reusing one
	// variable for both produced `[tasks.this workspace]` when the language was
	// unknown — not valid TOML, and not actionable, in the one case where the
	// caller most needs telling what to do.
	subject, key := cmd.Language, cmd.Language
	if subject == "" {
		subject, key = "this workspace", "<lang>"
	}
	where := ".plumb/config.toml"
	if cmd.ConfigPath != "" {
		where = cmd.ConfigPath
	}
	// The trust clause is not optional politeness. Both remedies above write the
	// PROJECT config, and a project-supplied task command is refused by the trust
	// gate until `plumb trust` runs in the workspace — so a caller that follows
	// this message exactly lands in the next-largest refusal family instead of
	// running its command. Naming the global config as the no-trust alternative
	// closes the loop rather than moving the caller along it.
	return fmt.Errorf(
		"run_task: no %s command configured for %s (%s). "+
			"Set one with [tasks.%s] %s = \"...\" in %s, "+
			"or via agent_config op=set when the user has enabled [agent_config_writes]; "+
			"then run `plumb trust` in the workspace, since a command from the project's config "+
			"is not run until it is trusted. A command in your global config needs no trust%s",
		slot, subject, have, key, slot, where, remedySuffix(cmd))
}

// remedySuffix renders the workspace-specific next step the resolver found for a
// slot that has no command — today, the project's own Makefile target for that
// verb. It is a suffix rather than an extra paragraph so the refusal stays one
// block, and empty when the resolver found nothing workspace-specific to say.
func remedySuffix(cmd TaskCommand) string {
	if cmd.Remedy == "" {
		return ""
	}
	return " " + cmd.Remedy
}

// runTaskContested is the refusal for run_task on a connection whose pin is
// contested. run_task has no workspace argument of its own — the working
// directory resolves against the pinned workspace — so on a contested connection
// it would run against whichever project holds the pin right now.
const runTaskContested = "run_task: this connection's workspace pin is contested (several agents are multiplexing this plumb serve without declaring an identity), and run_task has no workspace argument of its own, so it would run against whichever project holds the pin right now. Refused rather than misroute. Identify the agents (" + PerCallIdentityRemedy + "), then run the task on the connection that is pinned to your project"

// TaskRequest is what a caller asks the resolver for: a slot, plus the optional
// values the stored command's placeholders take.
type TaskRequest struct {
	Slot     string
	Target   string // {target}
	Run      string // {run}: a test-name filter
	Verbose  bool   // {verbose:<flag>}
	Language string // "" = the workspace's primary
	// Path asks for the command to be run in another directory — a work-tree of
	// the same repository, or a directory inside the workspace (tasks_path.go).
	// Resolution and trust ignore it deliberately: only the execution moves.
	Path string
	// Env and Unset are run_task's per-call environment changes (#634): names to
	// set for this call only, and names to remove from it. Execute validates them
	// through WriteDeps.TaskEnvRefusal before anything is resolved — the name
	// shape and the taxonomy of "a name that steers execution" both live in
	// config, which this package deliberately does not import — and they are
	// applied to the child's environment where the command runs (taskEnvPlan).
	// They never reach Steps, so the stored command is still the command that ran.
	Env   map[string]string
	Unset []string
}

// TaskResolverFn resolves a slot (+ optional target) to a runnable command for
// the session's workspace, applying the per-workspace trust gate. It returns an
// error when the slot has no command, or when a project-supplied command is not
// yet trusted. nil ⇒ the tool reports task commands are unavailable.
//
// language selects which [tasks.<lang>] block to read; "" means the workspace's
// primary language, which is what every caller wanted while resolution was
// single-primary. It is a parameter rather than a second resolver type because
// this alias is SHARED with mutation_test, and a shared seam with two shapes is
// how the two drift. mutation_test passes "" deliberately — a mutant is only
// meaningful against the language its source is written in.
type TaskResolverFn = func(ctx context.Context, req TaskRequest) (TaskCommand, error)

// Tasks is the run_task MCP tool.
type Tasks struct {
	deps    WriteDeps
	resolve TaskResolverFn
}

func NewTasks(deps WriteDeps, resolve TaskResolverFn) *Tasks {
	return &Tasks{deps: deps, resolve: resolve}
}

var runTaskSchema = json.RawMessage(`{
  "type": "object",
  "properties": {
    "slot": {
      "type": "string",
      "description": "Stored slot: build, lint, test, e2e, verify, or a project-defined [tasks.<lang>] slot. An unconfigured slot is refused with the list of configured ones."
    },
    "target": {
      "type": "string",
      "description": "{target} value: shell-safe arguments, space-separated; refused if the command has no {target}."
    },
    "run": {
      "type": "string",
      "description": "Test-name filter for the {run} placeholder (go -run, pytest -k), e.g. TestA|TestB; refused if the command has no {run}."
    },
    "verbose": {
      "type": "boolean",
      "description": "Fill the {verbose:<flag>} placeholder (go/pytest -v)."
    },
    "language": {
      "type": "string",
      "description": "Which [tasks.<language>] block to run in a polyglot repo; omit for the primary. A language with no commands is refused, naming those that have them."
    },
    "path": {
      "type": "string",
      "description": "Run in this directory: absolute or workspace-relative, inside the workspace."
    },
    "env": {
      "type": "object",
      "additionalProperties": {"type": "string"},
      "description": "Variables for this call only: {NAME: value}; {workspace}/{working_dir} expand. Names that steer execution (PATH, GOFLAGS, …) are refused."
    },
    "unset": {
      "type": "array",
      "items": {"type": "string"},
      "description": "Names to remove for this call, inherited or configured (e.g. GOTMPDIR); refused if it steers execution."
    }
  },
  "required": ["slot"],
  "additionalProperties": false
}`)

func (t *Tasks) Name() string                 { return "run_task" }
func (t *Tasks) InputSchema() json.RawMessage { return runTaskSchema }
func (t *Tasks) Description() string {
	return "Run a stored [tasks.<lang>] command: only the command the user saved runs, with no shell and no agent-supplied command line. Project-config commands need plumb trust first; defaults and global ones always run. Output and runtime are bounded; topology_affected says which tests, this runs them."
}

type runTaskArgs struct {
	Slot     string            `json:"slot"`
	Target   string            `json:"target"`
	Run      string            `json:"run"`
	Verbose  bool              `json:"verbose"`
	Language string            `json:"language"`
	Path     string            `json:"path"`
	Env      map[string]string `json:"env"`
	Unset    []string          `json:"unset"`
}

func (a runTaskArgs) validate() error {
	if !taskSlotName.MatchString(a.Slot) {
		return fmt.Errorf("run_task: slot %q is not a valid slot name "+
			"(lowercase letter first, then letters, digits, _ or -, max 32 characters); "+
			"the built-ins are build, lint, test, e2e, verify", a.Slot)
	}
	if err := validateTaskTargets(a.Target); err != nil {
		return err
	}
	if err := validateRunFilter("run_task: run", a.Run); err != nil {
		return err
	}
	// Shape only. WHICH languages this workspace actually has commands for is a
	// question only the cli seam can answer, and it refuses with that list.
	if a.Language != "" && !taskLanguageName.MatchString(a.Language) {
		return fmt.Errorf("run_task: language %q is not a valid [tasks.<lang>] key "+
			"(lowercase letter first, then letters, digits, _ or -, max 32 characters)", a.Language)
	}
	// Shape only. Whether the path names a work-tree plumb will run in is a
	// question for rerootForPath, which can ask git; a control character is not.
	if strings.ContainsAny(a.Path, "\x00\n\r") {
		return errors.New("run_task: path must be one line with no control characters")
	}
	return nil
}

func (t *Tasks) Execute(ctx context.Context, raw json.RawMessage) (string, error) {
	var a runTaskArgs
	if err := json.Unmarshal(raw, &a); err != nil {
		return "", fmt.Errorf("run_task: invalid arguments: %w", err)
	}
	if err := nullEnvRefusal(raw); err != nil {
		return "", err
	}
	if err := a.validate(); err != nil {
		return "", badArgument(err)
	}
	if err := t.validateCallEnv(a); err != nil {
		return "", badArgument(err)
	}
	if t.deps.Contested != nil && t.deps.Contested() {
		return "", toolerror.New(toolerror.KindWorkspaceBoundary, errors.New(runTaskContested), toolerror.Remediation{
			Class:  toolerror.ClassEnablePolicy,
			Reason: "Several agents share this connection without identities, so no argument can name the project; " + PerCallIdentityRemedyShort + ", then retry.",
		})
	}
	if t.resolve == nil {
		return "", errors.New("run_task: task commands are not available for this session")
	}
	cmd, err := t.resolve(ctx, TaskRequest(a)) // same fields, so the args ARE the request
	if err != nil {
		return "", err
	}
	ws := cmd.Root
	if ws == "" {
		ws = t.workspace(ctx)
	}
	if len(cmd.Steps) == 0 {
		// The remedy is looked up in the directory the command WOULD have run in —
		// the `path` destination when the caller named one, else its working_dir, else
		// the workspace. Review round 1 caught the first version reading the workspace
		// root alone, which misses plumb-ops's own case: its `vuln` target lives in
		// plumb/Makefile, not in the root Makefile.
		cmd.Remedy = t.unconfiguredSlotRemedy(ctx, ws, cmd, a.Path, a.Slot)
		return "", noCommandError(cmd, a.Slot)
	}
	if a.Path != "" {
		if cmd, err = t.rerootForPath(ctx, ws, cmd, a.Path); err != nil {
			return "", err
		}
	}
	return t.run(ctx, cmd, a)
}

func (t *Tasks) workspace(ctx context.Context) string {
	if t.deps.WorkspaceFn == nil {
		return ""
	}
	return t.deps.WorkspaceFn(ctx)
}

// validateCallEnv applies the wired per-call env rule to a call's env/unset.
//
// It runs HERE, before anything is resolved, rather than inside the resolver: it
// is an argument check like every other one in validate(), so a caller hears about
// the argument rather than about a slot it will fix anyway. And a session that
// wired no validator REFUSES the overrides instead of applying them unchecked, so
// a second NewTasks caller cannot skip the rule by omission — which is the whole
// reason the rule arrives as a dependency rather than as a call to config from
// this package (#634 review).
func (t *Tasks) validateCallEnv(a runTaskArgs) error {
	if len(a.Env) == 0 && len(a.Unset) == 0 {
		return nil
	}
	if t.deps.TaskEnvRefusal == nil {
		return errors.New("run_task: this session cannot apply env/unset changes (no env validator is wired), so they were refused rather than applied unchecked")
	}
	return t.deps.TaskEnvRefusal(a.Env, a.Unset)
}

// nullEnvRefusal refuses a null VALUE in the env argument. JSON null decodes into
// a Go string as "", so without this the call would run the stored command with
// that variable set to the EMPTY STRING — while a caller writing
// {"GOTMPDIR": null} means "remove it", which is what `unset` is for. Guessing
// here would run a command nobody asked for, in the one lane whose promise is
// that the caller knows what ran.
//
// It is a second decode of a small argument object rather than a field on
// runTaskArgs, because runTaskArgs must stay field-identical to TaskRequest
// (TaskRequest(a) is the conversion that keeps the two in step, and a
// map[string]*string on one side only would break it).
func nullEnvRefusal(raw json.RawMessage) error {
	var probe struct {
		Env map[string]json.RawMessage `json:"env"`
	}
	if err := json.Unmarshal(raw, &probe); err != nil {
		return nil // the caller's own decode already refused the malformed object
	}
	for _, name := range slices.Sorted(maps.Keys(probe.Env)) {
		if strings.TrimSpace(string(probe.Env[name])) == "null" {
			return fmt.Errorf("run_task: env %s is null, which would run the command with %s set to the empty string. "+
				"To remove a variable, name it in unset instead", name, name)
		}
	}
	return nil
}

// run executes each step in sequence and retains the bounded report on failure.
// Execute has already validated per-call environment changes.
func (t *Tasks) run(ctx context.Context, cmd TaskCommand, args runTaskArgs) (string, error) {
	ws := cmd.WorkingDir
	if ws == "" {
		ws = t.workspace(ctx)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "run_task %s (source=%s)\n", cmd.Slot, cmd.Provenance)
	for _, note := range cmd.Notes {
		fmt.Fprintf(&b, "note: %s\n", note)
	}
	env, remove, notes := taskEnvPlan(cmd, ws, args.Env, args.Unset)
	if len(env) > 0 {
		fmt.Fprintf(&b, "env: %s\n", describeTaskEnv(env))
	}
	if len(remove) > 0 {
		fmt.Fprintf(&b, "unset: %s\n", strings.Join(remove, " "))
	}
	// The env notes come after the lines they explain: a value this call
	// replaced, and a configured entry it removed, are both invisible in the
	// effective environment above.
	for _, note := range notes {
		fmt.Fprintf(&b, "note: %s\n", note)
	}
	var cuts []answer.Cut
	for i, argv := range cmd.Steps {
		res, err := RunTaskArgv(ctx, ws, argv, env, remove, defaultTaskTimeout)
		if err != nil {
			return "", fmt.Errorf("run_task %s: %w%s", cmd.Slot, err, workingDirOrigin(err, cmd))
		}
		b.WriteString(formatStep(argv, res))
		cuts = append(cuts, res.Cut)
		if kind, reason := taskStepFailure(argv, res, args.Run); kind != "" {
			step := fmt.Sprintf("step %d/%d %s", i+1, len(cmd.Steps), reason)
			fmt.Fprintf(&b, "→ stopped: %s\n", step)
			report := withTruncationBanner(b.String(), taskCut(cuts))
			return report, taskRunError(cmd.Slot, step, report, kind, res.ExitCode)
		}
	}
	b.WriteString("→ ok\n")
	// Stats caps from the start of the report, so retain the verdict there too. The
	// notice follows the verdict line, which stays first.
	return "Task completed successfully.\n" + withTruncationBanner(b.String(), taskCut(cuts)), nil
}

// taskCut folds the cuts of a task's steps into the one notice its report leads
// with, or the zero Cut when no step's output was cut. The counts are summed over
// the steps that were cut; the steps that were not hold nothing back.
func taskCut(steps []answer.Cut) answer.Cut {
	var sum answer.Cut
	for _, c := range steps {
		if c.IsZero() {
			continue
		}
		sum.Unit, sum.Cause = c.Unit, c.Cause
		sum.Shown, sum.Total = sum.Shown+c.Shown, sum.Total+c.Total
		sum.ShownBytes, sum.TotalBytes = sum.ShownBytes+c.ShownBytes, sum.TotalBytes+c.TotalBytes
	}
	if sum.IsZero() {
		return sum
	}
	sum.Regrow = "run=<test name filter>, which runs fewer tests"
	sum.Narrow = []string{"run"}
	return sum
}

func taskRunError(slot, step, report string, kind toolerror.Kind, exitCode int) error {
	class := toolerror.ClassInspectOutput
	if kind == toolerror.KindTaskNoMatch {
		class = toolerror.ClassFixArguments
	}
	options := []toolerror.Option{toolerror.WithOutput(report)}
	if exitCode >= 0 {
		options = append(options, toolerror.WithDetail("exit_code", strconv.Itoa(exitCode)))
	}
	return toolerror.Wrap(fmt.Errorf("run_task %s: %s", slot, step), kind, class, options...)
}

func taskStepFailure(argv []string, res ExecResult, filter string) (toolerror.Kind, string) {
	switch {
	case res.TimedOut:
		return toolerror.KindTaskTimeout, "timed out"
	case res.Cancelled:
		return toolerror.KindTaskCancelled, "was cancelled"
	case res.ExitCode != 0:
		return toolerror.KindTaskCommandFailed, fmt.Sprintf("failed (exit %d)", res.ExitCode)
	case res.NoGoTests && hasGoTestFilter(argv, filter):
		return toolerror.KindTaskNoMatch, fmt.Sprintf("matched no tests for filter %q", filter)
	default:
		return "", ""
	}
}

// formatStep renders one step's command line, exit status, and bounded output.
func formatStep(argv []string, res ExecResult) string {
	var b strings.Builder
	fmt.Fprintf(&b, "$ %s\n", strings.Join(argv, " "))
	if res.GoWorkOff != "" {
		fmt.Fprintf(&b, "(ran with GOWORK=off: %s lists another directory for this Go module; a GOWORK in the daemon's environment or [tasks.go] env would be used instead)\n", res.GoWorkOff)
	}
	if res.TimedOut {
		b.WriteString("(timed out)\n")
	}
	if out := strings.TrimSpace(res.Stdout); out != "" {
		b.WriteString(out)
		b.WriteString("\n")
	}
	if errOut := strings.TrimSpace(res.Stderr); errOut != "" {
		b.WriteString(errOut)
		b.WriteString("\n")
	}
	return b.String()
}
