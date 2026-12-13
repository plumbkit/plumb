package protocol

import (
	"encoding/json"
	"strings"
	"testing"
)

// ClientCapabilitiesFor(false) must be byte-for-byte the push-first default:
// publishDiagnostics advertised, the pull-diagnostics client capability absent.
// This is the dormant-by-default guarantee — a default (auto/push) setup must
// negotiate exactly today's capabilities.
func TestClientCapabilitiesFor_PushIsDefault(t *testing.T) {
	push := ClientCapabilitiesFor(false)
	if push.TextDocument.PublishDiagnostics == nil {
		t.Error("push caps must advertise publishDiagnostics")
	}
	if push.TextDocument.Diagnostic != nil {
		t.Error("push caps must NOT advertise the pull-diagnostics client capability")
	}

	// DefaultClientCapabilities is the safe push wrapper: it must equal the
	// builder's push form exactly.
	def, err := json.Marshal(DefaultClientCapabilities())
	if err != nil {
		t.Fatalf("marshal default: %v", err)
	}
	built, err := json.Marshal(push)
	if err != nil {
		t.Fatalf("marshal built: %v", err)
	}
	if string(def) != string(built) {
		t.Errorf("DefaultClientCapabilities must equal ClientCapabilitiesFor(false)\n default: %s\n built:   %s", def, built)
	}
}

// ClientCapabilitiesFor(true) additionally advertises the pull-diagnostics
// client capability (with related-document support) while keeping every push
// capability intact — pull is additive, not a replacement.
func TestClientCapabilitiesFor_PullAddsDiagnostic(t *testing.T) {
	pull := ClientCapabilitiesFor(true)
	if pull.TextDocument.PublishDiagnostics == nil {
		t.Error("pull caps must still advertise publishDiagnostics (push stays ingested in every mode)")
	}
	if pull.TextDocument.Diagnostic == nil {
		t.Fatal("pull caps must advertise the textDocument/diagnostic client capability")
	}
	if !pull.TextDocument.Diagnostic.RelatedDocumentSupport {
		t.Error("pull caps must declare relatedDocumentSupport")
	}
	// The watched-files dynamic registration (load-bearing for gopls) must be
	// unchanged in pull mode.
	if pull.Workspace.DidChangeWatchedFiles == nil || !pull.Workspace.DidChangeWatchedFiles.DynamicRegistration {
		t.Error("pull caps must preserve didChangeWatchedFiles.dynamicRegistration")
	}

	raw, err := json.Marshal(pull)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if !strings.Contains(string(raw), `"diagnostic"`) {
		t.Errorf("serialised pull capabilities missing the diagnostic key: %s", raw)
	}
}

// wireCaps decodes the capabilities exactly as a server receives them, so the
// assertions below read the JSON a language server sees and not the Go struct
// that produced it.
func wireCaps(t *testing.T, caps ClientCapabilities) map[string]map[string]any {
	t.Helper()
	raw, err := json.Marshal(caps)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var out map[string]map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("unmarshal %s: %v", raw, err)
	}
	return out
}

// Both diagnostics modes advertise the two capabilities that change what a server
// tells plumb. typescript-language-server declares callHierarchyProvider only to a
// client that advertises textDocument.callHierarchy, and rust-analyzer reports
// indexing progress only to one that advertises window.workDoneProgress. Without
// them plumb can say neither that a server has call hierarchy nor that it is still
// indexing. dynamicRegistration stays false: plumb answers no
// client/registerCapability for call hierarchy, so a server must declare it statically.
func TestClientCapabilities_AdvertiseCallHierarchyAndWorkDoneProgress(t *testing.T) {
	for name, caps := range map[string]ClientCapabilities{
		"push":    ClientCapabilitiesFor(false),
		"pull":    ClientCapabilitiesFor(true),
		"default": DefaultClientCapabilities(),
	} {
		t.Run(name, func(t *testing.T) {
			wire := wireCaps(t, caps)

			ch, ok := wire["textDocument"]["callHierarchy"].(map[string]any)
			if !ok {
				t.Fatalf("textDocument.callHierarchy is not advertised: %v", wire["textDocument"])
			}
			if dyn, present := ch["dynamicRegistration"]; !present || dyn != false {
				t.Errorf("textDocument.callHierarchy.dynamicRegistration = %v (present %v), want an explicit false", dyn, present)
			}

			if got := wire["window"]["workDoneProgress"]; got != true {
				t.Errorf("window.workDoneProgress = %v, want true", got)
			}
		})
	}
}

// The control for the test above, in the other direction: advertising these two
// must not disturb the capabilities plumb already negotiated, and pull mode must
// still be the only one carrying the pull-diagnostics client capability.
func TestClientCapabilities_NewCapabilitiesLeaveTheRestAlone(t *testing.T) {
	push, pull := wireCaps(t, ClientCapabilitiesFor(false)), wireCaps(t, ClientCapabilitiesFor(true))
	for _, key := range []string{"synchronization", "documentSymbol", "publishDiagnostics"} {
		if _, ok := push["textDocument"][key]; !ok {
			t.Errorf("push caps lost textDocument.%s", key)
		}
	}
	if _, ok := push["textDocument"]["diagnostic"]; ok {
		t.Error("push caps advertise the pull-diagnostics client capability")
	}
	if _, ok := pull["textDocument"]["diagnostic"]; !ok {
		t.Error("pull caps lost the pull-diagnostics client capability")
	}
	if dcwf, ok := push["workspace"]["didChangeWatchedFiles"].(map[string]any); !ok || dcwf["dynamicRegistration"] != true {
		t.Errorf("push caps lost workspace.didChangeWatchedFiles.dynamicRegistration: %v", push["workspace"])
	}
}
