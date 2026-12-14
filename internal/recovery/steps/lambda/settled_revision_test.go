package lambda_test

import (
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"

	"github.com/Drafteame/draft-deploy/internal/recovery/steps/lambda"
)

// The fake moves the RevisionId of $LATEST between the response of an update and
// the settled state, as AWS does (T0: settled.revisionEqualsResponse = no). Chains
// of RevisionId-carrying calls must keep working with it, for instant settles
// (settle reads 0, the fixtures' default) and for real polling.
func TestChainedCallsSurviveTheRevisionMovingOnSettle(t *testing.T) {
	t.Parallel()
	for _, reads := range []int{0, 2} {
		for name, steps := range map[string]func(t *testing.T, e *env, r *lambda.Revisions){
			"UpdateCode then Publish": func(t *testing.T, e *env, r *lambda.Revisions) {
				if _, err := r.UpdateCode(t.Context(), e.code("ver-1")); err != nil {
					t.Fatalf("UpdateCode: %v", err)
				}
				if pr, err := r.Publish(t.Context(), e.pub(128)); err != nil || pr.Version != "1" {
					t.Fatalf("Publish = %+v, %v (a 412 here means the stale response revision was chained)", pr, err)
				}
			},
			"UpdateCode then UpdateSettings then Publish": func(t *testing.T, e *env, r *lambda.Revisions) {
				if _, err := r.UpdateCode(t.Context(), e.code("ver-1")); err != nil {
					t.Fatalf("UpdateCode: %v", err)
				}
				if _, err := r.UpdateSettings(t.Context(), lambda.SettingsChange{Function: fnName, Settings: lambda.Settings{MemoryMB: 256}}); err != nil {
					t.Fatalf("UpdateSettings: %v", err)
				}
				if pr, err := r.Publish(t.Context(), e.pub(256)); err != nil || pr.Version != "1" {
					t.Fatalf("Publish = %+v, %v", pr, err)
				}
			},
		} {
			t.Run(name+"/"+map[int]string{0: "instant", 2: "polling"}[reads], func(t *testing.T) {
				t.Parallel()
				e := newEnv(t)
				e.lam.Lambda.SetUpdateSettleReads(reads)
				r, _ := e.revisions()
				r.Seed(fnName, aws.ToString(e.latest().RevisionId))
				steps(t, e, r)
				if got := r.Current(fnName); got != aws.ToString(e.latest().RevisionId) {
					t.Fatalf("saved %q, want the current %q", got, aws.ToString(e.latest().RevisionId))
				}
			})
		}
	}
}

// The step cut after UpdateCode (its response lost) and resumed by a new process:
// the verification confirms it, the tracker re-observes the settled revision (the
// response never arrived), and the Publish that follows is accepted.
func TestResumeAfterUpdateCodeBeforePublishWithMovedRevision(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	r, _ := e.revisions()
	r.Seed(fnName, aws.ToString(e.latest().RevisionId))
	e.lam.LoseResponse("UpdateFunctionCode", 1)
	// The verification confirms the step although its response never arrived.
	if _, err := r.UpdateCode(t.Context(), e.code("ver-1")); err != nil {
		t.Fatalf("UpdateCode with a lost response: %v", err)
	}
	if got := r.Current(fnName); got != aws.ToString(e.latest().RevisionId) {
		t.Fatalf("saved %q, want the settled %q", got, aws.ToString(e.latest().RevisionId))
	}
	// A new process: new tracker and steps, state from AWS only; the confirmed step
	// is not repeated, and the Publish carries the observed settled revision.
	r2, _ := e.revisions()
	if _, err := r2.Observe(t.Context(), fnName); err != nil {
		t.Fatal(err)
	}
	if _, err := r2.UpdateCode(t.Context(), e.code("ver-1")); err != nil {
		t.Fatalf("resumed UpdateCode: %v", err)
	}
	if pr, err := r2.Publish(t.Context(), e.pub(128)); err != nil || pr.Version != "1" {
		t.Fatalf("Publish after resume = %+v, %v", pr, err)
	}
}

// Documents the limit of the config-match condition: a concurrent change of a field
// the step did not ask for leaves the settled configuration matching, so it cannot
// be told apart from the RevisionId move AWS makes on settle and it is adopted.
// The next RevisionId-carrying call then goes through; only changes to what the
// step asked for are detected (see TestRefreshAfterOwnChangeIgnoresAnotherActorsRevision).
func TestUnrelatedForeignChangeIsNotDetectableAndIsAdopted(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	am := &afterMutation{probe: e.lam, hook: func() { e.otherProcessChangesTheFunction() }}
	r, _ := e.revisionsOn(am)
	r.Seed(fnName, aws.ToString(e.latest().RevisionId))
	if _, err := r.UpdateSettings(t.Context(), lambda.SettingsChange{Function: fnName, Settings: lambda.Settings{MemoryMB: 256}}); err != nil {
		t.Fatal(err)
	}
	if got := r.Current(fnName); got != aws.ToString(e.latest().RevisionId) {
		t.Fatalf("saved %q, want the settled %q", got, aws.ToString(e.latest().RevisionId))
	}
}

// Revisions.after falls back to an Observe (an extra GetFunction) when the settled
// revision was not delivered through OnRevision. After UpdateCode the tracker must
// have the revision handed by adoptSettledRevision, so UpdateCode through the
// tracker makes exactly the GetFunction calls of the bare step, with no fallback
// read. (Kills the mutation "remove the s.onRevision call in adoptSettledRevision".)
func TestUpdateCodeAdoptsTheSettledRevisionWithoutAnExtraRead(t *testing.T) {
	t.Parallel()
	bare := newEnv(t)
	if _, err := bare.steps().UpdateCode(t.Context(), bare.code("ver-1")); err != nil {
		t.Fatal(err)
	}
	want := bare.lam.Lambda.CallCount("GetFunction")

	e := newEnv(t)
	r, _ := e.revisions()
	r.Seed(fnName, aws.ToString(e.latest().RevisionId))
	base := e.lam.Lambda.CallCount("GetFunction") // the read of the test itself
	if _, err := r.UpdateCode(t.Context(), e.code("ver-1")); err != nil {
		t.Fatal(err)
	}
	if got := e.lam.Lambda.CallCount("GetFunction") - base; got != want {
		t.Fatalf("UpdateCode through the tracker made %d GetFunction calls, the bare step %d: the settled revision was not adopted and Revisions.after re-read it", got, want)
	}
	if got := r.Current(fnName); got != aws.ToString(e.latest().RevisionId) {
		t.Fatalf("saved %q, want the settled %q", got, aws.ToString(e.latest().RevisionId))
	}
}
