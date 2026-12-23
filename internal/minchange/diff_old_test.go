package minchange

import "testing"

func TestParseUnifiedDiffOldRange(t *testing.T) {
	for header, want := range map[string][2]int{
		"@@ -5,3 +5,4 @@":      {5, 3},
		"@@ -7 +7 @@ func x()": {7, 1},
		"@@ -9,0 +10,2 @@":     {9, 0},
		"@@ nonsense":          {1, 1},
	} {
		h := ParseUnifiedDiff("diff --git a/f b/f\n" + header + "\n").Files[0].Hunks[0]
		if got := [2]int{h.OldStart, h.OldCount}; got != want {
			t.Errorf("%q: old range %v, want %v", header, got, want)
		}
	}
}
