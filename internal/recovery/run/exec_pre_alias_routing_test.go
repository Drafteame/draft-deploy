package run

// Routing of a failure when NO alias moved (executor.failBeforeAlias): a DEFINITE rejection
// closes the operation FAILED (service AVAILABLE, generation and baseline unchanged, exit 1)
// and a plain new deploy proceeds; anything uncertain on a mutating step keeps BLOCKING.

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	lambdatypes "github.com/aws/aws-sdk-go-v2/service/lambda/types"
	"github.com/aws/smithy-go"

	"github.com/Drafteame/draft-deploy/internal/recovery/engine"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/steps/alias"
)

func deniedErr(op string) error {
	return &smithy.GenericAPIError{Code: "AccessDeniedException", Message: "chaos: no permission for " + op, Fault: smithy.FaultClient}
}

// A definite rejection of a call before the alias moved (a permission, an invalid request) ends FAILED and the next deploy proceeds, although an
// earlier step already changed $LATEST (it is not reverted).
func TestDefiniteRejectionBeforeTheAliasMovedEndsFailedAndTheNextDeployProceeds(t *testing.T) {
	for name, tc := range map[string]struct {
		method string
		err    error
	}{
		"AccessDenied on PublishVersion":        {"PublishVersion", deniedErr("PublishVersion")},
		"invalid request on UpdateFunctionCode": {"UpdateFunctionCode", &lambdatypes.InvalidParameterValueException{Message: aws.String("rejected")}},
	} {
		t.Run(name, func(t *testing.T) {
			e, h := cbvService(t)
			before := e.cbvState(t)
			e.lam.RejectNext(tc.method, tc.err)

			rep, err := Deploy(t.Context(), e.cbvDeps(cbvTraffic(0)), withRequest(e.execInput(h, "x1"), "req-1"))

			e.requireFailedFreeWithoutChange(t, before, rep, err)
			if v := e.aliasVersion(t, "a"); v != "1" {
				t.Fatalf("the alias serves %q, want the previous version 1", v)
			}
			rep, err = Deploy(t.Context(), e.cbvDeps(cbvTraffic(0)), withRequest(e.execInput(h, "x2"), "req-2"))
			if err != nil || rep.ExitCode != ExitOK {
				t.Fatalf("the deploy right after: %v, report %+v", err, rep)
			}
			if v := e.aliasVersion(t, "a"); v != "2" {
				t.Fatalf("the alias serves %q after the second deploy, want 2", v)
			}
		})
	}
}

// An UNCERTAIN result of a mutating step before the alias moved keeps BLOCKING: throttling
// that ran out (the client may have applied an earlier attempt) or a 5xx whose effect is
// not known are not definite. (Throttling that ran out is NOT uncertain: AWS refused every attempt, see
// TestThrottlingThatRanOutBeforeTheAliasMovedEndsFailed.)
func TestUncertainMutationBeforeTheAliasMovedStaysBlocked(t *testing.T) {
	for name, tc := range map[string]struct {
		method string
		err    func() error
		n      int
	}{
		"5xx on UpdateFunctionCode": {"UpdateFunctionCode", func() error { return &lambdatypes.ServiceException{Message: aws.String("boom")} }, 1},
		"5xx on PublishVersion":     {"PublishVersion", func() error { return &lambdatypes.ServiceException{Message: aws.String("boom")} }, 1},
	} {
		t.Run(name, func(t *testing.T) {
			e, h := cbvService(t)
			for range tc.n {
				e.lam.RejectNext(tc.method, tc.err())
			}

			rep, err := Deploy(t.Context(), e.cbvDeps(cbvTraffic(0)), withRequest(e.execInput(h, "x1"), "req-1"))

			var be *BlockedError
			if !errors.As(err, &be) || errors.As(err, new(*OperationFailedError)) || rep.Result != string(model.OpBlocked) || rep.ExitCode != ExitBlocked {
				t.Fatalf("err = %v, report %+v, want BLOCKED", err, rep)
			}
			if st := e.state(t); st.Availability != model.AvailabilityBlocked || st.ActiveOperationID == "" {
				t.Fatalf("state = %+v, want BLOCKED with the operation open", st)
			}
		})
	}
}

// A multi-call step (SYNC_TRIGGERS, RECONCILE_HTTP_API, ENSURE_IAM) rejected without a verify may
// have applied part of its calls: it blocks even when the rejection is definite and no alias moved.
func TestRejectedMultiCallStepBeforeTheAliasMovedBlocks(t *testing.T) {
	_, s, x := notMoved(t)
	serr := inject(t, s, model.StepSyncTriggers, &lambdatypes.InvalidParameterValueException{Message: aws.String("rejected")}, nil)
	x.moveOrder = nil // no alias was asked to move
	_, err := x.failStep(serr)
	assertBlocked(t, err)
}

// With no alias moved and nothing pending, the same rejection of a single-call step is FAILED
// (control of the test above: the kind of the step is the only difference).
func TestRejectedSingleCallStepBeforeTheAliasMovedEndsFailed(t *testing.T) {
	_, s, x := notMoved(t)
	serr := inject(t, s, model.StepPublishVersion, &lambdatypes.InvalidParameterValueException{Message: aws.String("rejected")}, nil)
	x.moveOrder = nil
	if _, err := x.failStep(serr); !errors.As(err, new(*OperationFailedError)) {
		t.Fatalf("err = %v, want FAILED", err)
	}
}

// The alias move itself refused (AccessDenied on UpdateAlias) with nothing moved: the outcome follows
// the final state, not the path. No alias moved, so there is nothing to restore (no restore row is
// written) and the operation closes FAILED: the service free at the SAME generation and baseline, exit 1,
// and a plain new deploy proceeds. (It used to close ROLLED_BACK only because the no-op restore wrote a
// CONFIRMED UPDATE_ALIAS row.)
func TestAliasMoveRejectedByAWSWithNothingMovedClosesFailed(t *testing.T) {
	e, h := cbvService(t)
	before := e.cbvState(t)
	e.lam.RejectNext("UpdateAlias", deniedErr("UpdateAlias"))

	rep, err := Deploy(t.Context(), e.cbvDeps(cbvTraffic(0)), withRequest(e.execInput(h, "x1"), "req-1"))

	e.requireFailedFreeWithoutChange(t, before, rep, err)
	if n := e.lam.CallCount("UpdateAlias"); n != 1 {
		t.Fatalf("UpdateAlias was called %d times: an alias that never moved is not restored", n)
	}
	rep, err = Deploy(t.Context(), e.cbvDeps(cbvTraffic(0)), withRequest(e.execInput(h, "x2"), "req-2"))
	if err != nil || rep.ExitCode != ExitOK {
		t.Fatalf("the deploy right after: %v, report %+v", err, rep)
	}
}

// definiteRejection decides by the kind of failure, not by which step produced it.
func TestDefiniteRejection(t *testing.T) {
	denied := &engine.StepFailedError{Seq: 3, Err: deniedErr("PublishVersion")}
	for name, tc := range map[string]struct {
		err  error
		want bool
	}{
		"AccessDenied closed FAILED by the engine":         {denied, true},
		"invalid request closed FAILED by the engine":      {&engine.StepFailedError{Seq: 3, Err: &lambdatypes.InvalidParameterValueException{Message: aws.String("no")}}, true},
		"a bare failed healthcheck":                        {&alias.HealthcheckError{Function: "f", Qualifier: "2", Reason: "function error Unhandled"}, true},
		"CloudWatch cannot measure the baseline":           {fmt.Errorf("%w: down", alias.ErrBaselineUnavailable), true},
		"healthcheck required and missing":                 {fmt.Errorf("%w: x", alias.ErrHealthcheckRequired), true},
		"AccessDenied but the result is unknown":           {errors.Join(&engine.UnknownError{Seq: 3, Err: deniedErr("x")}, denied), false},
		"AccessDenied after the client ran out of retries": {&engine.StepFailedError{Seq: 3, Err: errors.Join(engine.ErrRetriesExhausted, deniedErr("x"))}, false},
		"verified not applied (a read decided it)":         {&engine.StepFailedError{Seq: 3, Err: errors.Join(engine.ErrNotApplied, deniedErr("x"))}, false},
		"throttling":                                             {&engine.StepFailedError{Seq: 3, Err: &lambdatypes.TooManyRequestsException{Message: aws.String("slow")}}, true},
		"throttling that ran out its retries":                    {&engine.StepFailedError{Seq: 3, Err: errors.Join(engine.ErrRetriesExhausted, &lambdatypes.TooManyRequestsException{Message: aws.String("slow")})}, true},
		"a busy function that ran out of retries":                {&engine.StepFailedError{Seq: 3, Err: errors.Join(engine.ErrRetriesExhausted, &lambdatypes.ResourceConflictException{Message: aws.String("busy")})}, false},
		"a read that gave up on a throttle":                      {fmt.Errorf("reading alias: %w", &lambdatypes.TooManyRequestsException{Message: aws.String("slow")}), true},
		"a DynamoDB write that ran out of retries on a throttle": {&engine.WriteError{Seq: 3, Err: errors.Join(engine.ErrWriteRetriesExhausted, &lambdatypes.TooManyRequestsException{Message: aws.String("slow")})}, false},
		"5xx": {&engine.StepFailedError{Seq: 3, Err: &lambdatypes.ServiceException{Message: aws.String("boom")}}, false},
		"AccessDenied that did not come from a failed step": {deniedErr("x"), false},
		"an unknown error": {errors.New("boom"), false},
	} {
		t.Run(name, func(t *testing.T) {
			if got := definiteRejection(tc.err); got != tc.want {
				t.Fatalf("definiteRejection(%v) = %v, want %v", tc.err, got, tc.want)
			}
		})
	}
}

// noAliasTouched reads the ledger: a CONFIRMED UPDATE_ALIAS or any pending step says an alias may have
// moved; a FAILED UPDATE_ALIAS (rejected, or verified not applied) does not.
func TestNoAliasTouchedReadsTheLedger(t *testing.T) {
	run := func(t *testing.T, kind model.StepKind, call error, verify engine.VerifyFunc) *executor {
		_, s, x := notMoved(t)
		if !x.noAliasTouched() {
			t.Fatal("setup: a ledger with no alias step must be clean")
		}
		_, _ = s.Kit.Engine.Run(t.Context(), engine.Spec{Kind: kind, Function: "x", Desired: "{}", Verify: verify,
			Call: func(context.Context) (string, error) { return "", call }})
		return x
	}
	if x := run(t, model.StepUpdateAlias, nil, nil); x.noAliasTouched() {
		t.Fatal("a CONFIRMED UPDATE_ALIAS is a move")
	}
	if x := run(t, model.StepUpdateAlias, errors.New("connection reset by peer"), func(context.Context) (bool, string, error) { return false, "", errors.New("cannot read") }); x.noAliasTouched() {
		t.Fatal("an UNKNOWN UPDATE_ALIAS is pending")
	}
	if x := run(t, model.StepPublishVersion, errors.New("connection reset by peer"), func(context.Context) (bool, string, error) { return false, "", errors.New("cannot read") }); x.noAliasTouched() {
		t.Fatal("an UNKNOWN step is pending")
	}
	if x := run(t, model.StepUpdateAlias, deniedErr("UpdateAlias"), nil); !x.noAliasTouched() {
		t.Fatal("a FAILED (rejected) UPDATE_ALIAS moved nothing")
	}
}

// Throttling that ran out its retries on a mutation before any alias moved is a definite rejection (AWS refused
// every attempt before running it): the operation ends FAILED and the service is free.
func TestThrottlingThatRanOutBeforeTheAliasMovedEndsFailed(t *testing.T) {
	e, h := cbvService(t)
	before := e.cbvState(t)
	for range 12 {
		e.lam.RejectNext("PublishVersion", &smithy.GenericAPIError{Code: "TooManyRequestsException", Message: "slow down", Fault: smithy.FaultClient})
	}
	rep, err := Deploy(t.Context(), e.cbvDeps(cbvTraffic(0)), withRequest(e.execInput(h, "x1"), "req-1"))
	e.requireFailedFreeWithoutChange(t, before, rep, err)
}
