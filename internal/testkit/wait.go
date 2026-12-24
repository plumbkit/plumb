package testkit

import (
	"testing"
	"time"
)

// Eventually polls ok until it holds, and fails the test with what when it does
// not within the given time.
func Eventually(t *testing.T, within time.Duration, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(within)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatal(what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}
