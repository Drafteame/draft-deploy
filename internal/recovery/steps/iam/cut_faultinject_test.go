//go:build faultinject

package iam_test

import (
	"errors"
	"reflect"
	"testing"

	"github.com/Drafteame/draft-deploy/internal/config"
	"github.com/Drafteame/draft-deploy/internal/recovery/engine"
	"github.com/Drafteame/draft-deploy/internal/recovery/fault"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	faults "github.com/Drafteame/draft-deploy/internal/recovery/testkit/fault"
)

// Cutting the process at each of the four phases and resuming leaves the role
// exactly as a deploy without cuts does (PLAN X8 "Listo cuando").
func TestCutMidwayAndResumeLeavesTheSameRoleAsAnUncutDeploy(t *testing.T) {
	in := input(map[string]map[string]any{"a": policy("*", "s3:GetObject", "s3:PutObject"), "b": policy("*", "sqs:SendMessage")})
	seed := func(e *env) {
		// The role has no trust yet, so adding the service is an addition the IAM rule lets through; a role that
		// trusted another service would make the deploy a removal that needs --allow-iam-removal.
		e.iam.seed(roleName, nil, config.ManagedBy, map[string]map[string]any{"a": policy("*", "s3:GetObject")})
	}

	ref := newEnv(t)
	seed(ref)
	if _, err := ref.steps(ref.engine()).EnsureIAM(t.Context(), in); err != nil {
		t.Fatal(err)
	}
	want, _ := ref.iam.role(roleName)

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
			if _, err := e.steps(e.engine()).EnsureIAM(t.Context(), in); !errors.Is(err, faults.ErrCut) {
				t.Fatalf("err = %v, want the cut", err)
			}
			restore() // the old process died

			rows := e.ledger()
			if len(rows) != tc.wantRows {
				t.Fatalf("ledger = %+v", rows)
			}
			fresh := e.steps(e.engine())
			again := in
			if tc.wantRows == 1 {
				if _, err := fresh.EnsureIAM(t.Context(), in); !errors.Is(err, engine.ErrPreviousNotConfirmed) {
					t.Fatalf("next step = %v, want it blocked by the INTENT", err)
				}
				res, rerr := e.engine().Resolve(t.Context(), engine.ResolveSpec{Verify: fresh.VerifyIAM(in)})
				if res.Status != tc.wantResolve || (tc.wantResolve == model.StepConfirmed) != (rerr == nil) {
					t.Fatalf("resolve = %+v, %v; want %s", res, rerr, tc.wantResolve)
				}
				again.Retry = tc.wantResolve == model.StepFailed
			}
			if tc.wantResolve != model.StepConfirmed {
				if _, err := e.steps(e.engine()).EnsureIAM(t.Context(), again); err != nil {
					t.Fatalf("re-run: %v", err)
				}
			}
			got, _ := e.iam.role(roleName)
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("role after cut and resume:\n%+v\nuncut:\n%+v", got, want)
			}
		})
	}
}
