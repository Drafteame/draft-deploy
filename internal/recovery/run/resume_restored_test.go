package run

import (
	"context"
	"errors"
	lambdatypes "github.com/aws/aws-sdk-go-v2/service/lambda/types"
	"strings"
	"testing"
	"time"

	"github.com/Drafteame/draft-deploy/internal/recovery/awsapi"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/steps/lifecycle"
	"github.com/Drafteame/draft-deploy/internal/recovery/store"
	"github.com/Drafteame/draft-deploy/internal/recovery/testkit/fakes"
)

// A forward run that fails BLOCKED after it moved an alias restores it (UPDATE_ALIAS back to the previous
// version) and validates the service again (VALIDATE_SERVICE CONFIRMED, "passed"). Resume must not read that
// validation as "the rollout is done": it would skip the FAILED step and close SUCCEEDED with nothing deployed.

// The simplest trigger: the service validation fails after RECONCILE_HTTP_API was CONFIRMED (nothing is
// FAILED before the validation) and the run restores the alias on the previous version. A plain resume BLOCKS.
func TestResumeAfterAValidationFailedOnARestoredAliasBlocksInsteadOfSucceeding(t *testing.T) {
	c, opID := chiAtValidation(t, "fail", chiNoEvents)
	var failed []model.StepKind
	var validated, reconciled bool
	for _, r := range c.e.steps(t, opID) {
		switch {
		case r.Status == model.StepFailed:
			failed = append(failed, r.Kind)
		case r.Kind == model.StepValidateService && r.Status == model.StepConfirmed && validationPassedResult(r.Result):
			validated = true // written by the restore
		case r.Kind == model.StepReconcileHTTPAPI && r.Status == model.StepConfirmed:
			reconciled = true
		}
	}
	if !validated || !reconciled || len(failed) != 1 || failed[0] != model.StepValidateService {
		t.Fatalf("setup: ledger = %v (validated %v, reconciled %v, FAILED %v)", stepKinds(c.e.steps(t, opID)), validated, reconciled, failed)
	}
	if v := c.e.aliasVersion(t, "a"); v != "1" {
		t.Fatalf("setup: alias on %q, want the restored version 1", v)
	}
	requireResumeRefusedAfterRestore(t, c, opID)
}

// With events the plan has the removal of stale triggers and the FAILED validation makes the ledger not clean: the
// older check refuses first (CHECK_FAILED). It stays refused and writes nothing; `rollback` is the way out.
func TestResumeAfterAValidationFailedOnARestoredAliasWithEventsStaysRefused(t *testing.T) {
	c, opID := chiAtValidation(t, "fail")
	rows := len(c.e.steps(t, opID))
	if _, err := Resume(t.Context(), c.deps(), c.resumeInput(t)); !errors.Is(err, lifecycle.ErrLedgerNotClean) {
		t.Fatalf("Resume: %v, want the ledger refused", err)
	}
	if v := c.e.aliasVersion(t, "a"); v != "1" {
		t.Fatalf("alias on %q, want the previous version", v)
	}
	if n := len(c.e.steps(t, opID)); n > rows+1 { // the TAKEOVER row only
		t.Fatalf("the refused resume wrote %d rows", n-rows)
	}
	c.e.clk.Advance(store.LeaseDuration + time.Minute)
	if rb, err := c.rollbackRun(t, 4823); err != nil || rb.Status != model.OpRolledBack {
		t.Fatalf("rollback: %v (%+v)", err, rb)
	}
}

// killedAfterTheValidation is a deploy whose VALIDATE_SERVICE was CONFIRMED (passed) by the forward run itself,
// with the aliases on the new version, and whose process died before it closed the operation.
func killedAfterTheValidation(t *testing.T, opts ...chiOption) (*chiSvc, string) {
	t.Helper()
	c := newChiSvc(t, opts...)
	c.e.lam.SetInvokeHandler(c.e.names["a"], "2", func(string, []byte) (fakes.InvokeResult, error) {
		if c.w.has("PromoteStage") { // the service validation: the step is CONFIRMED right after and the close reads AWS
			c.killOnObserve.Store(true)
		}
		return fakes.InvokeResult{}, nil
	})
	sess, _, died := c.runUntilDeath(t, "x1")
	if !died {
		t.Fatal("setup: the process never died after the validation")
	}
	c.e.die(sess)
	_, op := c.opOf(t)
	opID := op.SK[len("OP#"):]
	var validated bool
	for _, r := range c.e.steps(t, opID) {
		if r.Kind == model.StepValidateService && r.Status == model.StepConfirmed && validationPassedResult(r.Result) {
			validated = true
		}
		if r.Status == model.StepFailed || r.Status == model.StepIntent || r.Status == model.StepUnknown {
			t.Fatalf("setup: step %d (%s) is %s", stepSeq(r), r.Kind, r.Status)
		}
	}
	if !validated || c.e.aliasVersion(t, "a") != "2" {
		t.Fatalf("setup: validated = %v, alias on %q", validated, c.e.aliasVersion(t, "a"))
	}
	return c, opID
}

// The positive control: a forward VALIDATE_SERVICE CONFIRMED and a process killed before the close. AWS proves the
// rollout (the alias is on the new version), so resume skips to the validation and finishes SUCCEEDED.
func TestResumeAfterAForwardValidationThatPassedStillSucceeds(t *testing.T) {
	for _, tc := range []struct {
		name string
		opts []chiOption
	}{{"no events", []chiOption{chiNoEvents}}, {"events", nil}} {
		t.Run(tc.name, func(t *testing.T) {
			want, _ := chiControl(t, tc.opts...)
			c, opID := killedAfterTheValidation(t, tc.opts...)
			rep, err := Resume(t.Context(), c.deps(), c.resumeInput(t))
			if err != nil || rep.Result != "SUCCEEDED" || rep.ExitCode != ExitOK || rep.OperationID != opID || rep.ClosedGeneration != 2 {
				t.Fatalf("Resume: %v (%+v)", err, rep)
			}
			chiLimited(t, c.w.snapshot(), want, "after the resume")
			if v := c.e.aliasVersion(t, "a"); v != "2" {
				t.Fatalf("alias on %q after the resume, want 2", v)
			}
		})
	}
}

// The same ledger, but the alias was put back on the previous version afterwards (by a hand or another tool): the
// ledger says validated and AWS does not show the rollout, so resume blocks.
func TestResumeBlocksWhenAValidatedLedgerHasItsAliasOnTheBaseline(t *testing.T) {
	c, opID := killedAfterTheValidation(t, chiNoEvents)
	c.e.putAliasOn(t, "a", "1")
	rows := len(c.e.steps(t, opID))
	_, err := Resume(t.Context(), c.deps(), c.resumeInput(t))
	var be *BlockedError
	if !errors.As(err, &be) || be.Reason != model.BlockManualIntervention || !strings.Contains(err.Error(), "restored alias") {
		t.Fatalf("Resume: %v, want BLOCKED MANUAL_INTERVENTION", err)
	}
	if n := len(c.e.steps(t, opID)); n > rows+1 {
		t.Fatalf("the refused resume wrote %d rows", n-rows)
	}
}

// A step that ended FAILED and was never run again, behind a validation, with the alias on the new version: the
// FAILED row alone refuses the shortcut (the baseline condition does not apply). Without a later CONFIRMED row of
// the same kind it is a real failure.
func TestResumeBlocksWhenAStepBeforeTheValidationEndedFailedAndNeverRanAgain(t *testing.T) {
	c, opID := killedAfterTheValidation(t, chiNoEvents)
	var target model.Step
	for _, r := range c.e.steps(t, opID) {
		if r.Kind == model.StepReconcileHTTPAPI {
			target = r
		}
	}
	if err := c.e.store.Do(t.Context(), store.UpdateRow(target.Key, target.Revision, []store.Change{store.Set("status", string(model.StepFailed))})); err != nil {
		t.Fatal(err)
	}
	_, err := Resume(t.Context(), c.deps(), c.resumeInput(t))
	var be *BlockedError
	if !errors.As(err, &be) || be.Reason != model.BlockManualIntervention || !strings.Contains(err.Error(), "RECONCILE_HTTP_API ended FAILED") {
		t.Fatalf("Resume: %v, want BLOCKED MANUAL_INTERVENTION naming the FAILED step", err)
	}
	if v := c.e.aliasVersion(t, "a"); v != "2" {
		t.Fatalf("alias on %q: the refused resume must not move it", v)
	}
}

// The legitimate side of the FAILED-row condition: a resume that closed a cut RECONCILE_HTTP_API as superseded (FAILED,
// without reading AWS), ran it again and was itself cut at the validation. The next resume sees a FAILED
// RECONCILE_HTTP_API followed by a CONFIRMED one: it is not a real failure and the operation finishes SUCCEEDED.
func TestResumeOfASupersededRowThatRanAgainBehindAValidationSucceeds(t *testing.T) {
	want, _ := chiControl(t, chiNoEvents)
	c := newChiSvc(t, chiNoEvents)
	c.w.killAfter("ReimportAPI", 1)
	sess, _, died := c.runUntilDeath(t, "x1")
	if !died {
		t.Fatal("setup: the process never died")
	}
	c.w.killAfter("", 0)
	c.e.die(sess)
	_, op := c.opOf(t)
	opID := op.SK[len("OP#"):]

	// The first resume runs the step again and is cut at the service validation (its context ends while the
	// healthcheck runs, so the step is left pending and the process ends cleanly).
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	c.e.lam.SetInvokeHandler(c.e.names["a"], "2", func(string, []byte) (fakes.InvokeResult, error) {
		if c.w.has("PromoteStage") {
			cancel()
		}
		return fakes.InvokeResult{}, nil
	})
	if rep, err := Resume(ctx, c.deps(), c.resumeInput(t)); err == nil {
		t.Fatalf("setup: the first resume was not cut: %+v", rep)
	}
	c.e.lam.SetInvokeHandler(c.e.names["a"], "2", func(string, []byte) (fakes.InvokeResult, error) { return fakes.InvokeResult{}, nil })
	var superseded, ran int
	for _, r := range c.e.steps(t, opID) {
		if r.Kind == model.StepReconcileHTTPAPI && r.Status == model.StepFailed {
			superseded++
		}
		if r.Kind == model.StepReconcileHTTPAPI && r.Status == model.StepConfirmed {
			ran++
		}
	}
	if superseded != 1 || ran != 1 {
		t.Fatalf("setup: RECONCILE_HTTP_API rows FAILED=%d CONFIRMED=%d, want 1 and 1", superseded, ran)
	}
	c.e.clk.Advance(store.LeaseDuration + time.Minute)

	in := c.resumeInput(t)
	owner, err := store.NewOwner(4823, 1, "r2")
	if err != nil {
		t.Fatal(err)
	}
	in.Owner = owner
	gh := fakes.NewGitHub()
	gh.SetRun(resumeRepo, 4821, 1, awsapi.RunCompleted)
	gh.SetRun(resumeRepo, 4822, 1, awsapi.RunCompleted)
	in.GitHub = gh
	rep, err := Resume(t.Context(), c.deps(), in)
	if err != nil || rep.Result != "SUCCEEDED" || rep.ClosedGeneration != 2 {
		t.Fatalf("second Resume: %v (%+v)", err, rep)
	}
	chiLimited(t, c.w.snapshot(), want, "after the second resume")
	if v := c.e.aliasVersion(t, "a"); v != "2" {
		t.Fatalf("alias on %q, want 2", v)
	}
}

// putAliasOn moves the live alias of a function by hand (what a console change leaves).
func (e *env) putAliasOn(t *testing.T, key, version string) {
	t.Helper()
	if _, err := e.lam.UpdateAlias(t.Context(), &lambdaAliasUpdate{FunctionName: ptr(e.names[key]), Name: ptr("live"), FunctionVersion: ptr(version)}); err != nil {
		t.Fatal(err)
	}
}

// requireResumeBlocked runs resume and requires BLOCKED MANUAL_INTERVENTION whose message contains every want.
func requireResumeBlocked(t *testing.T, c *chiSvc, want ...string) {
	t.Helper()
	_, err := Resume(t.Context(), c.deps(), c.resumeInput(t))
	var be *BlockedError
	if !errors.As(err, &be) || be.Reason != model.BlockManualIntervention {
		t.Fatalf("Resume: %v, want BLOCKED MANUAL_INTERVENTION", err)
	}
	for _, w := range want {
		if !strings.Contains(err.Error(), w) {
			t.Fatalf("error %q does not say %q", err, w)
		}
	}
}

// A third version: while the operation is BLOCKED somebody moves the alias to a version that is neither the baseline
// nor the one the operation published (handEdit publishes version 3 and points the alias at it). Resume must not
// finish the deploy over somebody else's code: the alias has to serve the PUBLISH_VERSION result of the ledger.
func TestResumeBlocksWhenTheAliasServesAThirdVersion(t *testing.T) {
	c, _ := killedAfterTheValidation(t, chiNoEvents)
	c.e.handEdit(t, "a")
	if v := c.e.aliasVersion(t, "a"); v != "3" {
		t.Fatalf("setup: alias on %q, want a third version 3", v)
	}
	requireResumeBlocked(t, c, "not the version \"2\" this operation published")
	if v := c.e.aliasVersion(t, "a"); v != "3" {
		t.Fatalf("alias on %q: the refused resume must not move it", v)
	}
}

// An alias that splits traffic (a canary left by somebody) behind a validated ledger is not a finished rollout.
func TestResumeBlocksWhenAValidatedLedgerHasAWeightedAlias(t *testing.T) {
	c, _ := killedAfterTheValidation(t, chiNoEvents)
	if _, err := c.e.lam.UpdateAlias(t.Context(), &lambdaAliasUpdate{FunctionName: ptr(c.e.names["a"]), Name: ptr("live"),
		RoutingConfig: &lambdatypes.AliasRoutingConfiguration{AdditionalVersionWeights: map[string]float64{"1": 0.1}}}); err != nil {
		t.Fatal(err)
	}
	requireResumeBlocked(t, c, "weights")
}

// A forward VALIDATE_SERVICE that FAILED and was never followed by a passed one (the restore itself failed), with the
// alias still on the new version: resume does not block (the validation has no effect and runs again behind its own
// FAILED row) and must really run it, not read the ledger as validated.
func TestResumeRunsAValidationThatFailedAgainWithTheAliasOnTheNewVersion(t *testing.T) {
	c, opID := killedAfterTheValidation(t, chiNoEvents)
	var target model.Step
	for _, r := range c.e.steps(t, opID) {
		if r.Kind == model.StepValidateService {
			target = r
		}
	}
	if err := c.e.store.Do(t.Context(), store.UpdateRow(target.Key, target.Revision, []store.Change{store.Set("status", string(model.StepFailed))})); err != nil {
		t.Fatal(err)
	}
	var health int
	c.e.lam.SetInvokeHandler(c.e.names["a"], "2", func(string, []byte) (fakes.InvokeResult, error) {
		health++
		return fakes.InvokeResult{}, nil
	})
	rep, err := Resume(t.Context(), c.deps(), c.resumeInput(t))
	if err != nil || rep.Result != "SUCCEEDED" || rep.ClosedGeneration != 2 {
		t.Fatalf("Resume: %v (%+v)", err, rep)
	}
	if health == 0 {
		t.Fatal("the service validation did not run again: the FAILED row was read as validated")
	}
	if v := c.e.aliasVersion(t, "a"); v != "2" {
		t.Fatalf("alias on %q, want 2", v)
	}
}
