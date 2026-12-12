// Package unaudited is a fixture for TestCapConstantsAreAudited's control. It is
// never compiled into plumb: go ignores testdata directories.
package unaudited

// maxFooResults is a cap nobody has put in the audit table, which is exactly
// what the guard exists to catch.
const maxFooResults = 10

// Two more spellings of a cap, each of which an earlier pattern missed: a name
// that ends in Limit or Cap without "max" in it, and one that opens with "max"
// and ends in no unit.
const (
	fooSampleLimit = 10
	fooScanCap     = 5000
	maxFooPerGroup = 3
)

// The spellings the first three missed: a budget, a ceiling, an areas count and a
// per-subject count. The count of areas is the one the real tree cut a result at
// with no notice.
const (
	fooBudget     = 2000
	fooCeiling    = 250
	fooAreas      = 3
	fooPerSubject = 5
)

func local() int {
	// A function-local cap is a cap too; the real tree has two.
	const maxBarLines = 5
	return maxBarLines
}
