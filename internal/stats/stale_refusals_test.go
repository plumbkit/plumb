package stats

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/plumbkit/plumb/internal/toolerror"
)

func staleCall(at time.Time, session, msg, input string) Call {
	return Call{
		Tool: "edit_file", SessionID: session, Workspace: "/w", CalledAt: at, InputJSON: input, ErrorMsg: msg,
		ErrorKind: toolerror.KindUnreadOrStale, RemediationClass: toolerror.ClassReRead, ErrorRetryable: true,
	}
}

func TestStaleRefusals(t *testing.T) {
	db := openFailuresDB(t)
	base := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	calls := []Call{
		staleCall(base.Add(-time.Second), "before", "too early", `{}`),
		staleCall(base, "edge", "exactly at since", `{"expected_mtime":"2026-10-01T00:00:00Z"}`),
		staleCall(base.Add(time.Hour), "sha", "with a sha token", `{"expected_sha":"ab"}`),
		staleCall(base.Add(2*time.Hour), "none", "no token", `{"file_path":"/f"}`),
		staleCall(base.Add(3*time.Hour), "empty", "empty tokens are no token", `{"expected_mtime":"","expected_sha":""}`),
		staleCall(base.Add(4*time.Hour), "junk", "an unparseable record", `{"expected_mtime": tru`),
		// Other failures and successes are not stale-read refusals.
		{Tool: "git", SessionID: "x", Workspace: "/w", CalledAt: base.Add(time.Hour), ErrorKind: toolerror.KindGitPolicy, RemediationClass: toolerror.ClassEnablePolicy, ErrorMsg: "policy"},
		{Tool: "read_file", SessionID: "x", Workspace: "/w", CalledAt: base.Add(time.Hour), Success: true},
	}
	calls[1].LogicalAgent = "agent-7"
	for _, c := range calls {
		if err := db.Record(c); err != nil {
			t.Fatalf("Record: %v", err)
		}
	}

	got, err := db.StaleRefusals(base)
	if err != nil {
		t.Fatalf("StaleRefusals: %v", err)
	}
	sessions := make([]string, 0, len(got))
	token := map[string]bool{}
	for _, r := range got {
		sessions = append(sessions, r.SessionID)
		token[r.SessionID] = r.PassedToken
	}
	want := []string{"edge", "sha", "none", "empty", "junk"}
	if len(sessions) != len(want) {
		t.Fatalf("sessions = %v, want %v (since is inclusive, only unread_or_stale, oldest first)", sessions, want)
	}
	for i := range want {
		if sessions[i] != want[i] {
			t.Fatalf("sessions = %v, want %v", sessions, want)
		}
	}
	for session, wantToken := range map[string]bool{"edge": true, "sha": true, "none": false, "empty": false, "junk": false} {
		if token[session] != wantToken {
			t.Errorf("PassedToken[%s] = %v, want %v", session, token[session], wantToken)
		}
	}
	if got[0].LogicalAgent != "agent-7" || got[0].Message != "exactly at since" || got[0].Workspace != "/w" || got[0].Tool != "edit_file" {
		t.Errorf("row not carried through: %+v", got[0])
	}
	if !got[0].At.Equal(base) {
		t.Errorf("At = %v, want %v", got[0].At, base)
	}

	// Control: a zero since reads every row, so the exclusion above was the
	// window's doing.
	all, err := db.StaleRefusals(time.Time{})
	if err != nil || len(all) != len(want)+1 {
		t.Fatalf("zero since: %d rows, %v; want %d", len(all), err, len(want)+1)
	}
	var nilDB *DB
	if rows, err := nilDB.StaleRefusals(base); rows != nil || err != nil {
		t.Errorf("a nil DB has no refusals: %v %v", rows, err)
	}
}

func TestOpenReadOnlyAt(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_DATA_HOME", dir)
	db, err := Open()
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Record(staleCall(time.Now(), "s", "m", `{}`)); err != nil {
		t.Fatal(err)
	}
	path := DBPathFor()
	db.Close()

	// An explicit path is read wherever it is, whatever the data dir says.
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	ro, err := OpenReadOnlyAt(path)
	if err != nil || ro == nil {
		t.Fatalf("OpenReadOnlyAt(%s) = %v, %v", path, ro, err)
	}
	defer ro.Close()
	if rows, err := ro.StaleRefusals(time.Time{}); err != nil || len(rows) != 1 {
		t.Fatalf("rows = %v, %v; want the one recorded refusal", rows, err)
	}
	// Control: the default open now looks in the other data dir and finds nothing.
	if none, err := OpenReadOnly(); none != nil || err != nil {
		t.Errorf("OpenReadOnly at an empty data dir = %v, %v; want nil, nil", none, err)
	}
	// A missing file is (nil, nil), as for OpenReadOnly.
	if none, err := OpenReadOnlyAt(filepath.Join(dir, "nope.db")); none != nil || err != nil {
		t.Errorf("a missing file = %v, %v; want nil, nil", none, err)
	}
}
