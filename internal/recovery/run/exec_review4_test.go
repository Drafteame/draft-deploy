package run

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"

	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/lambda"
	lambdatypes "github.com/aws/aws-sdk-go-v2/service/lambda/types"

	"github.com/Drafteame/draft-deploy/internal/recovery/awsapi"
	"github.com/Drafteame/draft-deploy/internal/recovery/engine"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/planner"
	lambdasteps "github.com/Drafteame/draft-deploy/internal/recovery/steps/lambda"
	"github.com/Drafteame/draft-deploy/internal/recovery/testkit/fakes"
)

// esmLister answers ListEventSourceMappings with fixed function ARNs (or an error).
type esmLister struct {
	arns []string
	err  error
}

func (l esmLister) ListEventSourceMappings(context.Context, *lambda.ListEventSourceMappingsInput, ...func(*lambda.Options)) (*lambda.ListEventSourceMappingsOutput, error) {
	if l.err != nil {
		return nil, l.err
	}
	out := &lambda.ListEventSourceMappingsOutput{}
	for _, a := range l.arns {
		out.EventSourceMappings = append(out.EventSourceMappings, lambdatypes.EventSourceMappingConfiguration{FunctionArn: ptr(a)})
	}
	return out, nil
}

const (
	arnLatest = "arn:aws:lambda:us-east-1:123456789012:function:svc-dev-a"
	arnAlias  = "arn:aws:lambda:us-east-1:123456789012:function:svc-dev-a:live"
)

// An event source mapping that ALREADY exists in AWS pointing at the function with no
// qualifier ($LATEST) is read from AWS (not from the plan): the applied code would keep
// receiving its events after the alias is restored, so a code, configuration or publish
// that applied and then failed a check BLOCKS. With the mapping on the alias it rolls
// back; if the mappings cannot be read it blocks.
func TestExistingTriggerOnLatestBlocksAnAppliedUpdate(t *testing.T) {
	for _, sentinel := range []struct {
		kind model.StepKind
		err  error
	}{
		{model.StepUpdateCode, lambdasteps.ErrLatestMismatch},
		{model.StepUpdatePublishedConfig, lambdasteps.ErrPublishedMismatch},
		{model.StepUpdatePublishedConfig, lambdasteps.ErrUpdateFailed},
		{model.StepPublishVersion, lambdasteps.ErrPublishedMismatch},
	} {
		for name, tc := range map[string]struct {
			lister  esmLister
			blocked bool
		}{
			"mapping on $LATEST":   {esmLister{arns: []string{arnLatest}}, true},
			"mapping on the alias": {esmLister{arns: []string{arnAlias}}, false},
			"mappings unreadable":  {esmLister{err: errors.New("throttled")}, true},
		} {
			t.Run(fmt.Sprintf("%s %v/%s", sentinel.kind, sentinel.err, name), func(t *testing.T) {
				_, s, x := movedA(t)
				s.r.d.Clients.Lifecycle = tc.lister
				serr := inject(t, s, sentinel.kind, fmt.Errorf("%w: x", sentinel.err), nil)
				_, err := x.failStep(serr)
				var be *BlockedError
				var rb *RolledBackError
				if tc.blocked && !errors.As(err, &be) || !tc.blocked && !errors.As(err, &rb) {
					t.Fatalf("blocked=%v err = %v", tc.blocked, err)
				}
			})
		}
	}
}

// A RECONCILE_HTTP_API that was CONFIRMED before the failure is not undone here (R4
// restores the stage): the aliases come back and the operation BLOCKS.
func TestAnEarlierConfirmedHTTPAPIBlocks(t *testing.T) {
	_, s, x := movedA(t)
	if _, err := s.Kit.Engine.Run(t.Context(), engine.Spec{Kind: model.StepReconcileHTTPAPI, Desired: "{}",
		Call: func(context.Context) (string, error) { return "{}", nil }}); err != nil {
		t.Fatal(err)
	}
	serr := inject(t, s, model.StepValidateStage, &lambdatypes.InvalidParameterValueException{Message: ptr("x")}, nil)
	_, err := x.failStep(serr)
	var be *BlockedError
	var re *RestoreError
	if !errors.As(err, &be) || !errors.As(err, &re) || len(re.Irreversible) != 1 || re.Irreversible[0] != string(model.StepReconcileHTTPAPI) {
		t.Fatalf("err = %v", err)
	}
}

// failQuery makes the ledger read fail once armed.
type failQuery struct {
	awsapi.DynamoDB
	armed atomic.Bool
}

func (f *failQuery) Query(ctx context.Context, in *dynamodb.QueryInput, o ...func(*dynamodb.Options)) (*dynamodb.QueryOutput, error) {
	if f.armed.Load() {
		return nil, errors.New("throttled")
	}
	return f.DynamoDB.Query(ctx, in, o...)
}

// If the ledger cannot be read, nothing is known about earlier irreversible steps: the
// operation blocks, it does not close ROLLED_BACK on "nothing irreversible".
func TestAnUnreadableLedgerBlocksInsteadOfClosingRolledBack(t *testing.T) {
	e := newEnv(t)
	fq := &failQuery{DynamoDB: e.ddb}
	e.flaky.DynamoDB = fq
	e.serverlessFn("a", "code-a")
	e.seedService()
	h := e.uploadPkg(i64(1), pkgFn{key: "a", code: "code-a2"})
	s := mustRunExec(t, e, e.execInput(h, "x1"))
	x := newExecutor(s)
	if err := x.start(); err != nil {
		t.Fatal(err)
	}
	for _, ps := range s.Plan.Steps {
		if err := x.step(ps); err != nil {
			t.Fatal(err)
		}
		if ps.Kind == model.StepUpdateAlias {
			break
		}
	}
	serr := inject(t, s, model.StepValidateStage, &lambdatypes.InvalidParameterValueException{Message: ptr("x")}, nil)
	fq.armed.Store(true)
	_, err := x.failStep(serr)
	var be *BlockedError
	var rb *RolledBackError
	if errors.As(err, &rb) || !errors.As(err, &be) {
		t.Fatalf("err = %v", err)
	}
}

// unknownRestoreFor makes only the restoration of one function UNKNOWN.
type unknownRestoreFor struct {
	unknownRestoreLambda
	function string
}

func (l *unknownRestoreFor) UpdateAlias(ctx context.Context, in *lambda.UpdateAliasInput, o ...func(*lambda.Options)) (*lambda.UpdateAliasOutput, error) {
	if ptrVal(in.FunctionName) != l.function {
		return l.shaLambda.UpdateAlias(ctx, in, o...)
	}
	return l.unknownRestoreLambda.UpdateAlias(ctx, in, o...)
}

// The restoration of an EARLIER function (in the restoreAll loop, not in the failing
// step) is left UNKNOWN: the block is AWS_RESULT_UNKNOWN and points at that step.
func TestAnEarlierFunctionsRestorationLeftUnknownBlocksOnThatStep(t *testing.T) {
	e := newEnv(t)
	e.serverlessFn("a", "code-a")
	e.serverlessFn("b", "code-b")
	e.seedService()
	h := e.uploadPkg(i64(1), pkgFn{key: "a", code: "code-a2"}, pkgFn{key: "b", code: "code-b2"})
	e.lam.SetRoller(func() float64 { return 0 })
	e.lam.SetInvokeHandler(e.names["b"], "live", func(version string, _ []byte) (fakes.InvokeResult, error) {
		if version == "2" {
			return fakes.InvokeResult{FunctionError: "Unhandled"}, nil
		}
		return fakes.InvokeResult{}, nil
	})
	d := e.execDeps()
	rl := &unknownRestoreFor{unknownRestoreLambda: unknownRestoreLambda{shaLambda: d.Clients.Lambda.(shaLambda)}, function: e.names["a"]}
	d.Clients.Lambda, d.Clients.Reader = rl, rl
	s, err := Run(t.Context(), d, e.execInput(h, "x1"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Finish(nil) })
	res, err := s.Execute()
	var be *BlockedError
	if !errors.As(err, &be) || be.Reason != model.BlockAWSResultUnknown {
		t.Fatalf("err = %v result %+v", err, res)
	}
	pending := int64(0)
	for i, r := range e.steps(t, res.OpID) {
		if r.Status == model.StepUnknown {
			pending = int64(i + 1)
		}
	}
	if pending == 0 || res.BlockStep != pending {
		t.Fatalf("block step %d, the pending restoration is step %d", res.BlockStep, pending)
	}
}

// What the ROLLED_BACK close writes as the baseline is the observation AFTER the
// rollback, not the one the plan was made from. Here the deploy sets reserved
// concurrency before the validation fails; the final observation has it, the plan's has
// not. The next deploy of the same package compares reserved concurrency against that
// baseline: with the right baseline there is no drift, with the plan's one there is.
func TestRolledBackBaselineIsTheObservationAfterTheRollback(t *testing.T) {
	e := newEnv(t)
	e.serverlessFn("a", "code-a")
	e.seedService()
	cfg := baseConfig()
	cfg["concurrency"] = set(5)
	h := e.uploadPkg(i64(1), pkgFn{key: "a", code: "code-a2", config: cfg})
	e.lam.SetRoller(func() float64 { return 0 })
	e.lam.SetInvokeHandler(e.names["a"], "live", func(version string, _ []byte) (fakes.InvokeResult, error) {
		if version == "2" {
			return fakes.InvokeResult{FunctionError: "Unhandled"}, nil
		}
		return fakes.InvokeResult{}, nil
	})
	_, res, err := execute(t, e, e.execInput(h, "x1"))
	if !errors.As(err, new(*RolledBackError)) || res.Status != model.OpRolledBack {
		t.Fatalf("setup: err %v result %+v", err, res)
	}
	e.lam.SetInvokeHandler(e.names["a"], "live", nil)
	h2 := e.uploadPkg(i64(2), pkgFn{key: "a", code: "code-a3", config: cfg})
	s, err := Run(t.Context(), e.execDeps(), e.execInput(h2, "x2"))
	var de *planner.DriftError
	if errors.As(err, &de) {
		t.Fatalf("the next deploy reads the rollback's own change as drift: %v", err)
	}
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	s.Finish(nil)
}
