package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/plumbkit/plumb/internal/collab"
	"github.com/plumbkit/plumb/internal/paths"
	"github.com/plumbkit/plumb/internal/session"
	"github.com/plumbkit/plumb/internal/termout"
	"github.com/plumbkit/plumb/internal/textfmt"
)

// mail.go — `plumb mail`: does a session have agent-to-agent messages waiting?
//
// It exists for ONE caller shape: a client-side hook, at the moment an agent
// finishes its turn, deciding whether to keep that turn going. Plumb's mailbox
// delivers by polling — it wires no server→client wake path — and an agent idling
// on its human makes no tool calls, so nothing plumb does server-side reaches it.
// Only the client can, and the client needs a way to ask from outside any
// session. Before this, a hook had to open collab.db and write the delivery
// predicate itself.
//
// It narrows that window; it does not close it. An agent already sitting idle
// has had its end-of-turn hook run and allow, and nothing fires again until its
// human speaks — so mail arriving after the turn ends still waits. Do not build
// on this as if it were delivery.
//
// TWO RULES SHAPE EVERYTHING BELOW.
//
// It never claims. The caller is not the recipient: marking a row delivered on
// its behalf would spend the exactly-once guarantee on an agent that never saw
// the text. The handle is mode=ro (collab.OpenReadOnly) so this is enforced by
// the driver rather than by the author's care.
//
// It reveals no message CONTENT. A hook asks "is there something", never "what
// is it", so the answer is the resolved session name, its workspace root, a
// count, and the ages of the waiting messages — and nothing about any message
// beyond that it exists and when it arrived. No bodies, no senders, no
// conversation ids.
//
// Be exact about what that boundary is and is not. It is not confidentiality
// about which sessions exist or where they are pinned: the workspace root is an
// absolute path in the output, and --session / --external-id will answer for any
// live session on the machine, including one in another project. That is the
// same surface `plumb sessions` already prints to anyone who can run it, and the
// command is not a permission boundary. What it holds is the message content
// itself, for two reasons either of which is sufficient. A session NAME is not
// an identity — names come from a small pool, an ended session frees its name,
// and rename_session lets a session pick one — so content keyed on a name would
// be readable by anyone who guesses one. And a body is another agent's free
// text: printing it here pipes it straight into whatever consumes this output, a
// hook's feedback string, which is an injection channel into the very agent the
// mailbox renders these as unverified claims for. The body has somewhere better
// to go — it stays unclaimed and arrives through a real delivery path, in the
// recipient's context, correctly labelled.

var (
	mailFlagSession    string
	mailFlagExternalID string
	mailFlagWorkspace  string
	mailFlagJSON       bool
	mailFlagNamespace  string
)

var mailCmd = &cobra.Command{
	Use:   "mail",
	Short: "Report whether a session has unread agent-to-agent messages",
	Long: `Report how many messages are waiting for a plumb session, without reading
or consuming them.

Offline inspection for humans and external scripts. This opens a separate
read-only SQLite view, which can disagree with the running daemon during storage
faults and does not resolve its current delivery policy. Plumb's installed hooks
ask the daemon directly instead; they never fall back to this command.

It is strictly read-only — the messages stay undelivered and reach the agent
through ` + "`check_messages`" + ` as usual — and reports only a count and the ages
of what is waiting. Bodies, senders and conversation ids are deliberately not
reported: a session name is not proof of identity, and a peer's text belongs in
the recipient's context, not in a hook's output.

Name exactly one selector:

  --session      a live session's name, as shown by ` + "`plumb sessions`" + `
  --external-id  the value a session passed to session_start's session_id
                 (a client's own conversation id — the reliable selector for a
                 hook, which knows its conversation but not the session name)
  --workspace    a directory inside a session's workspace; the nearest enclosing
                 root wins, and several sessions on that root is an error

Exit status is 0 whether or not mail is waiting, and non-zero only on error, so
"has mail" is never confused with "the check failed". Read the count.

Scope: the workspace mailbox, plus notes from other checkouts of the same
repository (its worktrees and submodules), which need no opt-in, plus mail bound
to this session's identity wherever it was sent from: mail follows the agent.
Unbound messages from other projects sit behind the recipient's [collab]
cross_project opt-in (off by default) and are not counted. Notes addressed to "next" — the default — ARE
counted, for every session except the one that wrote them: the probe claims
nothing, so there is no race to lose, and a session can never claim its own
note, so waking it for one would fire again at every turn end until the note
expired.`,
	Args:        cobra.NoArgs,
	RunE:        runMail,
	Annotations: map[string]string{termout.SkipLogo: "true"},
}

func init() {
	mailCmd.Flags().StringVar(&mailFlagSession, "session", "", "live session name to check")
	mailCmd.Flags().StringVar(&mailFlagExternalID, "external-id", "", "session_id the session passed to session_start")
	mailCmd.Flags().StringVar(&mailFlagWorkspace, "workspace", "", "a directory inside a session's workspace; nearest enclosing root wins")
	mailCmd.Flags().BoolVar(&mailFlagJSON, "json", false, "emit a JSON object instead of a sentence")
	mailCmd.Flags().StringVar(&mailFlagNamespace, "namespace", "", "match sessions of this namespace instead of the default one")
}

// mailReport is the whole disclosure surface: the resolved session, its
// workspace root, how many messages wait, and how old each is. Adding a field
// here is a decision about what a caller outside the session may learn — see the
// file comment, and note that no field describes any individual message beyond
// its existence and age.
type mailReport struct {
	Session   string `json:"session"`
	Workspace string `json:"workspace"`
	Count     int    `json:"count"`
	// AgesSeconds is one entry per waiting message, oldest first, so a hook can
	// apply a staleness rule (a note minutes from expiry may not be worth
	// interrupting for) without being told anything about content.
	AgesSeconds []int `json:"ages_seconds"`
	// UnlockedRead is true when the session registry had to be read WITHOUT its
	// lock, because this process may not open the lock file (a sandbox that denies
	// writes under the data dir). It describes the read, not any message:
	// a session starting or ending at this instant may have been missed or still
	// listed. Omitted when false, so the ordinary answer is unchanged.
	UnlockedRead bool `json:"unlocked_read,omitempty"`
}

func runMail(_ *cobra.Command, _ []string) error {
	selector, value, err := mailSelector()
	if err != nil {
		return err
	}
	report, err := mailReportFor(selector, value)
	if err != nil {
		return err
	}
	if mailFlagJSON {
		return json.NewEncoder(os.Stdout).Encode(report)
	}
	fmt.Println(mailSentence(report))
	return nil
}

// mailReportFor is the common read-only probe for the CLI and lifecycle hooks.
// The selector must already have been validated by the caller when it comes from
// flags; hook callers use fixed selectors and never accept a user-controlled name.
func mailReportFor(selector, value string) (mailReport, error) {
	info, locked, err := resolveMailSessionReading(selector, value)
	if err != nil {
		return mailReport{}, err
	}
	ages, err := mailWaitingNS(mailClaimant(info), info.Namespace, openGlobalMailbox)
	if err != nil {
		return mailReport{}, err
	}
	return mailReport{
		Session:      info.Name,
		Workspace:    info.Folder,
		Count:        len(ages),
		AgesSeconds:  ages,
		UnlockedRead: !locked,
	}, nil
}

// resolveMailSession finds the one live session the selector names. Ambiguity is
// an error rather than a guess: this drives whether an agent is interrupted, and
// waking the wrong one is worse than waking none.
func resolveMailSession() (session.Info, error) {
	selector, value, err := mailSelector()
	if err != nil {
		return session.Info{}, err
	}
	return resolveMailSessionFor(selector, value)
}

func resolveMailSessionFor(selector, value string) (session.Info, error) {
	info, _, err := resolveMailSessionReading(selector, value)
	return info, err
}

// resolveMailSessionReading is resolveMailSessionFor that also reports whether
// the registry was read under its lock. It lists through session.ListForReading,
// so a process that may not open the lock file — the sandboxed harness
// that prompted this — still gets an answer instead of "operation not permitted".
func resolveMailSessionReading(selector, value string) (session.Info, bool, error) {
	all, locked, err := session.ListForReading()
	if err != nil {
		return session.Info{}, false, fmt.Errorf("listing sessions: %w", err)
	}
	// One namespace's sessions only: the default, or --namespace.
	matches := matchSessions(session.InNamespace(all, mailFlagNamespace), selector, value)
	switch len(matches) {
	case 1:
		return matches[0], locked, nil
	case 0:
		return session.Info{}, locked, fmt.Errorf("no live session matches --%s %q (see `plumb sessions`)", selector, value)
	default:
		return session.Info{}, locked, fmt.Errorf(
			"%d live sessions match --%s %q (%s) — select one with --session or --external-id",
			len(matches), selector, value, strings.Join(mailNames(matches), ", "))
	}
}

// mailSelector returns the single selector flag that was set, refusing zero or
// several. They are mutually exclusive because they answer the same question
// differently, and a call that set two would have to be resolved by precedence
// no caller could predict.
func mailSelector() (name, value string, err error) {
	set := make([][2]string, 0, 3)
	for _, f := range [][2]string{
		{"session", mailFlagSession},
		{"external-id", mailFlagExternalID},
		{"workspace", mailFlagWorkspace},
	} {
		if strings.TrimSpace(f[1]) != "" {
			set = append(set, f)
		}
	}
	switch len(set) {
	case 1:
		return set[0][0], strings.TrimSpace(set[0][1]), nil
	case 0:
		return "", "", errors.New("name a session: --session <name>, --external-id <id>, or --workspace <dir>")
	default:
		return "", "", fmt.Errorf("name exactly one selector, not %d", len(set))
	}
}

// matchSessions filters live sessions by the chosen selector. A session with no
// resolved folder is skipped throughout: its workspace is where a mailbox would
// live, so there is nothing to check for one.
func matchSessions(all []session.Info, selector, value string) []session.Info {
	if selector == "workspace" {
		return matchByWorkspace(all, value)
	}
	var out []session.Info
	for _, s := range all {
		if s.Folder == "" {
			continue
		}
		hit := (selector == "session" && s.Name == value) ||
			(selector == "external-id" && s.ExternalID == value)
		if hit {
			out = append(out, s)
		}
	}
	return out
}

// matchByWorkspace resolves --workspace the way plumb itself resolves one: a
// directory belongs to the session whose root CONTAINS it, nearest root first.
//
// Exact equality was the original implementation and it was wrong in the case
// this selector exists for. Plumb acquires a workspace by walking UP to a root
// marker, so a session pinned to /repo serves every directory beneath it, and
// the hook that passes its `cwd` is routinely somewhere like
// /repo/internal/cli. Comparing the two literally answered "no live session
// matches" for a session that was live and pinned exactly there — and because
// every failure path in the recipe's hook allows the stop, the result was a
// wake hook that silently never fired and never said why.
//
// Containment goes through paths.WorkspaceRel, which already tries both the
// literal and the canonical spelling of each side, so the symlink asymmetry
// between a recorded (canonicalised) root and a typed argument is handled there
// rather than re-derived here.
//
// NEAREST wins. Nested workspaces are ordinary — a superproject with a
// submodule, a repository with a nested module — and both roots contain the
// argument. Returning both would report ambiguity and refuse, so a hook in the
// inner project would stop working the moment someone attached a session to the
// outer one. The deepest root is the one plumb's own upward walk would have
// found. Genuine ambiguity — several sessions sharing that same deepest root —
// still refuses, which is the case where guessing would wake the wrong agent.
func matchByWorkspace(all []session.Info, value string) []session.Info {
	abs, err := filepath.Abs(value)
	if err != nil {
		return nil
	}
	best := make([]session.Info, 0, 1) // one session on the nearest root is the normal case
	bestDepth := -1
	for _, s := range all {
		if s.Folder == "" {
			continue
		}
		if _, inside := paths.WorkspaceRel(s.Folder, abs); !inside {
			continue
		}
		switch depth := len(filepath.Clean(s.Folder)); {
		case depth > bestDepth:
			// A nearer root discards everything matched so far, reusing the buffer.
			best, bestDepth = append(best[:0], s), depth
		case depth == bestDepth:
			best = append(best, s)
		}
	}
	return best
}

func mailNames(matches []session.Info) []string {
	out := make([]string, 0, len(matches))
	for _, m := range matches {
		out = append(out, m.Name)
	}
	return out
}

// openGlobalMailbox opens the daemon-level store read-only, or returns nil when
// it does not exist — an absent store is "nothing waiting there", never an error.
func openGlobalMailbox() (*collab.Store, error) {
	if !collab.GlobalExists() {
		return nil, nil
	}
	return collab.OpenGlobalReadOnly()
}

// mailWaitingIn is mailWaitingNS for the default namespace, with the daemon-level store's opener injected, so
// a test reads a store of its own rather than the host's.
func mailWaitingIn(who collab.Claimant, openGlobal func() (*collab.Store, error)) ([]int, error) {
	return mailWaitingNS(who, "", openGlobal)
}

// mailClaimant is the claimant a session row reads its mail as: its mailbox
// identity, plus the row's own ID when the two differ — an owner listed under a
// row of its own claims under its connection's ID, and may also hold notes bound
// to the row itself.
func mailClaimant(info session.Info) collab.Claimant {
	who := collab.Claimant{Name: info.Name, ID: info.MailboxIdentity(), Workspace: info.Folder}
	if who.ID != info.ID {
		who.InheritedIDs = []string{info.ID}
	}
	return who
}

// mailWaitingNS returns the age in seconds of every message waiting for name in
// the workspace's mailbox, oldest first — namespace ns's mail only.
//
// It goes through collab.ClaimableNotes — the claim predicate as a pure read —
// rather than collab.PendingNotes, so the probe counts exactly what a claim
// would hand over while touching no watermark. PendingNotes is the
// workspace_sessions listing and deliberately omits "next" notes; "next" is
// leave_note's default addressee, so a probe built on it was blind to the
// common-case handoff and the wake hook never fired for it. The race the
// listing's exclusion protects against does not exist here — the probe claims
// nothing, so several sessions counting the same "next" note costs redundant
// wakes, never a lost message. The author exclusion DOES carry over, via the
// shared predicate: a session must not be woken for a note it wrote itself and
// can never claim.
//
// It reads the workspace mailbox and the daemon-level store, the latter WITHOUT
// cross_project consent: resolving that opt-in means resolving the workspace's
// config, work this probe does not do, so who.CrossProject stays false and the
// store's read scope (collab/scope.go) admits only the notes this repository
// family wrote — a note from a worktree or submodule of this project, pinned
// elsewhere (#635). Those need no consent and are exactly what a wake must not
// miss. Another project's message is never counted here and will not wake
// anyone; cross_project is off by default, which keeps that a footnote rather
// than a hole.
//
// An absent collab.db is not an error. It is created lazily on first use, so a
// workspace whose sessions have never exchanged a message simply has no mailbox
// and nothing is waiting.
//
// The claimant carries the session's ID, not just its name, because a note bound
// to a live recipient is matched on that ID. A probe built with an empty ID sees
// unbound rows only — it would report "no mail" for exactly the messages the
// binding protects, and silently, since no mail is the ordinary answer. The one
// identity it cannot supply is an inherited predecessor ID: that grant lives in
// the daemon's session state, keyed on the serve proxy's own secret, and is not
// reachable from a session file. So a note bound to a session a restart ended is
// counted by check_messages inside the session, not by this probe.
func mailWaitingNS(who collab.Claimant, ns string, openGlobal func() (*collab.Store, error)) ([]int, error) {
	// Never nil: ages_seconds is a JSON array in the contract, and a nil slice
	// marshals as null. `jq '.ages_seconds | length'` errors on null, so a
	// consumer would break on precisely the common case — no mail at all.
	if who.Workspace == "" {
		return []int{}, nil
	}
	var stores []*collab.Store
	if collab.Exists(who.Workspace) {
		store, err := collab.OpenReadOnly(who.Workspace)
		if err != nil {
			return nil, fmt.Errorf("opening the mailbox: %w", err)
		}
		defer store.Close()
		stores = append(stores, store)
	}
	// The daemon-level store is best-effort here: it holds only consent-free
	// same-project mail for this probe, and a store this binary cannot read — one
	// an older daemon wrote and has not migrated yet — must not cost the
	// workspace count, which is what this command answered before #635.
	global, err := openGlobal()
	if err != nil {
		slog.Debug("plumb mail: daemon-level mailbox unavailable", "err", err)
	} else if global != nil {
		defer global.Close()
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	now := time.Now()
	// Consent stays off: see the doc comment. Set explicitly so the narrowing is a
	// visible decision here rather than an inherited zero value.
	who.CrossProject = false
	var rows []collab.Row
	for _, store := range stores {
		got, err := store.InNamespace(ns).ClaimableNotes(ctx, who, now, 0)
		if err != nil {
			return nil, fmt.Errorf("reading the mailbox: %w", err)
		}
		rows = append(rows, got...)
	}
	if global != nil {
		got, err := global.InNamespace(ns).ClaimableNotes(ctx, who, now, 0)
		if err != nil {
			slog.Debug("plumb mail: daemon-level mailbox unreadable", "err", err)
		}
		rows = append(rows, got...)
	}
	ages := make([]int, 0, len(rows))
	for _, r := range rows {
		// Clamped at zero: a note stamped in the future (clock skew between the
		// writer and this process) would otherwise report a negative age, which
		// reads as nonsense in a staleness rule.
		age := max(int(now.Sub(r.CreatedAt).Seconds()), 0)
		ages = append(ages, age)
	}
	slices.Sort(ages)
	slices.Reverse(ages) // oldest first: a larger age is an older message
	return ages, nil
}

// mailSentence renders the human form. It says the session name back so a
// caller that resolved by --external-id or --workspace can see which session it
// actually asked about.
func mailSentence(r mailReport) string {
	var s string
	if r.Count == 0 {
		s = fmt.Sprintf("No messages waiting for %s.", r.Session)
	} else {
		s = fmt.Sprintf("%d %s waiting for %s (oldest %s, newest %s). Call check_messages in that session to read them.",
			r.Count, textfmt.Plural(r.Count, "message", "messages"), r.Session,
			mailAge(r.AgesSeconds[0]), mailAge(r.AgesSeconds[len(r.AgesSeconds)-1]))
	}
	if r.UnlockedRead {
		s += " (The session registry was read without its lock, which this process may not open; " +
			"a session starting or ending right now may have been missed.)"
	}
	return s
}

func mailAge(seconds int) string {
	d := time.Duration(seconds) * time.Second
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%ds", seconds)
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	default:
		return fmt.Sprintf("%dh", int(d.Hours()))
	}
}
