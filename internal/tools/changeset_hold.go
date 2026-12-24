package tools

// changeset_hold.go — short holds on the functions a peer is drafting.
//
// A hold is not a lock anybody takes. It is read off the peers' open change sets when a
// write is about to land: a set changed within the hold window holds the functions its
// drafts change. A write to one of them is refused, with who holds it and until when, and
// the holder is told once. A write to another function of the same file goes through.
//
// Nothing has to be released. The hold ends with the set, with its owner's session, or
// when the set has been idle for the window. It never protects the drafts themselves,
// which is why it can be this loose: commit compares every file with what it was staged
// from and refuses two changes to one function, so an override, a lapsed hold or a writer
// outside plumb costs the holder a refused commit and never an overwritten change.
//
// Imports and everything else outside a function or type are not held: agents edit them
// constantly and harmlessly.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/plumbkit/plumb/internal/coord"
	"github.com/plumbkit/plumb/internal/fsync"
	"github.com/plumbkit/plumb/internal/textfmt"
	"github.com/plumbkit/plumb/internal/toolerror"
	"github.com/plumbkit/plumb/internal/topology"
)

// HoldHooks is what holds need from the daemon. The zero value holds nothing.
type HoldHooks struct {
	// Window is how long after its last change a set still holds functions. 0 is off.
	Window func(ctx context.Context) time.Duration
	// Name is the calling agent's name as peers can address it, or "".
	Name func(ctx context.Context) string
	// Live reports whether an agent of that name is connected.
	Live func(name string) bool
	// Note sends a message from the calling agent and reports whether it was sent.
	Note func(ctx context.Context, to, body string) bool
}

func (d WriteDeps) holdWindow(ctx context.Context) time.Duration {
	if d.Holds.Window == nil {
		return 0
	}
	return d.Holds.Window(ctx)
}

func (h HoldHooks) name(ctx context.Context) string {
	if h.Name == nil {
		return ""
	}
	return h.Name(ctx)
}

func (h HoldHooks) note(ctx context.Context, to, body string) bool {
	return h.Note != nil && to != "" && h.Note(ctx, to, body)
}

// waiter is the record of one agent refused over one staged file. It is kept in the
// holder's set directory, so that it ends with the set.
type waiter struct {
	Name     string `json:"name"` // who to tell when the hold ends
	Path     string `json:"path"`
	Held     string `json:"held"`
	Told     bool   `json:"told"` // the holder got the note
	Override bool   `json:"override"`
}

func (cs *changeSet) waitersDir() string { return filepath.Join(cs.dir, "waiting-"+cs.ID) }

// waiterPath names the record by the file's number first, so that one file's waiters can
// be listed.
func (cs *changeSet) waiterPath(f *stagedFile, who ChangeSetCaller) string {
	key := ""
	if len(who.Owners) > 0 {
		key = who.Owners[0]
	}
	return filepath.Join(cs.waitersDir(), strconv.Itoa(f.N)+"-"+shortHash(key)+".json")
}

func readWaiter(path string) (waiter, bool) {
	var w waiter
	data, err := os.ReadFile(path) //nolint:gosec // G304: a hashed name under plumb's own state directory
	if err != nil || json.Unmarshal(data, &w) != nil {
		return waiter{}, false
	}
	return w, true
}

// writeWaiter uses Mkdir and not MkdirAll: a set committed meanwhile must not come back as
// an empty directory.
func (cs *changeSet) writeWaiter(path string, w waiter) error {
	if err := os.Mkdir(cs.waitersDir(), 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	data, err := json.Marshal(w)
	if err != nil {
		return err
	}
	return fsync.AtomicWrite(path, data, fsync.Options{Mode: 0o600, Label: "change set waiter"})
}

// refuseHeld refuses a write that changes path from before to after where it meets a
// peer's hold. before is nil for a file the write creates, after for one it removes. Call
// it before the first byte is written.
func (d WriteDeps) refuseHeld(ctx context.Context, tool, path string, before, after []byte) error {
	if d.stageHeld != nil {
		return d.stageHeld(ctx, tool, path, before, after)
	}
	window := d.holdWindow(ctx)
	if window <= 0 || d.ChangeSetFor == nil {
		return nil
	}
	who := d.ChangeSetFor(ctx)
	holders := holdersOf(who, path, window)
	if len(holders) == 0 {
		return nil
	}
	own := d.ownDraft(ctx, who, path)
	mine := d.touched(ctx, path, before, after)
	for _, h := range holders {
		theirs, ok := d.draftTouched(ctx, h.set, h.file)
		if !ok {
			continue
		}
		held := heldPart(h.file, theirs, mine, before == nil)
		// Two sets that already meet in this file have been through this, or one of them
		// lapsed. Which lands first is then for commit to decide, not for a hold.
		if held == "" || (own != nil && coord.Overlap(*own, theirs) == coord.Same) || !d.live(h.set) {
			continue
		}
		if err := d.refuseWaiter(ctx, tool, who, h, held, window); err != nil {
			return err
		}
	}
	return nil
}

// refuseHeldFile is refuseHeld for a write that replaces or removes the file at path.
func (d WriteDeps) refuseHeldFile(ctx context.Context, tool, path string, after []byte) error {
	if d.holdWindow(ctx) <= 0 {
		return nil
	}
	before, err := os.ReadFile(path) //nolint:gosec // G304: the path the write itself is about to use
	if err != nil && !os.IsNotExist(err) {
		return ioFailure(fmt.Errorf("%s: %w", tool, err))
	}
	return d.refuseHeld(ctx, tool, path, before, after)
}

// refuseHeldOps is refuseHeld for the files of one transaction.
func (d WriteDeps) refuseHeldOps(ctx context.Context, prepared []txPrepared) error {
	for _, p := range prepared {
		var before []byte
		if p.existed {
			before = []byte(p.before)
		}
		if err := d.refuseHeld(ctx, "transaction_apply", p.path, before, []byte(p.after)); err != nil {
			return err
		}
	}
	return nil
}

func (d WriteDeps) live(cs *changeSet) bool {
	return cs.OwnerName != "" && d.Holds.Live != nil && d.Holds.Live(cs.OwnerName)
}

type holder struct {
	set  *changeSet
	file *stagedFile
}

// holdersOf is the peers' sets that have path staged and are still within the window.
func holdersOf(who ChangeSetCaller, path string, window time.Duration) []holder {
	var out []holder
	for _, cs := range changeSetsIn(who.Workspace) {
		if slices.Contains(who.Owners, cs.Owner) || time.Since(cs.Touched) >= window {
			continue
		}
		if f := cs.file(path); f != nil {
			out = append(out, holder{set: cs, file: f})
		}
	}
	return out
}

// ownDraft is what the caller's own set changes in path, or nil.
func (d WriteDeps) ownDraft(ctx context.Context, who ChangeSetCaller, path string) *coord.Result {
	cs, err := findChangeSet(who)
	if err != nil || cs == nil {
		return nil
	}
	f := cs.file(path)
	if f == nil {
		return nil
	}
	r, ok := d.draftTouched(ctx, cs, f)
	if !ok {
		return nil
	}
	return &r
}

func (d WriteDeps) draftTouched(ctx context.Context, cs *changeSet, f *stagedFile) (coord.Result, bool) {
	base, baseErr := cs.base(f)
	draft, draftErr := cs.draft(f)
	if baseErr != nil || draftErr != nil {
		return coord.Result{}, false // mid-write or committed meanwhile: nothing to hold on
	}
	return d.touched(ctx, f.Path, []byte(base), []byte(draft)), true
}

// touched maps a change with the symbols parsed from its own pre-write bytes. The stored
// index may describe other bytes: a peer's base is by nature an older version of the file.
func (d WriteDeps) touched(ctx context.Context, path string, before, after []byte) coord.Result {
	var idx coord.Index
	if d.StaleSymbols.Index != nil {
		if store := d.StaleSymbols.Index(ctx); store != nil {
			idx = parsedIndex{store: store, src: before}
		}
	}
	return coord.Map(ctx, idx, lockPathKey(path), before, after)
}

// parsedIndex is a coord.Index of one version of one file.
type parsedIndex struct {
	store *topology.Store
	src   []byte
}

func (p parsedIndex) IndexedContentHash(context.Context, string) (string, bool, error) {
	return sha256OfString(string(p.src)), true, nil
}

func (p parsedIndex) SymbolsInFile(ctx context.Context, path string) ([]topology.Node, error) {
	return p.store.ExtractSource(ctx, path, p.src)
}

// heldPart words what mine and theirs have in common, or "" when the write is free.
func heldPart(f *stagedFile, theirs, mine coord.Result, creates bool) string {
	switch {
	case f.Base == "" && creates:
		return "the new file"
	case coord.Overlap(theirs, mine) != coord.Same:
		return ""
	case theirs.Degraded != "" || mine.Degraded != "":
		return describeLines(theirs.Ranges)
	}
	names := theirs.Symbols()
	return describeNames(slices.DeleteFunc(mine.Symbols(), func(n string) bool { return !slices.Contains(names, n) }))
}

// refuseWaiter records the caller as waiting, tells the holder the first time, and returns
// the refusal. It returns nil when the caller has overridden this hold.
func (d WriteDeps) refuseWaiter(ctx context.Context, tool string, who ChangeSetCaller, h holder, held string, window time.Duration) error {
	rel := relTo(h.set.Workspace, h.file.Path)
	record := h.set.waiterPath(h.file, who)
	w, known := readWaiter(record)
	if w.Override {
		return nil
	}
	until := h.set.Touched.Add(window).Local().Format("15:04:05")
	if !known {
		w = waiter{Name: d.Holds.name(ctx), Path: rel, Held: held}
		w.Told = d.Holds.note(ctx, h.set.OwnerName, fmt.Sprintf(
			"[sent by plumb] I am waiting to change %s in %s, which your open change set %s is changing. Commit or discard it when you can, "+
				"or reply to agree who goes first. Your hold lapses at %s unless you keep working on the set.", held, rel, h.set.ID, until))
		if err := h.set.writeWaiter(record, w); err != nil {
			slog.Warn("change set: cannot record a waiting agent", "set", h.set.ID, "err", err)
		}
	}
	next := fmt.Sprintf("Retry then, after reading the file again (check_messages with wait_seconds waits; %s has been told, and you get a message when it ends).", h.set.peerName())
	if !w.Told {
		next = fmt.Sprintf("Retry then, after reading the file again. %s could not be told.", h.set.peerName())
	}
	return toolerror.Wrap(&editLogicErr{fmt.Errorf(
		"%s: %s in %s is held by %s, who is changing it in change set %s (open %s, last change %s ago). Nothing was written.\n"+
			"The hold ends when they commit or discard, and at %s if they stop working on it. %s\n"+
			"The rest of the file is free. To write anyway: change_set override with this path, then repeat the call",
		tool, held, rel, h.set.peerName(), h.set.ID, sinceShort(h.set.Opened), sinceShort(h.set.Touched), until, next)},
		toolerror.KindHeldByPeer, toolerror.ClassRetryAfterWait)
}

func sinceShort(t time.Time) string { return time.Since(t).Round(time.Second).String() }

// override lifts, for the caller, the holds on path that have refused it.
func (t *ChangeSetTool) override(ctx context.Context, who ChangeSetCaller, arg string) (string, error) {
	if arg == "" {
		return "", badArgument(errors.New("change_set override: path is required"))
	}
	path, err := t.deps.resolvePath(ctx, arg)
	if err != nil {
		return "", fmt.Errorf("change_set: %w", err)
	}
	var names []string
	for _, h := range holdersOf(who, path, changeSetMaxAge) {
		record := h.set.waiterPath(h.file, who)
		w, ok := readWaiter(record)
		if !ok {
			continue
		}
		w.Override = true
		if err := h.set.writeWaiter(record, w); err != nil {
			return "", ioFailure(fmt.Errorf("change_set override: %w", err))
		}
		told := " (could not be told)"
		if t.deps.Holds.note(ctx, h.set.OwnerName, fmt.Sprintf(
			"[sent by plumb] I am going ahead with my change to %s in %s without waiting for your change set %s. If mine lands first, your commit "+
				"will refuse that file and print your diff to re-apply; nothing of yours is lost.", w.Held, w.Path, h.set.ID)) {
			told = " (told)"
		}
		names = append(names, h.set.peerName()+told)
	}
	if len(names) == 0 {
		return "", badArgument(fmt.Errorf("change_set override: no hold on %q has refused you, so there is nothing to override", arg))
	}
	return fmt.Sprintf("the hold on %s no longer stops you: %s. Repeat your write. Whoever lands second has to re-apply that file.",
		arg, strings.Join(names, ", ")), nil
}

// waitersOf returns the agents still waiting for f, or for any file when f is nil.
func (cs *changeSet) waitersOf(f *stagedFile) []waiter {
	pattern := "*.json"
	if f != nil {
		pattern = strconv.Itoa(f.N) + "-" + pattern
	}
	records, _ := filepath.Glob(filepath.Join(cs.waitersDir(), pattern)) // the only error is a bad pattern
	var out []waiter
	for _, r := range records {
		if w, ok := readWaiter(r); ok && !w.Override && w.Name != "" {
			out = append(out, w)
		}
	}
	return out
}

// tellFreed tells waiting agents that a hold ended. how is what became of the drafts.
func (d WriteDeps) tellFreed(ctx context.Context, set string, waiting []waiter, how string) {
	for _, w := range waiting {
		d.Holds.note(ctx, w.Name, fmt.Sprintf("[sent by plumb] %s in %s is free: I %s change set %s. Read the file again, then retry your change.",
			w.Held, w.Path, how, set))
	}
}

// waitingLine tells the holder, in status, who waits for the set.
func (cs *changeSet) waitingLine() string {
	waiting := cs.waitersOf(nil)
	lines := make([]string, 0, len(waiting))
	for _, w := range waiting {
		lines = append(lines, fmt.Sprintf("%s for %s in %s", textfmt.Ellipsis(textfmt.TerminalSafeLine(w.Name), maxWriterName), w.Held, w.Path))
	}
	if len(lines) == 0 {
		return ""
	}
	return "waiting on this set: " + joinCappedNames(lines, maxPeerSets) + "\n"
}
