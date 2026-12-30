package alias_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/lambda"
	lambdatypes "github.com/aws/aws-sdk-go-v2/service/lambda/types"

	"github.com/Drafteame/draft-deploy/internal/recovery/engine"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/steps/alias"
	"github.com/Drafteame/draft-deploy/internal/recovery/store"
	"github.com/Drafteame/draft-deploy/internal/recovery/testkit/fakes"
)

// scriptLambda runs before(n) right before the n-th UpdateAlias (1-based) reaches
// the fake, after the controller already read the alias for that call, and records
// each call's RevisionId and answer.
type scriptLambda struct {
	*fakes.Lambda
	mu     sync.Mutex
	calls  int
	before func(n int)
	errs   []error
}

func (s *scriptLambda) UpdateAlias(ctx context.Context, in *lambda.UpdateAliasInput, opts ...func(*lambda.Options)) (*lambda.UpdateAliasOutput, error) {
	s.mu.Lock()
	s.calls++
	n := s.calls
	s.mu.Unlock()
	if s.before != nil {
		s.before(n)
	}
	out, err := s.Lambda.UpdateAlias(ctx, in, opts...)
	s.mu.Lock()
	s.errs = append(s.errs, err)
	s.mu.Unlock()
	return out, err
}

func (s *scriptLambda) count() int { s.mu.Lock(); defer s.mu.Unlock(); return s.calls }

// touchAlias changes the RevisionId of the alias and nothing else (an UpdateAlias that
// asks for what the alias already has), as a settling provisioned concurrency does.
func (e *env) touchAlias() {
	e.t.Helper()
	v, w := e.aliasState()
	in := &lambda.UpdateAliasInput{FunctionName: aws.String(fnName), Name: aws.String(live), FunctionVersion: aws.String(v),
		RoutingConfig: &lambdatypes.AliasRoutingConfiguration{AdditionalVersionWeights: w}}
	if _, err := e.lam.UpdateAlias(e.t.Context(), in); err != nil {
		e.t.Error(err)
	}
}

// settlePC reads the provisioned concurrency of the alias until it is READY: that is the
// moment AWS moves the RevisionId of the alias (and of both versions).
func (e *env) settlePC() {
	e.t.Helper()
	for range 10 {
		out, err := e.lam.GetProvisionedConcurrencyConfig(e.t.Context(), &lambda.GetProvisionedConcurrencyConfigInput{
			FunctionName: aws.String(fnName), Qualifier: aws.String(live)})
		if err != nil {
			e.t.Fatal(err)
		}
		if out.Status == lambdatypes.ProvisionedConcurrencyStatusEnumReady {
			return
		}
	}
	e.t.Fatal("provisioned concurrency never became READY")
}

func (e *env) putPC() {
	e.t.Helper()
	if _, err := e.lam.PutProvisionedConcurrencyConfig(e.t.Context(), &lambda.PutProvisionedConcurrencyConfigInput{
		FunctionName: aws.String(fnName), Qualifier: aws.String(live), ProvisionedConcurrentExecutions: aws.Int32(2)}); err != nil {
		e.t.Fatal(err)
	}
}

func (e *env) pcStatus() lambdatypes.ProvisionedConcurrencyStatusEnum {
	e.t.Helper()
	out, err := e.lam.GetProvisionedConcurrencyConfig(e.t.Context(), &lambda.GetProvisionedConcurrencyConfigInput{
		FunctionName: aws.String(fnName), Qualifier: aws.String(live)})
	if err != nil {
		e.t.Fatal(err)
	}
	return out.Status
}

const happyRollout = "PREFLIGHT:CONFIRMED UPDATE_ALIAS:CONFIRMED VALIDATE_STAGE:CONFIRMED UPDATE_ALIAS:CONFIRMED VALIDATE_STAGE:CONFIRMED UPDATE_ALIAS:CONFIRMED VALIDATE_STAGE:CONFIRMED VALIDATE_SERVICE:CONFIRMED"

// The alias has provisioned concurrency. The first stage moves it to the new version, so
// AWS re-provisions and, when that ends, changes the RevisionId of the alias. That
// happens between our read and the call of the second stage: the 412 is not a
// foreign change, the rollout goes on with the new RevisionId and ends at 100%.
func TestRolloutGoesOnWhenProvisionedConcurrencySettlesBetweenTheReadAndTheCall(t *testing.T) {
	t.Parallel()
	e := newEnv(t, false)
	e.lam.SetProvisionedReadyAfter(2)
	e.putPC()
	e.settlePC()
	e.cw.set(e.blue, 1, 1000)
	e.cw.set(e.green, 7, 1000)
	s := &scriptLambda{Lambda: e.lam}
	s.before = func(n int) {
		if n == 2 { // the second UpdateAlias call is the 50% stage
			if e.pcStatus() != lambdatypes.ProvisionedConcurrencyStatusEnumInProgress {
				t.Error("the first move did not leave the provisioned concurrency IN_PROGRESS")
			}
			e.settlePC()
		}
	}
	c := e.controllerWith(s, nil)
	p := e.params(true)
	b, err := c.Baseline(t.Context(), p)
	if err != nil {
		t.Fatal(err)
	}
	out, err := c.Rollout(t.Context(), p, b)
	if err != nil || out.RolledBack || out.FinalPercent != 100 {
		t.Fatalf("out = %+v err = %v", out, err)
	}
	if v, w := e.aliasState(); v != e.green || len(w) != 0 {
		t.Fatalf("alias = %s %v, want green 100%%", v, w)
	}
	if got := kinds(e.steps()); got != happyRollout {
		t.Fatalf("steps = %s\nwant    %s", got, happyRollout)
	}
	// three stages and the one resend; the 412 was the second call's.
	if s.count() != 4 || !isPrecondition(s.errs[1]) || s.errs[0] != nil || s.errs[2] != nil || s.errs[3] != nil {
		t.Fatalf("calls = %d errs = %v", s.count(), s.errs)
	}
}

// The rollback restores the previous version through the same move: a RevisionId that
// moved between the read and the call does not stop the restore.
func TestRollbackAliasGoesOnWhenTheRevisionMovesBetweenTheReadAndTheCall(t *testing.T) {
	t.Parallel()
	e := newEnv(t, false)
	p := e.params(false)
	b := alias.Baseline{BlueVersion: e.blue}
	if _, err := e.ctl.MoveAlias(t.Context(), e.forwardNoGate(100)); err != nil {
		t.Fatal(err)
	}
	s := &scriptLambda{Lambda: e.lam}
	s.before = func(n int) {
		if n == 1 {
			e.touchAlias()
		}
	}
	if _, err := e.controllerWith(s, nil).RollbackAlias(t.Context(), p, b); err != nil {
		t.Fatalf("RollbackAlias: %v", err)
	}
	if v, w := e.aliasState(); v != e.blue || len(w) != 0 {
		t.Fatalf("alias = %s %v, want blue 100%%", v, w)
	}
	if s.count() != 2 {
		t.Fatalf("UpdateAlias calls = %d, want 2", s.count())
	}
	if got := kinds(e.steps()); got != "UPDATE_ALIAS:CONFIRMED UPDATE_ALIAS:CONFIRMED" {
		t.Fatalf("steps = %s", got)
	}
}

// Somebody else moved the alias (the routing changed): the call is not resent, whatever
// the RevisionId says, and their change stays.
func TestForeignRoutingChangeBetweenTheReadAndTheCallIsNeverRetried(t *testing.T) {
	t.Parallel()
	for name, move := range map[string]func(e *env, third string){
		"version": func(e *env, third string) {
			if _, err := e.lam.UpdateAlias(e.t.Context(), &lambda.UpdateAliasInput{FunctionName: aws.String(fnName), Name: aws.String(live), FunctionVersion: aws.String(third)}); err != nil {
				e.t.Error(err)
			}
		},
		"weights": func(e *env, third string) {
			in := &lambda.UpdateAliasInput{FunctionName: aws.String(fnName), Name: aws.String(live), FunctionVersion: aws.String(e.blue),
				RoutingConfig: &lambdatypes.AliasRoutingConfiguration{AdditionalVersionWeights: map[string]float64{third: 0.5}}}
			if _, err := e.lam.UpdateAlias(e.t.Context(), in); err != nil {
				e.t.Error(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := newEnv(t, false)
			third := e.publish()
			s := &scriptLambda{Lambda: e.lam}
			s.before = func(n int) {
				if n == 1 {
					move(e, third)
				}
			}
			_, err := e.controllerWith(s, nil).MoveAlias(t.Context(), e.forwardNoGate(100))
			var sf *engine.StepFailedError
			if !errors.As(err, &sf) || !errors.Is(err, engine.ErrNotApplied) || !isPrecondition(err) {
				t.Fatalf("err = %v, want FAILED, not applied, caused by the 412", err)
			}
			if s.count() != 1 {
				t.Fatalf("UpdateAlias calls = %d, want 1: a foreign change is not retried", s.count())
			}
			if v, _ := e.aliasState(); v == e.green {
				t.Fatal("our move overwrote theirs")
			}
			if got := kinds(e.steps()); got != "UPDATE_ALIAS:FAILED" {
				t.Fatalf("steps = %s", got)
			}
		})
	}
}

// The RevisionId keeps moving without the routing changing: three calls at most, no wait,
// and the step is FAILED with the 412 as its cause. The alias is where it was.
func TestRevisionThatKeepsMovingStopsAfterThreeCalls(t *testing.T) {
	t.Parallel()
	e := newEnv(t, false)
	s := &scriptLambda{Lambda: e.lam}
	s.before = func(int) { e.touchAlias() }
	_, err := e.controllerWith(s, nil).MoveAlias(t.Context(), e.forwardNoGate(100))
	var sf *engine.StepFailedError
	if !errors.As(err, &sf) || !errors.Is(err, engine.ErrNotApplied) || !isPrecondition(err) {
		t.Fatalf("err = %v, want FAILED, not applied, caused by the 412", err)
	}
	if s.count() != 3 {
		t.Fatalf("UpdateAlias calls = %d, want 3", s.count())
	}
	if len(e.clock.Sleeps) != 0 {
		t.Fatalf("sleeps = %v, the resend does not wait", e.clock.Sleeps)
	}
	if v, w := e.aliasState(); v != e.blue || len(w) != 0 {
		t.Fatalf("alias = %s %v, want untouched", v, w)
	}
	if got := kinds(e.steps()); got != "UPDATE_ALIAS:FAILED" {
		t.Fatalf("steps = %s", got)
	}
}

// Rule 5: the Guard runs right before the resend as well. A lease that ran out
// after the first call stops the loop with no second call and the step stays INTENT.
func TestResendIsGuardedByTheLease(t *testing.T) {
	t.Parallel()
	e := newEnv(t, false)
	s := &scriptLambda{Lambda: e.lam}
	s.before = func(n int) {
		if n != 1 {
			return
		}
		e.touchAlias()
		e.clock.mu.Lock()
		e.clock.now = e.clock.now.Add(24 * time.Hour) // the lease is gone
		e.clock.mu.Unlock()
	}
	_, err := e.controllerWith(s, nil).MoveAlias(t.Context(), e.forwardNoGate(100))
	if !errors.Is(err, store.ErrLeaseExpired) && !errors.Is(err, store.ErrLeaseLost) {
		t.Fatalf("err = %v, want the lease refusal", err)
	}
	if s.count() != 1 {
		t.Fatalf("UpdateAlias calls = %d, want 1: no call after the guard refused", s.count())
	}
	if got := e.steps(); len(got) != 1 || got[0].Status != model.StepIntent {
		t.Fatalf("steps = %s, want UPDATE_ALIAS:INTENT", kinds(got))
	}
}

// The Guard runs before EVERY resend: the first one passes, the revision moves again, and the lease
// is gone before the second resend (the third GuardCall of the move). No third UpdateAlias is sent.
func TestEveryResendIsGuardedByTheLease(t *testing.T) {
	t.Parallel()
	e := newEnv(t, false)
	s := &scriptLambda{Lambda: e.lam}
	s.before = func(n int) {
		if n > 2 {
			return
		}
		e.touchAlias() // the revision moves under the call: a 412 follows
		if n == 2 {
			e.clock.mu.Lock()
			e.clock.now = e.clock.now.Add(24 * time.Hour) // the lease is gone before the next resend
			e.clock.mu.Unlock()
		}
	}
	_, err := e.controllerWith(s, nil).MoveAlias(t.Context(), e.forwardNoGate(100))
	if !errors.Is(err, store.ErrLeaseExpired) && !errors.Is(err, store.ErrLeaseLost) {
		t.Fatalf("err = %v, want the lease refusal", err)
	}
	if s.count() != 2 {
		t.Fatalf("UpdateAlias calls = %d, want 2: the first resend passed the guard, the second was refused", s.count())
	}
}

func isPrecondition(err error) bool {
	var pf *lambdatypes.PreconditionFailedException
	return errors.As(err, &pf)
}

// A 412 whose re-read shows the SAME RevisionId (and the same routing): nothing about the alias
// changed, so there is nothing a resend would fix. It is returned as it is (the resend condition is
// "the RevisionId really changed"): one UpdateAlias call, FAILED and not applied.
func TestA412WithTheSameAliasRevisionIsNotResent(t *testing.T) {
	t.Parallel()
	e := newEnv(t, false)
	s := &scriptLambda{Lambda: e.lam}
	e.lam.RejectNext("UpdateAlias", &lambdatypes.PreconditionFailedException{Message: aws.String("The Revision Id provided does not match the latest Revision Id.")})
	_, err := e.controllerWith(s, nil).MoveAlias(t.Context(), e.forwardNoGate(100))
	var sf *engine.StepFailedError
	if !errors.As(err, &sf) || !errors.Is(err, engine.ErrNotApplied) || !isPrecondition(err) {
		t.Fatalf("err = %v, want FAILED, not applied, caused by the 412", err)
	}
	if s.count() != 1 {
		t.Fatalf("UpdateAlias calls = %d, want 1: a 412 with the same RevisionId is not resent", s.count())
	}
	if v, _ := e.aliasState(); v == e.green {
		t.Fatal("the alias moved")
	}
	if got := kinds(e.steps()); got != "UPDATE_ALIAS:FAILED" {
		t.Fatalf("steps = %s", got)
	}
}

// A 412 that follows the weights of this same move (the alias serves the target with the blue version
// at weight 1, as AWS shows while the provisioned concurrency re-provisions) is resent, not taken as a
// change of someone else.
func TestA412AfterTheWeightsOfOwnMoveIsResent(t *testing.T) {
	t.Parallel()
	e := newEnv(t, false)
	s := &scriptLambda{Lambda: e.lam, before: func(n int) {
		if n != 1 {
			return
		}
		if _, err := e.lam.UpdateAlias(e.t.Context(), &lambda.UpdateAliasInput{FunctionName: aws.String(fnName), Name: aws.String(live), FunctionVersion: aws.String(e.green),
			RoutingConfig: &lambdatypes.AliasRoutingConfiguration{AdditionalVersionWeights: map[string]float64{e.blue: 1}}}); err != nil {
			e.t.Error(err)
		}
	}}
	e.lam.RejectNext("UpdateAlias", &lambdatypes.PreconditionFailedException{Message: aws.String("The Revision Id provided does not match the latest Revision Id.")})
	if _, err := e.controllerWith(s, nil).MoveAlias(t.Context(), e.forwardNoGate(100)); err != nil {
		t.Fatalf("move: %v", err)
	}
	if s.count() != 2 {
		t.Fatalf("UpdateAlias calls = %d, want 2", s.count())
	}
	if v, w := e.aliasState(); v != e.green || len(w) != 0 {
		t.Fatalf("alias = %s %v, want the target alone", v, w)
	}
}
