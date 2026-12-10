package tools

import "testing"

// TestMutationTestArgs_TargetTakesSeveralPackages: a mutant in a helper two
// packages share is scoped to both in one run, the way run_task's target is.
func TestMutationTestArgs_TargetTakesSeveralPackages(t *testing.T) {
	a := mutationTestArgs{
		Mutants:    []mutantSpec{{Path: "f", Old: "a", New: "b"}},
		TestTarget: "./internal/tools/ ./internal/stats/",
	}.withDefaults()
	if err := a.validate(); err != nil {
		t.Fatalf("two packages refused: %v", err)
	}
}
