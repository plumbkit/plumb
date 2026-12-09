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
		name       string
		peerBefore bool
	}{
		{"restore re-recorded", false},
		{"an earlier change keeps its warning", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := newMutationEnv(t, "alpha\n")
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
			if warns != tc.peerBefore {
				t.Errorf("read_file would warn = %v, want %v (recorded %d, on disk %d)",
					warns, tc.peerBefore, recorded, statMtime(lockPathKey(env.file)))
			}
		})
	}
}
