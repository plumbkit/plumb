package tools

import (
	"context"
	"testing"
)

func TestAppendXcodeHint(t *testing.T) {
	if got := appendXcodeHint(context.Background(), "empty", "file:///App.swift", func(_ context.Context, uri string) string {
		return " hint for " + uri
	}); got != "empty hint for file:///App.swift" {
		t.Fatalf("got %q", got)
	}
	if got := appendXcodeHint(context.Background(), "empty", "", nil); got != "empty" {
		t.Fatalf("nil callback changed result: %q", got)
	}
}
