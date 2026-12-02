//go:build faultinject

package triggers_test

import (
	"errors"
	"reflect"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"

	"github.com/Drafteame/draft-deploy/internal/recovery/engine"
	"github.com/Drafteame/draft-deploy/internal/recovery/fault"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	faults "github.com/Drafteame/draft-deploy/internal/recovery/testkit/fault"
)

// A cut while an adopted Serverless rule is synced, resumed, leaves what an uncut
// sync leaves: the same rule, one alias target and no second permission.
func TestCutWhileAdoptingAServerlessRuleAndResume(t *testing.T) {
	in := inWith(scheduleEvent(map[string]any{"ruleName": slsRule}))
	seed := func(e *env) { e.aws.seedServerless(slsRule, "sls-unqualified", unqualified) }
	ref := newEnv(t)
	seed(ref)
	if _, err := ref.steps(ref.engine()).Sync(t.Context(), in); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		phase       fault.Phase
		wantRows    int
		wantResolve model.StepStatus
	}{
		{fault.BeforeIntent, 0, ""},
		{fault.AfterIntent, 1, model.StepFailed},
		{fault.AfterCall, 1, model.StepConfirmed},
		{fault.BeforeConfirm, 1, model.StepConfirmed},
	} {
		t.Run(string(tc.phase), func(t *testing.T) {
			e := newEnv(t)
			seed(e)
			h, err := faults.NewCutHook("1:"+string(tc.phase), nil)
			if err != nil {
				t.Fatal(err)
			}
			restore := faults.Install(h)
			t.Cleanup(restore)
			if _, err := e.steps(e.engine()).Sync(t.Context(), in); !errors.Is(err, faults.ErrCut) {
				t.Fatalf("err = %v, want the cut", err)
			}
			restore()
			again := in
			if tc.wantRows == 1 {
				fresh := e.steps(e.engine())
				res, rerr := e.engine().Resolve(t.Context(), engine.ResolveSpec{Function: fn, Verify: fresh.VerifySync(in)})
				if res.Status != tc.wantResolve || (tc.wantResolve == model.StepConfirmed) != (rerr == nil) {
					t.Fatalf("resolve = %+v, %v; want %s", res, rerr, tc.wantResolve)
				}
				again.Retry = tc.wantResolve == model.StepFailed
			}
			if tc.wantResolve != model.StepConfirmed {
				if _, err := e.steps(e.engine()).Sync(t.Context(), again); err != nil {
					t.Fatalf("re-run: %v", err)
				}
			}
			ids := func(x *env) (out []string) {
				for _, tg := range x.aws.targets[slsRule] {
					out = append(out, aws.ToString(tg.Id)+"="+aws.ToString(tg.Arn))
				}
				return out
			}
			if !reflect.DeepEqual(e.aws.ruleNames(), ref.aws.ruleNames()) || !reflect.DeepEqual(ids(e), ids(ref)) || len(e.aws.statements) != len(ref.aws.statements) || len(e.aws.added) != 0 {
				t.Fatalf("after cut and resume: rules %v targets %v statements %d added %d; uncut: %v %v %d", e.aws.ruleNames(), ids(e), len(e.aws.statements), len(e.aws.added), ref.aws.ruleNames(), ids(ref), len(ref.aws.statements))
			}
		})
	}
}
