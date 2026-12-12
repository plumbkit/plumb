package tools

import (
	"context"
	"os"
	"strings"
	"testing"

	"github.com/plumbkit/plumb/internal/toolerror"
)

// mutation_test refuses a dirty file because a clean one makes `git checkout` a
// guaranteed recovery if a restore ever fails. A repository git cannot read breaks
// that guarantee as surely as a dirty file does, and the old reading called it "not
// in a repository" and carried on with a warning. It now follows the dirty guard:
// inside a work tree, a git that cannot say is a refusal, not a pass.

// requireNoOverrideKind fails unless err is classified as kind with a remediation
// that offers no override. mutation_test has no dirty_ok argument, so a refusal
// that said pass_dirty_ok would send a client back with a flag the call rejects,
// and one that said retry would promise success the same call cannot have.
func requireNoOverrideKind(t *testing.T, err error, kind toolerror.Kind) {
	t.Helper()
	te := mustClassify(t, err)
	if te.Kind != kind {
		t.Errorf("kind = %q, want %q", te.Kind, kind)
	}
	if te.Remediation.Class != toolerror.ClassNone || te.Retryable() {
		t.Errorf("remediation = %q (retryable %v), want %q: the tool has no dirty_ok to pass", te.Remediation.Class, te.Retryable(), toolerror.ClassNone)
	}
	if !strings.Contains(te.Remediation.Reason, "no dirty_ok override") {
		t.Errorf("the remediation's reason does not say there is no override: %q", te.Remediation.Reason)
	}
}

// TestMutationTest_ADirtyFileKeepsItsKindWithoutAnOverride: the refusal for a file
// with uncommitted changes is the kind the write tools use, because it is the same
// fault, but its remediation is not theirs. The last assertion is the control for
// the class: the write tools' own classification of this very error does offer
// dirty_ok, so the no-override check above it is not one every classification
// would pass.
func TestMutationTest_ADirtyFileKeepsItsKindWithoutAnOverride(t *testing.T) {
	env := newMutationEnv(t, "answer = 42\n")
	if err := os.WriteFile(env.file, []byte("answer = 42\nlocal edit\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	_, err := env.run(t, "42", "43")
	if err == nil || !strings.Contains(err.Error(), "has uncommitted changes") {
		t.Fatalf("a dirty file was not refused as dirty: %v", err)
	}
	requireNoOverrideKind(t, err, toolerror.KindDirtyFile)

	if te := mustClassify(t, dirtyWrite(err)); te.Remediation.Class != toolerror.ClassPassDirtyOk {
		t.Errorf("the write tools' classification of the same refusal is %q, want %q", te.Remediation.Class, toolerror.ClassPassDirtyOk)
	}
}

func TestGitCleanliness_ABrokenGitInAWorkTreeIsNotAnAnswer(t *testing.T) {
	for name, breakGit := range gitBreakers {
		t.Run(name, func(t *testing.T) {
			env := newMutationEnv(t, "committed\n")
			breakGit(t, env.root)

			inRepo, v := gitCleanliness(context.Background(), env.file)
			if !inRepo {
				t.Error("a repository git could not read was reported as no repository at all")
			}
			if v.err == nil {
				t.Errorf("the verdict carries no error for a check that could not run: %+v", v)
			}
			if v.dirty {
				t.Error("the file was reported dirty, which nobody checked")
			}
			if !v.blocks() {
				t.Error("the verdict does not block, so a refusal built from it would let the run through")
			}
		})
	}
}

func TestMutationTest_RefusesWhenGitCannotSayWhetherTheFileIsClean(t *testing.T) {
	for name, breakGit := range gitBreakers {
		t.Run(name, func(t *testing.T) {
			env := newMutationEnv(t, "answer = 42\n")
			breakGit(t, env.root)

			_, err := env.run(t, "42", "43")
			if err == nil {
				t.Fatal("the run went ahead although git could not say whether the file is clean")
			}
			for _, want := range []string{"could not run", "no override"} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("the refusal lacks %q: %v", want, err)
				}
			}
			if strings.Contains(err.Error(), "has uncommitted changes") {
				t.Errorf("the refusal claims the file is dirty, which nobody checked: %v", err)
			}
			requireNoOverrideKind(t, err, toolerror.KindDirtyCheckFailed)
			if got := env.content(t); got != "answer = 42\n" {
				t.Errorf("a refused run must not touch the file; got %q", got)
			}
		})
	}
}

// TestMutationTest_RefusesARepositoryGitWillNotRead: git's refusal of a checkout
// owned by another user (dubious ownership, faked, since the suite may run as
// root) stops `status` too, and used to read as "not in a repository": the run went
// ahead with a warning. The refusal now carries git's own words.
func TestMutationTest_RefusesARepositoryGitWillNotRead(t *testing.T) {
	env := newMutationEnv(t, "answer = 42\n")
	fakeUnusableGit(t, false)

	_, err := env.run(t, "42", "43")
	if err == nil {
		t.Fatal("the run went ahead over a repository git refused to read")
	}
	for _, want := range []string{"could not run", "dubious ownership"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the refusal lacks %q: %v", want, err)
		}
	}
	requireNoOverrideKind(t, err, toolerror.KindDirtyCheckFailed)
}

// TestMutationTest_AWorkingGitStillLetsACleanFileRun is the control for the tests
// above: the same fixture with git healthy is not refused, so the refusals there
// are the failed check and nothing the fixture does.
func TestMutationTest_AWorkingGitStillLetsACleanFileRun(t *testing.T) {
	env := newMutationEnv(t, "answer = 42\n")
	if _, err := env.run(t, "42", "43"); err != nil {
		t.Fatalf("a clean file in a healthy repository was refused: %v", err)
	}
}
