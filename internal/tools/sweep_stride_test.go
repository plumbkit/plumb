package tools

// raceSweepThinning is how much sparser a guarded budget sweep samples under the
// race detector, which makes each sample about 24 times slower. The max_bytes
// sweep took 460 s of internal/tools' 867 s under -race (CI's race job allows
// 1500 s for the run). The concurrency a sample exercises does not depend on
// the budget: Collect fans its index call-site reads out to the same
// goroutines at every max_bytes, so every sample runs the same concurrent
// paths, and fewer samples lose no race coverage. The plain test job runs every sample on both
// operating systems (PLAN-568).
//
// Only a sweep that asserts it reached each of its outcomes may use it, so that
// a stride too coarse fails instead of passing vacuously. Under -race the
// max_bytes sweep still reaches all its outcomes at 16 and misses one at 24;
// 4 keeps that margin.
const raceSweepThinning = 4

// sweepStride is a guarded budget sweep's step: step itself, or
// raceSweepThinning times it under the race detector.
func sweepStride(step int) int {
	if raceEnabled {
		return step * raceSweepThinning
	}
	return step
}
