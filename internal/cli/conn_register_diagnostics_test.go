package cli

import (
	"os"
	"strings"
	"testing"
)

// The tool is only as truthful as its wiring: registered without the lookup it
// would fall back to the unknown-routing wording on every connection.
func TestDiagnosticsIsRegisteredWithTheRoutedLanguageLookup(t *testing.T) {
	src, err := os.ReadFile("conn_register.go")
	if err != nil {
		t.Fatalf("reading conn_register.go: %v", err)
	}
	body := registerAllToolsBody(string(src))
	if body == "" {
		t.Fatal("could not locate registerAllTools in conn_register.go — was it renamed?")
	}
	var diagnosticsLine string
	for _, line := range strings.Split(body, "\n") {
		if strings.Contains(line, "tools.NewDiagnosticsWithOpener(") {
			diagnosticsLine = line
		}
	}
	if diagnosticsLine == "" {
		t.Fatal("diagnostics is not registered in registerAllTools")
	}
	if !strings.Contains(diagnosticsLine, "WithRoutedLanguage(s.sessionProxy.RoutedLanguage)") {
		t.Errorf("diagnostics is registered without the routing lookup, so a clean verdict cannot say where a file went:\n%s", diagnosticsLine)
	}
}
