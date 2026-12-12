package tools

// caller_scope_test.go — the per-call resolvers a tool prefers over the
// connection's ctx-less accessors. Each test hands the tool a caller scope and a
// connection-level accessor that DISAGREE, so a resolver that falls back to (or
// never consults) the caller's answer fails.

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/plumbkit/plumb/internal/collab"
	"github.com/plumbkit/plumb/internal/memory"
	"github.com/plumbkit/plumb/internal/topology"
)

type callerKey struct{}

func callerCtx(id string) context.Context {
	return context.WithValue(context.Background(), callerKey{}, id)
}

func callerOf(ctx context.Context) string {
	id, _ := ctx.Value(callerKey{}).(string)
	return id
}

func TestGitCallerScope_PeerIntentsAreTheCallers(t *testing.T) {
	connStore, callerStore := &collab.Store{}, &collab.Store{}
	g := NewGit(WriteDeps{}, nil).WithPeerIntents(func() bool { return true }, func() *collab.Store { return connStore }, nil)
	g.WithCallerScope(GitCallerScope{
		Intents:     func(ctx context.Context) bool { return callerOf(ctx) == "a" },
		CollabStore: func(context.Context) *collab.Store { return callerStore },
	})
	if !g.peerIntentsOn(callerCtx("a")) {
		t.Error("intents are on in caller a's project but reported off")
	}
	if g.peerIntentsOn(callerCtx("b")) {
		t.Error("caller b's project turns intents off, yet the connection's switch won")
	}
	if got := g.peerCollabStore(callerCtx("b")); got != callerStore {
		t.Errorf("peer intents read from %p, want the caller's store %p", got, callerStore)
	}
}

func TestShareFindings_CallerWithNoWorkspaceIsRefusedBeforeItsPolicy(t *testing.T) {
	tool := NewShareFindings(ShareFindingsDeps{
		WorkspaceFor: func(context.Context) string { return "" },
		Workspace:    func() string { return "/projects/the-connections" },
		SessionIDFor: func(context.Context) string { return "sess-1" },
		PolicyFor:    func(context.Context) CollabPolicy { return CollabPolicy{KnowledgeHandoff: true} },
	})
	raw, _ := json.Marshal(map[string]any{"summary": "a finding"})
	out, err := tool.Execute(context.Background(), raw)
	if err != nil {
		t.Fatal(err)
	}
	if out != noWorkspaceRefusal {
		t.Errorf("a caller holding no workspace got %q, want the session_start refusal", out)
	}
}

func TestShareFindings_IndexIsUsedOnlyForTheCallersWorkspace(t *testing.T) {
	wsA := t.TempDir()
	ix, err := memory.OpenIndex(wsA)
	if err != nil {
		t.Fatalf("OpenIndex: %v", err)
	}
	defer ix.Close()
	deps := ShareFindingsDeps{
		WorkspaceFor: func(ctx context.Context) string {
			if callerOf(ctx) == "a" {
				return wsA
			}
			return t.TempDir()
		},
		Index: func() *memory.Index { return ix },
	}
	if got := deps.forCall(callerCtx("a")).index; got != ix {
		t.Error("control: the caller on the index's own workspace lost it")
	}
	if got := deps.forCall(callerCtx("b")).index; got != nil {
		t.Errorf("a caller in another workspace was handed the index for %q", got.Workspace())
	}
}

func TestWorkspaceSessions_SwitchesAndBoundaryAreTheCallers(t *testing.T) {
	ws := NewWorkspaceSessions(func() string { return "/projects/the-connections" }, func() string { return "" }).
		WithCollabPolicyFor(func(ctx context.Context) CollabPolicy {
			on := callerOf(ctx) == "a"
			return CollabPolicy{Intents: on, Mailbox: on, CrossProject: on, PeerAwareness: on}
		})
	// The connection's own switches are all on: a resolver that consults them
	// instead of the caller's would report caller b as on.
	ws.collabPolicy = func() (bool, bool) { return true, true }
	ws.collabCrossProject = func() bool { return true }
	if sw := ws.resolveSwitches(callerCtx("a")); !sw.intents || !sw.mailbox || !sw.crossProject || !sw.peerAware {
		t.Errorf("caller a's switches are all on, got %+v", sw)
	}
	if sw := ws.resolveSwitches(callerCtx("b")); sw.intents || sw.mailbox {
		t.Errorf("caller b's project turns intents and mail off, yet got %+v", sw)
	}

	refused := errors.New("outside the caller's boundary")
	ws.WithBoundary(func(ctx context.Context, _ string) error {
		if callerOf(ctx) == "b" {
			return refused
		}
		return nil
	})
	if err := ws.checkBoundary(callerCtx("a"), "/x"); err != nil {
		t.Errorf("caller a's boundary admits the workspace, got %v", err)
	}
	if err := ws.checkBoundary(callerCtx("b"), "/x"); !errors.Is(err, refused) {
		t.Errorf("caller b's boundary refuses the workspace, got %v", err)
	}
}

func TestSessionStartBindCaller_BindsTheCallersProject(t *testing.T) {
	storeA := &topology.Store{}
	newTool := func() *SessionStart {
		ss := &SessionStart{
			gitPolicyFn:   func() GitPolicy { return GitPolicy{AllowPush: true} },
			collabFn:      func() (bool, int) { return true, 999 },
			lspLangFn:     func() string { return "go" },
			lspSkipNoteFn: func() string { return "skip" },
			pinProvFn:     func() PinProvenance { return PinProvenance{} },
			lspLangsFn:    func() []string { return nil },
			lspRoutedFn:   func() []string { return nil },
			xcodeHintFn:   func(context.Context, string) string { return "" },
			topo: func(ctx context.Context) *topology.Store {
				if callerOf(ctx) == "a" {
					return storeA
				}
				return nil
			},
		}
		return ss.WithCallerScope(SessionCallerScope{
			OnConnectionRoot: func(ctx context.Context) bool { return callerOf(ctx) == "a" },
			GitPolicy:        func(ctx context.Context) GitPolicy { return GitPolicy{AllowPush: callerOf(ctx) == "a"} },
			ProjectGit:       func(ctx context.Context) ProjectGitStatus { return ProjectGitStatus{Workspace: callerOf(ctx)} },
			Collab:           func(ctx context.Context) (bool, int) { return callerOf(ctx) == "a", 7 },
		})
	}

	a := newTool()
	a.bindCaller(callerCtx("a"))
	if a.lspLangFn == nil || a.xcodeHintFn == nil || a.pinProvFn == nil {
		t.Error("the connection's own caller lost the connection's LSP, Xcode or pin facts")
	}
	if a.topoNow == nil || a.topoNow() != storeA {
		t.Error("caller a was not bound to its own topology store")
	}

	b := newTool()
	b.bindCaller(callerCtx("b"))
	if p := b.gitPolicyFn(); p.AllowPush {
		t.Errorf("caller b was shown the connection's git policy: %+v", p)
	}
	if st := b.projectGitFn(); st.Workspace != "b" {
		t.Errorf("caller b's project status is %+v, want its own", st)
	}
	if on, budget := b.collabFn(); on || budget != 7 {
		t.Errorf("caller b's [collab] snapshot is (%v, %d), want its own (false, 7)", on, budget)
	}
	if b.lspLangFn != nil || b.lspLangsFn != nil || b.lspRoutedFn != nil || b.lspSkipNoteFn != nil || b.pinProvFn != nil || b.xcodeHintFn != nil {
		t.Error("a caller off the connection's root kept the connection's LSP, pin or Xcode facts")
	}
	if b.topoNow == nil || b.topoNow() != nil {
		t.Error("caller b was handed a topology store for a root with none open")
	}
}

// The git tool acts as the calling agent: the per-call identity wins over the
// connection's, and its answer is final, an empty one included.
func TestGitSessionIdentityIsTheCallers(t *testing.T) {
	g := NewGit(WriteDeps{}, nil).WithSession(func() string { return "conn-id" }, func() string { return "conn-name" })
	if g.sessionIDAt(callerCtx("a")) != "conn-id" || g.sessionNameAt(callerCtx("a")) != "conn-name" {
		t.Error("an unwired per-call identity did not fall back to the connection's")
	}
	g.WithSessionFor(callerOf, func(ctx context.Context) string { return "name-" + callerOf(ctx) })
	if got := g.sessionIDAt(callerCtx("b")); got != "b" {
		t.Errorf("caller b's git calls are keyed %q, want its own ID", got)
	}
	if got := g.sessionNameAt(callerCtx("b")); got != "name-b" {
		t.Errorf("caller b's git calls are named %q, want its own name", got)
	}
	if got := g.sessionIDAt(callerCtx("")); got != "" {
		t.Errorf("a caller with no identity was keyed as the connection (%q)", got)
	}
	if g := g.armRefGuard(callerCtx("b"), gitToolArgs{}, tierWrite); g.sessID != "b" || g.sessName != "name-b" {
		t.Errorf("the ref guard was armed as (%q, %q), not as caller b", g.sessID, g.sessName)
	}
}

// A caller with no identity of its own gets no peer-intent warning: with no ID
// to exclude, every intent, its own included, would read as a peer's.
func TestGitPeerIntentWarningNeedsTheCallersIdentity(t *testing.T) {
	g := NewGit(WriteDeps{}, nil).WithPeerIntents(func() bool { return true }, func() *collab.Store { return &collab.Store{} }, nil).
		WithSessionFor(callerOf, callerOf)
	if g.peerIntentWarnFn(callerCtx(""), "commit", tierWrite) != nil {
		t.Error("an identity-less caller was armed for a peer-intent warning")
	}
	if g.peerIntentWarnFn(callerCtx("b"), "commit", tierWrite) == nil {
		t.Error("control: caller b, with an identity, was not armed for the warning")
	}
}

// The peer-intent warning leaves out the intents filed under the caller's INTENT
// AUTHOR, the ID share_intent files them under, which is not always its session
// ID. The resolver's answer is final, an empty one included.
func TestGitPeerIntentWarning_ExcludesTheCallersIntentAuthor(t *testing.T) {
	sessionID := func(ctx context.Context) string { return "session-" + callerOf(ctx) }
	g := NewGit(WriteDeps{}, nil).
		WithPeerIntents(func() bool { return true }, func() *collab.Store { return &collab.Store{} }, nil).
		WithSessionFor(sessionID, callerOf)
	if got := g.intentAuthorAt(callerCtx("a")); got != "session-a" {
		t.Errorf("control: unwired, the intent author is %q, want the caller's session ID", got)
	}

	g.WithCallerScope(GitCallerScope{IntentAuthor: func(ctx context.Context) string {
		if callerOf(ctx) == "nobody" {
			return ""
		}
		return "mailbox-" + callerOf(ctx)
	}})
	if got := g.intentAuthorAt(callerCtx("a")); got != "mailbox-a" {
		t.Errorf("intent author = %q, want the caller's mailbox ID, not its session ID", got)
	}
	// With no ID its intents are filed under, every intent would read as a
	// peer's, so the warning is not armed, whatever the session ID says.
	if g.peerIntentWarnFn(callerCtx("nobody"), "commit", tierWrite) != nil {
		t.Error("a caller with no intent author was armed for a peer-intent warning")
	}
	if g.peerIntentWarnFn(callerCtx("a"), "commit", tierWrite) == nil {
		t.Error("control: a caller with an intent author was not armed for the warning")
	}
}
