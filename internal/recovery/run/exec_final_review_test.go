package run

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/aws/aws-sdk-go-v2/service/lambda"
	lambdatypes "github.com/aws/aws-sdk-go-v2/service/lambda/types"

	"github.com/Drafteame/draft-deploy/internal/recovery/engine"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/steps/alias"
	lambdasteps "github.com/Drafteame/draft-deploy/internal/recovery/steps/lambda"
	"github.com/Drafteame/draft-deploy/internal/recovery/steps/lifecycle"
	"github.com/Drafteame/draft-deploy/internal/recovery/steps/runtime"
	"github.com/Drafteame/draft-deploy/internal/recovery/testkit/fakes"
)

// movedA builds an executor whose function "a" has rolled out (its alias moved to the
// new version, UPDATE_ALIAS CONFIRMED) and stops before anything else.
func movedA(t *testing.T) (*env, *Session, *executor) {
	t.Helper()
	e := newEnv(t)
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
	return e, s, x
}

// inject closes a ledger step of the given kind FAILED with err as the call's answer.
func inject(t *testing.T, s *Session, kind model.StepKind, callErr error, verify engine.VerifyFunc) error {
	t.Helper()
	_, err := s.Kit.Engine.Run(t.Context(), engine.Spec{Kind: kind, Function: "x", Desired: "{}", Verify: verify,
		Call: func(context.Context) (string, error) { return "", callErr }})
	if err == nil {
		t.Fatal("the step must fail")
	}
	return err
}

// "Applied nothing" is only a rejection of the call or a verify that read AWS: the
// sentinels of a check or a wait AFTER the call mean the change may be applied and
// block, even though the aliases come back. The provisioned concurrency that did not
// become READY is the documented exception (parity with the default deploy).
func TestFailedStepClosesRolledBackOnlyWhenItAppliedNothing(t *testing.T) {
	notApplied := func(context.Context) (bool, string, error) { return false, "", nil }
	rejected := &lambdatypes.InvalidParameterValueException{Message: ptr("rejected")}
	for name, tc := range map[string]struct {
		kind    model.StepKind
		err     error
		verify  engine.VerifyFunc
		blocked bool
	}{
		"UPDATE_CODE applied, $LATEST differs":       {model.StepUpdateCode, fmt.Errorf("%w: [code]", lambdasteps.ErrLatestMismatch), nil, true},
		"UPDATE_CODE rejected by AWS":                {model.StepUpdateCode, rejected, nil, false},
		"UPDATE_PUBLISHED_CONFIG mismatch":           {model.StepUpdatePublishedConfig, fmt.Errorf("%w: [timeout]", lambdasteps.ErrPublishedMismatch), nil, true},
		"UPDATE_PUBLISHED_CONFIG update failed":      {model.StepUpdatePublishedConfig, lambdasteps.ErrUpdateFailed, nil, true},
		"UPDATE_PUBLISHED_CONFIG rejected":           {model.StepUpdatePublishedConfig, rejected, nil, false},
		"PUBLISH_VERSION mismatch":                   {model.StepPublishVersion, lambdasteps.ErrPublishedMismatch, nil, true},
		"CREATE_FUNCTION created in failed state":    {model.StepCreateFunction, lifecycle.ErrCreateFailed, nil, true},
		"provisioned FAILED (documented exception)":  {model.StepUpdateUnpublishedField, fmt.Errorf("%w: FAILED", runtime.ErrProvisionedFailed), nil, false},
		"provisioned timeout (documented exception)": {model.StepUpdateUnpublishedField, runtime.ErrProvisionedTimeout, nil, false},
		"reserved concurrency rejected":              {model.StepUpdateUnpublishedField, rejected, nil, false},
		"SYNC_TRIGGERS failed without verify":        {model.StepSyncTriggers, rejected, nil, true},
		// A multi-call step is "not applied" only when the verify read AWS and said so.
		"SYNC_TRIGGERS verified not applied": {model.StepSyncTriggers, errors.New("connection reset by peer"), notApplied, false},
	} {
		t.Run(name, func(t *testing.T) {
			e, s, x := movedA(t)
			serr := inject(t, s, tc.kind, tc.err, tc.verify)
			res, err := x.failStep(serr)
			var be *BlockedError
			var rb *RolledBackError
			switch {
			case tc.blocked && (!errors.As(err, &be) || res.Status != model.OpBlocked):
				t.Fatalf("must block: err = %v result %+v", err, res)
			case !tc.blocked && (!errors.As(err, &rb) || res.Status != model.OpRolledBack):
				t.Fatalf("must close ROLLED_BACK: err = %v result %+v", err, res)
			}
			if v, w := aliasOf(t, e, "a"); v != "1" || len(w) != 0 {
				t.Fatalf("the alias did not come back: %s %v", v, w)
			}
		})
	}
}

// badShaLambda makes the settle read of $LATEST after UpdateFunctionCode show other
// code: the update was applied and then X3's check fails (ErrLatestMismatch).
type badShaLambda struct {
	shaLambda
	function string
	armed    *bool
}

func (l badShaLambda) UpdateFunctionCode(ctx context.Context, in *lambda.UpdateFunctionCodeInput, o ...func(*lambda.Options)) (*lambda.UpdateFunctionCodeOutput, error) {
	out, err := l.shaLambda.UpdateFunctionCode(ctx, in, o...)
	if err == nil && ptrVal(in.FunctionName) == l.function {
		*l.armed = true
	}
	return out, err
}

func (l badShaLambda) GetFunction(ctx context.Context, in *lambda.GetFunctionInput, o ...func(*lambda.Options)) (*lambda.GetFunctionOutput, error) {
	out, err := l.shaLambda.GetFunction(ctx, in, o...)
	if err == nil && *l.armed && ptrVal(in.FunctionName) == l.function && out.Configuration != nil {
		out.Configuration.CodeSha256 = ptr("other-code")
	}
	return out, err
}

// End to end: function b's code update is applied and then its check fails, after a's
// alias moved. a's alias is restored and the operation BLOCKS (b may have changed).
func TestExecuteAppliedCodeUpdateWithAMismatchBlocksAfterRestoringTheAliases(t *testing.T) {
	e := newEnv(t)
	e.serverlessFn("a", "code-a")
	e.serverlessFn("b", "code-b")
	e.seedService()
	h := e.uploadPkg(i64(1), pkgFn{key: "a", code: "code-a2"}, pkgFn{key: "b", code: "code-b2"})
	d := e.execDeps()
	armed := false
	d.Clients.Lambda = badShaLambda{shaLambda: d.Clients.Lambda.(shaLambda), function: e.names["b"], armed: &armed}
	s, err := Run(t.Context(), d, e.execInput(h, "x1"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Finish(nil) })
	res, err := s.Execute()
	var be *BlockedError
	var rb *RolledBackError
	if errors.As(err, &rb) || !errors.As(err, &be) || res.Status != model.OpBlocked {
		t.Fatalf("err = %v result %+v", err, res)
	}
	if v, w := aliasOf(t, e, "a"); v != "1" || len(w) != 0 {
		t.Fatalf("a alias = %s %v", v, w)
	}
}

// failDeleteLambda rejects the delete of one function.
type failDeleteLambda struct {
	shaLambda
	function string
}

func (l failDeleteLambda) DeleteFunction(ctx context.Context, in *lambda.DeleteFunctionInput, o ...func(*lambda.Options)) (*lambda.DeleteFunctionOutput, error) {
	if ptrVal(in.FunctionName) == l.function {
		return nil, &lambdatypes.InvalidParameterValueException{Message: ptr("refused")}
	}
	return l.shaLambda.DeleteFunction(ctx, in, o...)
}

// A function that was already deleted cannot come back: when a later delete fails the
// aliases are restored but the operation BLOCKS, never ROLLED_BACK.
func TestExecuteAnEarlierConfirmedDeleteBlocksInsteadOfRolledBack(t *testing.T) {
	e := newEnv(t)
	e.serverlessFn("a", "code-a")
	e.serverlessFn("old1", "code-old1")
	e.serverlessFn("old2", "code-old2")
	e.seedService()
	h := e.uploadPkg(i64(1), pkgFn{key: "a", code: "code-a2"})
	d := e.execDeps()
	d.Clients.Lambda = failDeleteLambda{shaLambda: d.Clients.Lambda.(shaLambda), function: e.names["old2"]}
	s, err := Run(t.Context(), d, e.execInput(h, "x1"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Finish(nil) })
	res, err := s.Execute()
	var be *BlockedError
	var re *RestoreError
	var rb *RolledBackError
	if errors.As(err, &rb) || !errors.As(err, &be) || !errors.As(err, &re) || len(re.Irreversible) == 0 || res.Status != model.OpBlocked {
		t.Fatalf("err = %v result %+v", err, res)
	}
	if v, w := aliasOf(t, e, "a"); v != "1" || len(w) != 0 {
		t.Fatalf("a alias = %s %v", v, w)
	}
}

// A split alias whose main version is still the blue one but sends part of its traffic
// to the new version counts as serving it, so it is restored; one on a third version is
// neither, and is reported instead of being counted as restored.
func TestAliasStateSeesASplitAliasAndAThirdVersion(t *testing.T) {
	e := newEnv(t)
	e.serverlessFn("a", "code-a")
	e.seedService()
	e.extraVersions(t, "a", 2) // versions 2 and 3
	h := e.uploadPkg(i64(1), pkgFn{key: "a", code: "code-a2"})
	s := mustRunExec(t, e, e.execInput(h, "x1"))
	x := newExecutor(s)
	p := alias.Params{Function: e.names["a"], Alias: "live", Version: "2"}
	set := func(version string, extra map[string]float64) {
		in := &lambda.UpdateAliasInput{FunctionName: ptr(e.names["a"]), Name: ptr("live"), FunctionVersion: ptr(version)}
		in.RoutingConfig = &lambdatypes.AliasRoutingConfiguration{AdditionalVersionWeights: extra}
		if _, err := e.lam.UpdateAlias(t.Context(), in); err != nil {
			t.Fatal(err)
		}
	}
	set("1", map[string]float64{"2": 0.5})
	if serves, _, err := x.aliasState(p, "1"); err != nil || !serves {
		t.Fatalf("a split alias with the new version as the additional one: serves=%v err=%v", serves, err)
	}
	set("1", map[string]float64{})
	if serves, onBlue, _ := x.aliasState(p, "1"); serves || !onBlue {
		t.Fatalf("whole on blue: serves=%v onBlue=%v", serves, onBlue)
	}
	set("3", map[string]float64{})
	if serves, onBlue, _ := x.aliasState(p, "1"); serves || onBlue {
		t.Fatalf("on a third version: serves=%v onBlue=%v", serves, onBlue)
	}
}

// A failing step that is still INTENT/UNKNOWN stops the restoration before it starts:
// the engine would refuse every step after it. Nothing is sent, the block says why.
func TestFailStepWithAPendingStepRestoresNothing(t *testing.T) {
	e, s, x := movedA(t)
	ctx, cancel := context.WithCancel(t.Context())
	_, serr := s.Kit.Engine.Run(ctx, engine.Spec{Kind: model.StepSyncTriggers, Function: "x", Desired: "{}",
		Call: func(context.Context) (string, error) { cancel(); return "", ctx.Err() }})
	if serr == nil {
		t.Fatal("the step must not close")
	}
	before := e.lam.CallCount("UpdateAlias")
	_, err := x.failStep(serr)
	var be *BlockedError
	var re *RestoreError
	if !errors.As(err, &be) || !errors.As(err, &re) || !re.Pending || e.lam.CallCount("UpdateAlias") != before {
		t.Fatalf("err = %v, UpdateAlias %d -> %d", err, before, e.lam.CallCount("UpdateAlias"))
	}
}

// The first failure is the one that counts: later steps (the restorations) do not
// replace it.
func TestNoteFailedKeepsTheFirstFailure(t *testing.T) {
	_, s, x := movedA(t)
	inject(t, s, model.StepSyncTriggers, &lambdatypes.InvalidParameterValueException{}, nil)
	x.noteFailed()
	if x.failedRow == nil || x.failedRow.Kind != model.StepSyncTriggers {
		t.Fatalf("failed row = %+v", x.failedRow)
	}
	if _, err := s.Kit.Engine.Run(t.Context(), engine.Spec{Kind: model.StepValidateService, Function: "x", Desired: "{}", AfterFailed: true,
		Call: func(context.Context) (string, error) { return "{}", nil }}); err != nil {
		t.Fatal(err)
	}
	x.noteFailed()
	if x.failedRow.Kind != model.StepSyncTriggers {
		t.Fatalf("the first failure was replaced by %s", x.failedRow.Kind)
	}
}

// A restoration whose validation failed (the alias is back, the service is not
// healthy) is not a clean rollback: the operation blocks and says so.
func TestARestorationThatDoesNotValidateBlocks(t *testing.T) {
	e := newEnv(t)
	e.serverlessFn("a", "code-a")
	e.seedService()
	h := e.uploadPkg(i64(1), pkgFn{key: "a", code: "code-a2"})
	e.lam.SetRoller(func() float64 { return 0 })
	failed := false
	e.lam.SetInvokeHandler(e.names["a"], "live", func(version string, _ []byte) (fakes.InvokeResult, error) {
		if version == "2" || failed {
			failed = true // once it failed, even the previous version does not answer
			return fakes.InvokeResult{FunctionError: "Unhandled"}, nil
		}
		return fakes.InvokeResult{}, nil
	})
	_, res, err := execute(t, e, e.execInput(h, "x1"))
	var be *BlockedError
	var rb *RolledBackError
	var re *RestoreError
	if errors.As(err, &rb) || !errors.As(err, &be) || !errors.As(err, &re) || res.Status != model.OpBlocked {
		t.Fatalf("err = %v result %+v", err, res)
	}
	if _, bad := re.NotRestored["a"]; !bad {
		t.Fatalf("detail = %v", re)
	}
}

// An alias that someone moved to a third version is not "already restored": it is
// reported as not restored and the operation blocks.
func TestRestoreReportsAnAliasOnAThirdVersion(t *testing.T) {
	e, s, x := movedA(t)
	e.extraVersions(t, "a", 1) // a version after the one this run published
	vs := e.versionsOf(t, "a")
	third := vs[len(vs)-1]
	if _, err := e.lam.UpdateAlias(t.Context(), &lambda.UpdateAliasInput{FunctionName: ptr(e.names["a"]), Name: ptr("live"), FunctionVersion: ptr(third),
		RoutingConfig: &lambdatypes.AliasRoutingConfiguration{AdditionalVersionWeights: map[string]float64{}}}); err != nil {
		t.Fatal(err)
	}
	serr := inject(t, s, model.StepValidateStage, &lambdatypes.InvalidParameterValueException{Message: ptr("x")}, nil)
	_, err := x.failStep(serr)
	var be *BlockedError
	var re *RestoreError
	if !errors.As(err, &be) || !errors.As(err, &re) {
		t.Fatalf("err = %v", err)
	}
	if _, bad := re.NotRestored["a"]; !bad {
		t.Fatalf("detail = %v", re)
	}
}
