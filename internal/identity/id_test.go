package identity

import "testing"

func TestLinkage(t *testing.T) {
	cases := map[string]string{
		"conv":              "conv",
		"conv/agent-1":      "conv",
		"conv/agent/nested": "conv",
		"":                  "",
		"/agent":            "",
	}
	for in, want := range cases {
		if got := Linkage(in); got != want {
			t.Errorf("Linkage(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestLabel(t *testing.T) {
	cases := map[string]string{
		"21190478-3026-4589-b8f5-cd23c3f8517f":              "21190478",
		"21190478-3026-4589-b8f5-cd23c3f8517f/a1b2c3d4e5f6": "21190478/agent-a1b2c3d4",
		"short/x": "short/agent-x",
		"":        "",
	}
	for in, want := range cases {
		if got := Label(in); got != want {
			t.Errorf("Label(%q) = %q, want %q", in, got, want)
		}
	}
}
