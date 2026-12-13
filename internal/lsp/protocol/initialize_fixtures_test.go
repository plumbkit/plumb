package protocol

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

// The files under testdata/initialize are the initialize results nine language
// servers returned to plumb's own handshake (ClientCapabilitiesFor(false), which
// advertises textDocument.callHierarchy and window.workDoneProgress), each
// captured on a developer machine by a throwaway client that answered
// client/registerCapability, client/unregisterCapability and
// window/workDoneProgress/create. They were first recorded on 2026-12-11 under a
// handshake that advertised neither capability and re-recorded on 2026-12-13
// under the current one: eight servers returned the same capabilities, and
// typescript-language-server alone gained callHierarchyProvider. The capabilities
// objects are the servers' own, verbatim, with these exceptions:
//
//   - gopls reports its version as a JSON blob of build information; the
//     fixture keeps the module version (v0.24.0) in its place.
//   - kotlin-lsp's experimental.indexDir and experimental.logFile held paths on
//     the recording machine; both are replaced with a placeholder. Neither is a
//     capability.
//   - pyright, sourcekit-lsp, typescript-language-server and
//     vscode-html-language-server return no serverInfo, so their fixtures carry
//     none, and the three that report no version are named "unreported". The
//     typescript-language-server version (6.1.0) came from its --version.
//
// Because the handshake is plumb's, two cells depend on what plumb declares: a
// handshake that declares textDocument.callHierarchy makes
// typescript-language-server declare callHierarchyProvider, and one that declares
// rename.prepareSupport makes gopls declare prepareProvider. Nothing here
// asserts what those servers do when asked.

// fixtureServers lists the fixtures in the column order of the capability matrix
// below.
var fixtureServers = []struct{ column, file string }{
	{"go", "gopls-0.24.0.json"},
	{"python", "pyright-langserver-unreported.json"},
	{"typescript", "typescript-language-server-6.1.0.json"},
	{"rust", "rust-analyzer-1.100.1.json"},
	{"zig", "zls-0.17.0.json"},
	{"swift", "sourcekit-lsp-unreported.json"},
	{"kotlin", "kotlin-lsp-ILS-271.3588.0.json"},
	{"java", "jdtls-1.63.0-SNAPSHOT.json"},
	{"html", "vscode-html-language-server-unreported.json"},
}

// capabilityMatrix is the declared-capability matrix of the design, one row per
// operation and one letter per server in fixtureServers order: Y declared, - not
// declared. The first five rows are declared by all nine servers.
var capabilityMatrix = []struct {
	op       string
	declared func(*ServerCapabilities) bool
	row      string
}{
	{"definition", func(c *ServerCapabilities) bool { return declared(c.DefinitionProvider) }, "YYYYYYYYY"},
	{"references", func(c *ServerCapabilities) bool { return declared(c.ReferencesProvider) }, "YYYYYYYYY"},
	{"hover", func(c *ServerCapabilities) bool { return declared(c.HoverProvider) }, "YYYYYYYYY"},
	{"documentSymbol", func(c *ServerCapabilities) bool { return declared(c.DocumentSymbolProvider) }, "YYYYYYYYY"},
	{"rename", (*ServerCapabilities).RenameEnabled, "YYYYYYYYY"},
	{"workspaceSymbol", func(c *ServerCapabilities) bool { return declared(c.WorkspaceSymbolProvider) }, "YYYYYYYY-"},
	{"callHierarchy", (*ServerCapabilities).CallHierarchyEnabled, "YYYY-YYY-"},
	{"typeHierarchy", func(c *ServerCapabilities) bool { return declared(c.TypeHierarchyProvider) }, "Y----YYY-"},
	{"prepareRename", (*ServerCapabilities).PrepareRenameEnabled, "-Y-YYYYY-"},
	{"pullDiagnostics", (*ServerCapabilities).PullDiagnosticsEnabled, "---Y--Y-Y"},
	{"formatting", func(c *ServerCapabilities) bool { return declared(c.DocumentFormattingProvider) }, "Y-YYYYYY-"},
	{"codeAction", func(c *ServerCapabilities) bool { return declared(c.CodeActionProvider) }, "YYYYYYYY-"},
	{"implementation", func(c *ServerCapabilities) bool { return declared(c.ImplementationProvider) }, "Y-YY-YYY-"},
	{"typeDefinition", func(c *ServerCapabilities) bool { return declared(c.TypeDefinitionProvider) }, "YYYYYYYY-"},
}

func loadInitializeFixture(t *testing.T, file string) InitializeResult {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", "initialize", file))
	if err != nil {
		t.Fatalf("reading fixture: %v", err)
	}
	var res InitializeResult
	if err := json.Unmarshal(data, &res); err != nil {
		t.Fatalf("%s does not parse as an initialize result: %v", file, err)
	}
	return res
}

// The matrix is asserted cell by cell, so a decode change that flips one server's
// one capability names that server and that operation.
func TestInitializeFixtures_DeclaredCapabilityMatrix(t *testing.T) {
	results := make([]InitializeResult, len(fixtureServers))
	for i, s := range fixtureServers {
		results[i] = loadInitializeFixture(t, s.file)
	}
	for _, op := range capabilityMatrix {
		if len(op.row) != len(fixtureServers) {
			t.Fatalf("%s: matrix row %q has %d cells for %d servers", op.op, op.row, len(op.row), len(fixtureServers))
		}
		for i, s := range fixtureServers {
			want := op.row[i] == 'Y'
			t.Run(op.op+"/"+s.column, func(t *testing.T) {
				if got := op.declared(&results[i].Capabilities); got != want {
					t.Errorf("%s declares %s = %v, want %v", s.file, op.op, got, want)
				}
			})
		}
	}
}

// A fixture file that no test names would be a recording nobody reads, and a
// missing one a silently shorter matrix.
func TestInitializeFixtures_AreExactlyTheNineServers(t *testing.T) {
	files, err := filepath.Glob(filepath.Join("testdata", "initialize", "*.json"))
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != len(fixtureServers) {
		t.Fatalf("testdata/initialize holds %d fixtures, the matrix names %d", len(files), len(fixtureServers))
	}
	for _, s := range fixtureServers {
		if _, err := os.Stat(filepath.Join("testdata", "initialize", s.file)); err != nil {
			t.Errorf("matrix column %s: %v", s.column, err)
		}
	}
}

// The three shapes a provider takes on the wire all decode, and an absent one
// reads as not declared.
func TestDeclared_BoolOrOptionsShapes(t *testing.T) {
	tests := []struct {
		name string
		raw  string
		want bool
	}{
		{"bare true", `{"callHierarchyProvider":true}`, true},
		{"options object", `{"callHierarchyProvider":{"workDoneProgress":true}}`, true},
		{"empty options object", `{"callHierarchyProvider":{}}`, true},
		{"bare false", `{"callHierarchyProvider":false}`, false},
		{"null", `{"callHierarchyProvider":null}`, false},
		{"absent", `{}`, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var caps ServerCapabilities
			if err := json.Unmarshal([]byte(tt.raw), &caps); err != nil {
				t.Fatalf("unmarshal: %v", err)
			}
			if got := caps.CallHierarchyEnabled(); got != tt.want {
				t.Errorf("CallHierarchyEnabled() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestServerCapabilities_CallHierarchyEnabledNilReceiver(t *testing.T) {
	var caps *ServerCapabilities
	if caps.CallHierarchyEnabled() {
		t.Error("nil capabilities must not read as declaring call hierarchy")
	}
}
