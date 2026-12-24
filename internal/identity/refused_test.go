package identity

import (
	"testing"

	"github.com/plumbkit/plumb/internal/sessionstate"
)

func TestRefused(t *testing.T) {
	var r Refused
	want := sessionstate.DeclarationRefusal{Requested: "/a", SittingOn: "/b"}
	r.Set("agent", want)
	r.Set("", want)
	if got, ok := r.For("agent"); !ok || got != want {
		t.Errorf("For = %v, %v, want %v", got, ok, want)
	}
	if _, ok := r.For(""); ok {
		t.Error("the connection itself has a refused declaration")
	}
	if _, ok := r.For("peer"); ok {
		t.Error("a peer has another agent's refusal")
	}
	r.Clear("agent")
	if _, ok := r.For("agent"); ok {
		t.Error("the refusal outlived Clear")
	}
}
