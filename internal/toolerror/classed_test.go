package toolerror

import (
	"errors"
	"fmt"
	"testing"
)

// classedErr is a stand-in for a package's own error type that declares one
// class for every instance (tools' editLogicErr is the production case).
type classedErr struct {
	kind  Kind
	class RemediationClass
}

func (e *classedErr) Error() string { return "classed refusal" }
func (e *classedErr) ToolErrorClass() (Kind, RemediationClass) {
	return e.kind, e.class
}

func TestClassify_ClassedTypeSuppliesItsClass(t *testing.T) {
	inner := &classedErr{kind: KindInvalidArguments, class: ClassFixArguments}
	err := fmt.Errorf("edit_file: %w", inner)

	te, ok := Classify(err)
	if !ok {
		t.Fatal("a Classed error in the chain was not classified")
	}
	if te.Kind != KindInvalidArguments || te.Remediation.Class != ClassFixArguments {
		t.Errorf("got %s/%s, want invalid_arguments/fix_arguments", te.Kind, te.Remediation.Class)
	}
	if te.Error() != err.Error() {
		t.Errorf("classification changed the text: %q, want %q", te.Error(), err.Error())
	}
	if !errors.Is(te, inner) {
		t.Error("the synthesised *Error does not unwrap to the Classed cause")
	}
}

// An explicit *Error is the more specific claim and must win, whether it sits
// outside the Classed error or inside it.
func TestClassify_ExplicitErrorBeatsClassedType(t *testing.T) {
	stale := Wrap(errors.New("modified since read"), KindUnreadOrStale, ClassReRead)

	outside := Wrap(&classedErr{kind: KindInvalidArguments, class: ClassFixArguments}, KindDirtyFile, ClassPassDirtyOk)
	if got := KindOf(outside); got != KindDirtyFile {
		t.Errorf("outer *Error: KindOf = %s, want dirty_file", got)
	}

	inside := &wrapsClassed{classedErr: classedErr{kind: KindInvalidArguments, class: ClassFixArguments}, cause: stale}
	if got := KindOf(inside); got != KindUnreadOrStale {
		t.Errorf("inner *Error: KindOf = %s, want unread_or_stale", got)
	}
}

// wrapsClassed is a Classed error that itself wraps a classified cause.
type wrapsClassed struct {
	classedErr
	cause error
}

func (e *wrapsClassed) Unwrap() error { return e.cause }

// A Classed type that answers with a label outside the closed sets is not a
// classification: Classify must not hand an invented kind to the stats table.
func TestClassify_ClassedTypeWithInvalidLabelIsUnclassified(t *testing.T) {
	for _, c := range []*classedErr{
		{kind: "made_up", class: ClassFixArguments},
		{kind: KindInvalidArguments, class: "made_up"},
	} {
		if te, ok := Classify(c); ok {
			t.Errorf("%s/%s: classified as %s, want unclassified", c.kind, c.class, te.Kind)
		}
	}
}
