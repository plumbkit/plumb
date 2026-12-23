package textdiff

import (
	"math/rand/v2"
	"testing"
)

func TestReverseUndoesAUnifiedDiff(t *testing.T) {
	r := rand.New(rand.NewPCG(1, 2))
	const random = 500
	pairs := make([][2]string, 0, random+4)
	pairs = append(pairs, [2]string{"", "a\n"}, [2]string{"a\n", ""}, [2]string{"a\nb", "a\nc\n"}, [2]string{"-x\n+y\n", "+y\n-x\n"})
	for range random {
		before := randomText(r)
		pairs = append(pairs, [2]string{before, mutateText(r, before)})
	}
	for _, p := range pairs {
		back, err := Apply(p[1], Reverse(Unified(p[0], p[1])))
		if err != nil || back != p[0] {
			t.Fatalf("Reverse(%q -> %q) gave %q, %v", p[0], p[1], back, err)
		}
	}
}
