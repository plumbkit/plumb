package config

import (
	"slices"
	"testing"
)

// TestUngrantedLSP_FollowsTheGrantAServerWasStartedUnder: a language whose
// trust-gated fields a project supplied carries the grant that allowed it, however
// its name is spelled, and gives those fields back once that grant is gone. A
// language missing its stamp would keep the project's command after a revocation.
func TestUngrantedLSP_FollowsTheGrantAServerWasStartedUnder(t *testing.T) {
	ws := t.TempDir()
	store := tempTrustStore(t)
	writeProjectConfig(t, ws, "[lsp.go]\nargs = [\"77\"]\ndiagnostics = \"pull\"\n\n[lsp.Foo]\nargs = [\"77\"]\n\n"+
		"[lsp.\"foo.bar\"]\nargs = [\"77\"]\n\n[lsp.python]\ndiagnostics = \"pull\"\n")
	base := Defaults()
	base.LSP = map[string]LSPConfig{}
	for _, lang := range []string{"go", "Foo", "foo.bar", "python"} {
		base.LSP[lang] = LSPConfig{Command: "server", Args: []string{"global"}, Enabled: true}
	}

	cfg, st, err := LoadProjectWithPolicy(base, ws)
	if err != nil {
		t.Fatal(err)
	}
	for lang, c := range cfg.LSP {
		if c.GrantHash != "" || !slices.Equal(c.Args, []string{"global"}) {
			t.Errorf("untrusted [lsp.%s]: args %v, grant %q; want the global args and none", lang, c.Args, c.GrantHash)
		}
	}

	if err := store.SetTrustedForProject(ws, nil, st.Spec); err != nil {
		t.Fatal(err)
	}
	if cfg, _, err = LoadProjectWithPolicy(base, ws); err != nil {
		t.Fatal(err)
	}
	if got := cfg.LSP["python"].GrantHash; got != "" {
		t.Errorf("[lsp.python] sets only a free field but carries grant %q", got)
	}
	for _, lang := range []string{"go", "Foo", "foo.bar"} {
		c := cfg.LSP[lang]
		if c.GrantHash == "" || !slices.Equal(c.Args, []string{"77"}) {
			t.Errorf("trusted [lsp.%s]: args %v, grant %q; want the project's args and a grant", lang, c.Args, c.GrantHash)
		}
		if _, ok := UngrantedLSP(base.LSP, ws, lang, c); ok {
			t.Errorf("[lsp.%s] was taken back while its grant stands", lang)
		}
	}

	if err := store.SetTrusted(ws, false); err != nil {
		t.Fatal(err)
	}
	for _, lang := range []string{"go", "Foo", "foo.bar"} {
		c, ok := UngrantedLSP(base.LSP, ws, lang, cfg.LSP[lang])
		if !ok || c.GrantHash != "" || !slices.Equal(c.Args, []string{"global"}) || c.Diagnostics != cfg.LSP[lang].Diagnostics {
			t.Errorf("revoked [lsp.%s]: taken back %v, args %v, grant %q, diagnostics %q", lang, ok, c.Args, c.GrantHash, c.Diagnostics)
		}
	}
}
