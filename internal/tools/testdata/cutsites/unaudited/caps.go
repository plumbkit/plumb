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

func local() int {
	// A function-local cap is a cap too; the real tree has two.
	const maxBarLines = 5
	return maxBarLines
}
