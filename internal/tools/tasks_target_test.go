package tools

import (
	"strings"
	"testing"
)

// run_task's target takes several shell-safe words (PLAN-604): refusing
// `./a/ ./b/` sent agents to a native shell for the commonest scoped run.
func TestValidateTaskTargets(t *testing.T) {
	ok := []string{"", "./internal/tools/", "./a/ ./b/", "./a/\t./b/", "pkg/x:Test"}
	for _, target := range ok {
		if err := validateTaskTargets(target); err != nil {
			t.Errorf("validateTaskTargets(%q) = %v, want accepted", target, err)
		}
	}
	bad := []struct{ target, mention string }{
		{"./a/ ./b;rm", `"./b;rm"`},
		{"$(id)", `"$(id)"`},
		{"./a/ 'quoted'", `"'quoted'"`},
		{strings.Repeat("./a/ ", maxTaskTargets+1), "at most 32"},
		// Several words take operands only: a flag could take the next word as
		// its value (`-o /elsewhere ./pkg`).
		{"-o /tmp/x ./pkg", `"-o" is a flag`},
		{"./pkg -exec", `"-exec" is a flag`},
		// Only whitespace is refused, never read as "no target".
		{"   ", "only whitespace"},
		{"\u00a0", "only whitespace"}, // a no-break space: strings.Fields drops it
	}
	// A single word keeps the old rule, a leading "-" included.
	if err := validateTaskTargets("-short"); err != nil {
		t.Errorf("a single flag-like word was refused: %v", err)
	}
	for _, tc := range bad {
		err := validateTaskTargets(tc.target)
		if err == nil || !strings.Contains(err.Error(), tc.mention) {
			t.Errorf("validateTaskTargets(%q) = %v, want an error naming %s", tc.target, err, tc.mention)
		}
	}
}

func TestRunTaskArgs_ValidateUsesTheWordRule(t *testing.T) {
	if err := (runTaskArgs{Slot: "test", Target: "./a/ ./b/"}).validate(); err != nil {
		t.Fatalf("two packages refused: %v", err)
	}
	if err := (runTaskArgs{Slot: "test", Target: "./a/ ;"}).validate(); err == nil {
		t.Fatal("a word with a metacharacter was accepted")
	}
}
