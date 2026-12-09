package tools

import (
	"context"
	"strings"
	"testing"
	"time"
)

// The binary row prints what the probe says, and is absent when nothing is
// wired or the probe has nothing to say (PLAN-601).
func TestDaemonInfo_BinaryOnDiskRow(t *testing.T) {
	for _, c := range []struct {
		name  string
		probe func() string
		want  string
	}{
		{"replaced", func() string { return "REPLACED at 2026-12-09T09:01:00Z" }, "\nbinary on disk: REPLACED at 2026-12-09T09:01:00Z"},
		{"unwired", nil, ""},
		{"empty", func() string { return "" }, ""},
	} {
		d := NewDaemonInfo("", "swift-falcon", "1.2.3", time.Now())
		if c.probe != nil {
			d = d.WithBinaryOnDisk(c.probe)
		}
		out, err := d.Execute(context.Background(), nil)
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if c.want == "" {
			if strings.Contains(out, "binary on disk:") {
				t.Errorf("%s: row present:\n%s", c.name, out)
			}
			continue
		}
		if !strings.Contains(out, c.want) {
			t.Errorf("%s: want %q in:\n%s", c.name, c.want, out)
		}
	}
}
