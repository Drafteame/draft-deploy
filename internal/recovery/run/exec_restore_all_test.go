package run

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/service/lambda"
	lambdatypes "github.com/aws/aws-sdk-go-v2/service/lambda/types"

	"github.com/Drafteame/draft-deploy/internal/recovery/engine"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/testkit/fakes"
)

// failRestoreLambda refuses the move that puts a function back on its blue version.
type failRestoreLambda struct {
	shaLambda
	function string
}

func (l failRestoreLambda) UpdateAlias(ctx context.Context, in *lambda.UpdateAliasInput, o ...func(*lambda.Options)) (*lambda.UpdateAliasOutput, error) {
	if ptrVal(in.FunctionName) == l.function && ptrVal(in.FunctionVersion) == "1" && (in.RoutingConfig == nil || len(in.RoutingConfig.AdditionalVersionWeights) == 0) {
		return nil, &lambdatypes.InvalidParameterValueException{Message: ptr("refused")}
	}
	return l.shaLambda.UpdateAlias(ctx, in, o...)
}

// restoreOrder is the order of the functions of the UPDATE_ALIAS rows that follow the
// first FAILED step: the restorations, as the ledger recorded them.
func restoreOrder(rows []model.Step) []string {
	var out []string
	failed := false
	for _, r := range rows {
		if r.Status == model.StepFailed && !failed {
			failed = true
			if r.Kind != model.StepUpdateAlias {
				continue
			}
		}
		if failed && r.Kind == model.StepUpdateAlias {
			var d struct {
				Function string `json:"function"`
			}
			_ = json.Unmarshal([]byte(r.Desired), &d)
			out = append(out, d.Function)
		}
	}
	return out
}

// Three functions moved and the third fails its validation: the third is restored in
// its step, then the second (whose restoration is REFUSED) and the first, in reverse
// order, without stopping at the failure. The operation BLOCKS and says which came
// back and which did not.
func TestExecuteRestoresEveryMovedAliasInReverseOrderEvenIfOneFails(t *testing.T) {
	e := newEnv(t)
	for _, k := range []string{"a", "b", "c"} {
		e.serverlessFn(k, "code-"+k)
	}
	e.seedService()
	h := e.uploadPkg(i64(1), pkgFn{key: "a", code: "code-a2"}, pkgFn{key: "b", code: "code-b2"}, pkgFn{key: "c", code: "code-c2"})
	e.lam.SetRoller(func() float64 { return 0 })
	e.lam.SetInvokeHandler(e.names["c"], "live", func(version string, _ []byte) (fakes.InvokeResult, error) {
		if version == "2" {
			return fakes.InvokeResult{FunctionError: "Unhandled"}, nil
		}
		return fakes.InvokeResult{}, nil
	})
	d := e.execDeps()
	d.Clients.Lambda = failRestoreLambda{shaLambda: d.Clients.Lambda.(shaLambda), function: e.names["b"]}
	s, err := Run(t.Context(), d, e.execInput(h, "x1"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Finish(nil) })
	res, err := s.Execute()
	var be *BlockedError
	var re *RestoreError
	if !errors.As(err, &be) || !errors.As(err, &re) || res.Status != model.OpBlocked {
		t.Fatalf("err = %v result %+v", err, res)
	}
	if _, bad := re.NotRestored["b"]; !bad || len(re.NotRestored) != 1 || !strings.Contains(re.Error(), "NOT restored") {
		t.Fatalf("detail = %v", re)
	}
	for k, want := range map[string]string{"a": "1", "c": "1", "b": "2"} {
		if v, w := aliasOf(t, e, k); v != want || len(w) != 0 {
			t.Errorf("%s alias = %s %v, want %s", k, v, w, want)
		}
	}
	got := restoreOrder(e.steps(t, res.OpID))
	want := []string{e.names["c"], e.names["b"], e.names["a"]}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("restoration order = %v, want %v (reverse of the movement)", got, want)
	}
}

// A failed DELETE verified not applied (the function is still there) after a function
// rolled out: the alias is restored and validated and the operation closes ROLLED_BACK.
func TestExecuteFailedDeleteVerifiedNotAppliedRestoresAndClosesRolledBack(t *testing.T) {
	e := newEnv(t)
	e.serverlessFn("a", "code-a")
	e.serverlessFn("old", "code-old")
	e.seedService()
	h := e.uploadPkg(i64(1), pkgFn{key: "a", code: "code-a2"})
	e.lam.RejectNext("DeleteFunction", errors.New("connection reset by peer"))
	_, res, err := execute(t, e, e.execInput(h, "x1"))
	var rb *RolledBackError
	if !errors.As(err, &rb) || res.Status != model.OpRolledBack || !errors.Is(err, engine.ErrNotApplied) {
		t.Fatalf("err = %v result %+v", err, res)
	}
	if v, w := aliasOf(t, e, "a"); v != "1" || len(w) != 0 {
		t.Fatalf("alias = %s %v", v, w)
	}
	// The delete failed, so the function still exists and must stay in the baseline.
	st, _ := e.store.GetState(t.Context(), rPK)
	if doc, err := e.bl.Get(t.Context(), rService, rStage, st.Generation, st.BaselineSHA256); err != nil || doc.Snapshot.Functions["old"].Name == "" {
		t.Fatalf("the function whose delete failed is not in the baseline: %v %v", doc.Snapshot.Functions, err)
	}
}

// A multi-call step (HTTP API, triggers, IAM) that FAILED without a verify that read
// AWS may have applied part of its work: the aliases come back but the operation
// BLOCKS. A single-call step (a delete) that FAILED applied nothing: ROLLED_BACK.
func TestFailStepClosesRolledBackOnlyWhenTheFailedStepAppliedNothing(t *testing.T) {
	for name, tc := range map[string]struct {
		kind    model.StepKind
		blocked bool
	}{
		"RECONCILE_HTTP_API": {model.StepReconcileHTTPAPI, true},
		"SYNC_TRIGGERS":      {model.StepSyncTriggers, true},
		"ENSURE_IAM":         {model.StepEnsureIAM, true},
		"DELETE_FUNCTION":    {model.StepDeleteFunction, false},
	} {
		t.Run(name, func(t *testing.T) {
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
			cause := &lambdatypes.InvalidParameterValueException{Message: ptr("rejected half way")}
			_, serr := s.Kit.Engine.Run(t.Context(), engine.Spec{Kind: tc.kind, Function: "x", Desired: "{}",
				Call: func(context.Context) (string, error) { return "", cause }})
			if serr == nil {
				t.Fatal("the step must fail")
			}
			res, err := x.failStep(serr)
			var be *BlockedError
			var rb *RolledBackError
			if tc.blocked && (!errors.As(err, &be) || res.Status != model.OpBlocked) || !tc.blocked && (!errors.As(err, &rb) || res.Status != model.OpRolledBack) {
				t.Fatalf("err = %v result %+v", err, res)
			}
			if v, w := aliasOf(t, e, "a"); v != "1" || len(w) != 0 {
				t.Fatalf("the alias did not come back: %s %v", v, w)
			}
		})
	}
}
