package tools

// raceSweepThinning is how much sparser a budget sweep samples under the race
// detector. The sweeps (context_for_task across max_bytes, the context hint
// across its byte budget) are sequential byte accounting: they start no
// goroutines of their own, so the race detector finds nothing in them that one
// pass over the same code does not, and it makes each sample about 24 times
// slower. The max_bytes sweep alone took 460 s of internal/tools' 867 s under
// -race, over half of CI's race-job budget. The plain test job runs every
// sample on both operating systems, and each sweep still asserts it saw every
// outcome, so a stride too coarse to reach one fails instead of passing
// vacuously (PLAN-568).
const raceSweepThinning = 8

// sweepStride is a budget sweep's step: step itself, or raceSweepThinning
// times it under the race detector.
func sweepStride(step int) int {
	if raceEnabled {
		return step * raceSweepThinning
	}
	return step
}
