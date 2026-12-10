package tools

import (
	"os"
	"testing"
	"time"
)

// A file this session wrote, mutated and restored by mutation_test, must not
// read back as "changed on disk since plumb last wrote it" afterwards: the
// restore is plumb's own SHA-verified write. A change made BEFORE the run
// (here an mtime bump the tracker never saw) keeps its warning: the control.
func TestMutationTest_OwnRestoreIsNotReportedAsAPeerEdit(t *testing.T) {
	for _, tc := range []struct {
		name                   string
		peerBefore, peerDuring bool
	}{
		{"restore re-recorded", false, false},
		{"an earlier change keeps its warning", true, false},
		// An edit made while the mutant is on disk is overwritten by the
		// restore; re-recording would hide that it ever happened.
		{"a change during the run keeps its warning", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := newMutationEnv(t, "alpha\n")
			if tc.peerDuring {
				// Only once the mutant is on disk: the baseline run must not touch it.
				env.installScript(t, env.testScript,
					`grep -q beta "$(dirname "$0")/target.txt" && touch -m -t 203001010000 "$(dirname "$0")/target.txt"; exit 0`)
			}
			w := NewWriteTracker()
			w.Record(env.file)
			env.tool.deps.Writes = w
			if tc.peerBefore {
				later := time.Now().Add(time.Hour)
				if err := os.Chtimes(env.file, later, later); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := env.run(t, "alpha", "beta"); err != nil {
				t.Fatal(err)
			}
			recorded, _ := w.WroteMtime(env.file)
			warns := statMtime(lockPathKey(env.file)) != recorded
			if want := tc.peerBefore || tc.peerDuring; warns != want {
				t.Errorf("read_file would warn = %v, want %v (recorded %d, on disk %d)",
					warns, want, recorded, statMtime(lockPathKey(env.file)))
			}
		})
	}
}
