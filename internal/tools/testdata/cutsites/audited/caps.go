// Package audited is the other half of TestCapConstantsAreAudited's control: the
// same shape of declaration, with every cap already in the table passed to the
// scan, which must therefore report nothing.
package audited

const maxFooResults = 10

// notACap has a name the guard does not read as a cap, so it is never reported.
const retryLimit = 3
