package run

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/service/lambda"
	lambdatypes "github.com/aws/aws-sdk-go-v2/service/lambda/types"

	"github.com/Drafteame/draft-deploy/internal/recovery/engine"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/steps/alias"
	lambdasteps "github.com/Drafteame/draft-deploy/internal/recovery/steps/lambda"
	"github.com/Drafteame/draft-deploy/internal/recovery/steps/lifecycle"
	"github.com/Drafteame/draft-deploy/internal/recovery/steps/runtime"
	"github.com/Drafteame/draft-deploy/internal/recovery/steps/triggers"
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

// The failed step closes ROLLED_BACK unless its effect touches traffic, the API or the
// triggers: a rejected call, a verify that said not applied, and code, configuration or
// publish applied with a later check that failed ($LATEST is never reverted: the same
// state a normal rollback leaves) all roll back, the last ones only if no trigger points
// at $LATEST. A function created and then found broken is an orphan, and a multi-call step
// without a verify may have applied part: they block. Provisioned concurrency that did not
// become READY is the documented exception (parity with the default deploy).
func TestFailedStepClosesRolledBackUnlessItTouchedTrafficTheAPIOrTriggers(t *testing.T) {
	notApplied := func(context.Context) (bool, string, error) { return false, "", nil }
	rejected := &lambdatypes.InvalidParameterValueException{Message: ptr("rejected")}
	for name, tc := range map[string]struct {
		kind    model.StepKind
		err     error
		verify  engine.VerifyFunc
		blocked bool
	}{
		"UPDATE_CODE applied, $LATEST differs":       {model.StepUpdateCode, fmt.Errorf("%w: [code]", lambdasteps.ErrLatestMismatch), nil, false},
		"UPDATE_CODE rejected by AWS":                {model.StepUpdateCode, rejected, nil, false},
		"UPDATE_PUBLISHED_CONFIG mismatch":           {model.StepUpdatePublishedConfig, fmt.Errorf("%w: [timeout]", lambdasteps.ErrPublishedMismatch), nil, false},
		"UPDATE_PUBLISHED_CONFIG update failed":      {model.StepUpdatePublishedConfig, lambdasteps.ErrUpdateFailed, nil, false},
		"UPDATE_PUBLISHED_CONFIG rejected":           {model.StepUpdatePublishedConfig, rejected, nil, false},
		"PUBLISH_VERSION mismatch":                   {model.StepPublishVersion, lambdasteps.ErrPublishedMismatch, nil, false},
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

// A trigger bound to $LATEST (no alias qualifier) would receive events with the code that
// was applied and not reverted: then the same failure BLOCKS.
func TestAppliedCodeUpdateBlocksWhenATriggerPointsAtLatest(t *testing.T) {
	e, s, x := movedA(t)
	x.plan.Steps = append(x.plan.Steps, PlanStep{Kind: model.StepSyncTriggers, Function: "a", Spec: StepSpec{Triggers: &triggers.SyncInput{Function: e.names["a"]}}})
	serr := inject(t, s, model.StepUpdateCode, fmt.Errorf("%w: [code]", lambdasteps.ErrLatestMismatch), nil)
	_, err := x.failStep(serr)
	var be *BlockedError
	if !errors.As(err, &be) {
		t.Fatalf("err = %v", err)
	}
}

// A trigger sync CONFIRMED before the failure may have added a source the old code would
// now receive events from: it blocks. A removal (remove_stale) is ignored.
func TestAnEarlierConfirmedTriggerApplyBlocksButARemovalDoesNot(t *testing.T) {
	for mode, blocked := range map[string]bool{"apply": true, "remove_stale": false} {
		t.Run(mode, func(t *testing.T) {
			_, s, x := movedA(t)
			if _, err := s.Kit.Engine.Run(t.Context(), engine.Spec{Kind: model.StepSyncTriggers, Function: "a", Desired: `{"mode":"` + mode + `"}`,
				Call: func(context.Context) (string, error) { return "{}", nil }}); err != nil {
				t.Fatal(err)
			}
			serr := inject(t, s, model.StepValidateStage, &lambdatypes.InvalidParameterValueException{Message: ptr("x")}, nil)
			_, err := x.failStep(serr)
			var be *BlockedError
			if blocked != errors.As(err, &be) {
				t.Fatalf("blocked=%v, err = %v", blocked, err)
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
// alias moved. a's alias is restored and, $LATEST not being reverted anyway, the
// operation closes ROLLED_BACK.
func TestExecuteAppliedCodeUpdateWithAMismatchRollsBackAfterRestoringTheAliases(t *testing.T) {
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
	if !errors.As(err, &rb) || errors.As(err, &be) || res.Status != model.OpRolledBack {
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
	if serves, _, _, err := x.aliasState(p, "1"); err != nil || !serves {
		t.Fatalf("a split alias with the new version as the additional one: serves=%v err=%v", serves, err)
	}
	set("1", map[string]float64{})
	if serves, onBlue, _, _ := x.aliasState(p, "1"); serves || !onBlue {
		t.Fatalf("whole on blue: serves=%v onBlue=%v", serves, onBlue)
	}
	set("3", map[string]float64{})
	if serves, onBlue, _, _ := x.aliasState(p, "1"); serves || onBlue {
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
	_ = inject(t, s, model.StepSyncTriggers, &lambdatypes.InvalidParameterValueException{}, nil)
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
	if msg, bad := re.NotRestored["a"]; !bad || !strings.Contains(msg, "version "+third) {
		t.Fatalf("detail = %v", re)
	}
}

// A restoration that is itself left UNKNOWN is what needs resolving: the block says
// AWS_RESULT_UNKNOWN and points at THAT step, not at the original failure.
func TestARestorationLeftUnknownBlocksOnThatStep(t *testing.T) {
	e := newEnv(t)
	e.serverlessFn("a", "code-a")
	e.seedService()
	h := e.uploadPkg(i64(1), pkgFn{key: "a", code: "code-a2"})
	e.lam.SetRoller(func() float64 { return 0 })
	e.lam.SetInvokeHandler(e.names["a"], "live", func(version string, _ []byte) (fakes.InvokeResult, error) {
		if version == "2" {
			return fakes.InvokeResult{FunctionError: "Unhandled"}, nil
		}
		return fakes.InvokeResult{}, nil
	})
	d := e.execDeps()
	rl := &unknownRestoreLambda{shaLambda: d.Clients.Lambda.(shaLambda)}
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
	rows := e.steps(t, res.OpID)
	pending := int64(0)
	for i, r := range rows {
		if r.Status == model.StepUnknown {
			pending = int64(i + 1)
		}
	}
	if pending == 0 || res.BlockStep != pending {
		t.Fatalf("block step %d, the pending restoration is step %d", res.BlockStep, pending)
	}
}

// unknownRestoreLambda: the move back to blue is not applied and, once it was tried, no
// read can say so (the restoration is left UNKNOWN).
type unknownRestoreLambda struct {
	shaLambda
	tried bool
}

func (l *unknownRestoreLambda) UpdateAlias(ctx context.Context, in *lambda.UpdateAliasInput, o ...func(*lambda.Options)) (*lambda.UpdateAliasOutput, error) {
	if ptrVal(in.FunctionVersion) == "1" && (in.RoutingConfig == nil || len(in.RoutingConfig.AdditionalVersionWeights) == 0) {
		l.tried = true
		return nil, errors.New("connection reset by peer")
	}
	return l.shaLambda.UpdateAlias(ctx, in, o...)
}

func (l *unknownRestoreLambda) GetAlias(ctx context.Context, in *lambda.GetAliasInput, o ...func(*lambda.Options)) (*lambda.GetAliasOutput, error) {
	if l.tried {
		return nil, errors.New("connection reset by peer")
	}
	return l.shaLambda.GetAlias(ctx, in, o...)
}

func (l *unknownRestoreLambda) GetFunction(ctx context.Context, in *lambda.GetFunctionInput, o ...func(*lambda.Options)) (*lambda.GetFunctionOutput, error) {
	if l.tried {
		return nil, errors.New("connection reset by peer")
	}
	return l.shaLambda.GetFunction(ctx, in, o...)
}
