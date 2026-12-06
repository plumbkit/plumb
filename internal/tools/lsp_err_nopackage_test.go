package tools

import (
	"errors"
	"strings"
	"testing"
)

// TestQueryErr_NoPackageMetadataNamesBuildConstraints is PLAN-567's finding:
// find_references on an //go:build integration file got gopls's "no package
// metadata" refusal with a hint blaming a stale index. Both hint flavours now
// name build constraints instead, and leave other errors alone.
func TestQueryErr_NoPackageMetadataNamesBuildConstraints(t *testing.T) {
	gopls := errors.New("no package metadata for file file:///ws/smoke_integration_test.go")
	for _, symbol := range []string{"TestSmoke", ""} {
		got := queryErr("find_references", symbol, gopls).Error()
		for _, want := range []string{"no package metadata", "build constraint", "search_in_files", "not a stale index"} {
			if !strings.Contains(got, want) {
				t.Errorf("symbol %q: hint lacks %q:\n%s", symbol, want, got)
			}
		}
		if strings.Contains(got, "call diagnostics") || strings.Contains(got, "0-based") {
			t.Errorf("symbol %q: the stale-index or coordinate hint still fires:\n%s", symbol, got)
		}
		if !errors.Is(queryErr("find_references", symbol, gopls), gopls) {
			t.Errorf("symbol %q: the server's error is no longer wrapped", symbol)
		}
	}
	other := queryErr("find_references", "Foo", errors.New("no identifier found")).Error()
	if strings.Contains(other, "build constraint") || !strings.Contains(other, "stale") {
		t.Errorf("an unrelated error got the no-package hint, or lost its own:\n%s", other)
	}
}
