// Package audited is the other half of TestCapConstantsAreAudited's control: the
// same shape of declaration, with every cap already in the table passed to the
// scan, which must therefore report nothing.
package audited

const maxFooResults = 10

// retryCount has a name the guard does not read as a cap (it ends in neither a
// unit nor Limit or Cap, and does not open with max), so it is never reported.
const retryCount = 3

// operatorName and perimeterWidth hold "per" without a capitalised unit after it,
// and budgetless and areasize end in neither Budget nor Areas, so none is a cap.
const (
	operatorName   = "x"
	perimeterWidth = 4
	budgetless     = 1
	areasize       = 2
)
