// Package unaudited is a fixture for TestCapConstantsAreAudited's control. It is
// never compiled into plumb: go ignores testdata directories.
package unaudited

// maxFooResults is a cap nobody has put in the audit table, which is exactly
// what the guard exists to catch.
const maxFooResults = 10

func local() int {
	// A function-local cap is a cap too; the real tree has two.
	const maxBarLines = 5
	return maxBarLines
}
