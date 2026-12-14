package run

// A multi-call global step (ENSURE_IAM, RECONCILE_HTTP_API, SYNC_TRIGGERS) cut halfway by a throttle that
// exhausts the retries: some of its calls applied, a later one was refused beyond the budget. That is a real
// partial state, so the operation BLOCKS (it is not a definite rejection), the cause is in the ledger and in
// `status`, and the way out is `resume` where the plan allows it (ENSURE_IAM, which runs before any alias
// moves) or `rollback` where the aliases had already moved and were restored (the other two: see
// requireResumeRefusedAfterRestore).

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/aws/smithy-go"

	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	rec "github.com/Drafteame/draft-deploy/internal/recovery/recover"
	"github.com/Drafteame/draft-deploy/internal/recovery/steps/lifecycle"
	"github.com/Drafteame/draft-deploy/internal/recovery/store"
)

func chiThrottle() error {
	return &smithy.GenericAPIError{Code: "ThrottlingException", Message: "Rate exceeded", Fault: smithy.FaultClient}
}

func TestMultiCallStepCutByAnExhaustedThrottleBlocksAndIsResolvedByResumeOrRollback(t *testing.T) {
	for _, tc := range []struct {
		name   string
		kind   model.StepKind
		op     string
		after  int
		events bool
		landed func(chiSnapshot) bool // part of the step is in AWS
	}{
		{"ENSURE_IAM", model.StepEnsureIAM, "PutPolicy", 1, false, func(s chiSnapshot) bool { return len(s.Role) == 3 }},
		{"RECONCILE_HTTP_API", model.StepReconcileHTTPAPI, "PromoteStage", 0, false, func(s chiSnapshot) bool { return !s.ServesNew && s.Definition != "" && len(s.Permissions) == 1 }},
		{"SYNC_TRIGGERS", model.StepSyncTriggers, "PutTargets", 0, true, func(s chiSnapshot) bool { return len(s.Mappings) == 1 && len(s.Rules) == 1 && len(s.Targets) == 0 }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var opts []chiOption
			if !tc.events {
				opts = append(opts, chiNoEvents)
			}
			c := newChiSvc(t, opts...)
			before := c.e.state(t)
			c.w.refuse(tc.op, tc.after, chiThrottle())
			sess, res, err := c.deploy(t, "x1")

			var be *BlockedError
			if !errors.As(err, &be) || errors.As(err, new(*OperationFailedError)) || errors.As(err, new(*RolledBackError)) {
				t.Fatalf("err = %v, want the operation BLOCKED (partly applied is not a definite rejection)", err)
			}
			if res.Status != model.OpBlocked || res.BlockReason != model.BlockAWSError {
				t.Fatalf("result = %+v, want BLOCKED AWS_ERROR", res)
			}
			if got := c.w.refusals(tc.op); got < 2 {
				t.Fatalf("%s was refused %d times: the throttle must have been retried until the retries ran out", tc.op, got)
			}
			if !tc.landed(c.w.snapshot()) {
				t.Fatalf("snapshot = %s: the step was meant to be partly applied", c.w.snapshot())
			}
			var failed []model.Step
			for _, r := range c.e.steps(t, res.OpID) {
				if r.Status == model.StepFailed {
					failed = append(failed, r)
				}
			}
			if len(failed) != 1 || failed[0].Kind != tc.kind {
				t.Fatalf("FAILED steps = %+v, want only %s", failed, tc.kind)
			}
			// The cause is in the ledger: in the step row of a global step, in the FUNCTION row of the lane for
			// SYNC_TRIGGERS (it names its function).
			cause := failed[0].FailureCause
			if failed[0].Function != "" {
				row, gerr := c.e.store.GetFunction(t.Context(), rPK, res.OpID, "a")
				if gerr != nil {
					t.Fatal(gerr)
				}
				cause = row.FailureCause
			}
			if !strings.Contains(cause, "throttle") {
				t.Fatalf("failure cause = %q, want the throttle recorded in the ledger", cause)
			}
			if v := c.e.aliasVersion(t, "a"); v != "1" {
				t.Fatalf("alias on %q, want the previous version 1", v)
			}
			if st := c.e.state(t); st.Availability != model.AvailabilityBlocked || st.ActiveOperationID != res.OpID || st.Generation != before.Generation {
				t.Fatalf("state = %+v, want BLOCKED under the operation, generation unchanged", st)
			}

			// `status` shows the cause.
			sr := rec.NewStatusReader(c.e.store, nil, "state", c.e.clk.Now)
			got, serr := sr.Service(t.Context(), rec.StatusRequest{Account: rAccount, Region: rRegion, Service: rService, Stage: rStage})
			if serr != nil {
				t.Fatal(serr)
			}
			shown := false
			for _, st := range got.Steps {
				shown = shown || (st.Kind == tc.kind && strings.Contains(st.FailureCause, "throttle"))
			}
			for _, lf := range got.LaneFailures {
				shown = shown || strings.Contains(lf.Cause, "throttle")
			}
			if !shown {
				t.Fatalf("status steps = %+v, want the failure cause of %s (or a lane failure %+v)", got.Steps, tc.kind, got.LaneFailures)
			}

			c.e.die(sess)
			c.w.allow(tc.op)
			switch {
			case tc.kind == model.StepEnsureIAM:
				// The IAM step runs before any function is touched: resume runs it again and finishes the release.
				want, _ := chiControl(t, chiNoEvents)
				rrep, err := Resume(t.Context(), c.deps(), c.resumeInput(t))
				if err != nil || rrep.Result != "SUCCEEDED" || rrep.ClosedGeneration != 2 {
					t.Fatalf("Resume: %v (%+v)", err, rrep)
				}
				chiLimited(t, c.w.snapshot(), want, "after the resume")
				if v := c.e.aliasVersion(t, "a"); v != "2" {
					t.Fatalf("alias on %q after the resume, want 2", v)
				}
			case tc.kind == model.StepReconcileHTTPAPI:
				// The aliases had moved and were restored: resume refuses (it would read the validation of the restore as a finished rollout).
				requireResumeRefusedAfterRestore(t, c, res.OpID)
			default:
				if _, err := Resume(t.Context(), c.deps(), c.resumeInput(t)); !errors.Is(err, lifecycle.ErrLedgerNotClean) {
					t.Fatalf("Resume: %v, want the ledger refused (a plan with SYNC_TRIGGERS)", err)
				}
				c.e.clk.Advance(store.LeaseDuration + time.Minute)
				rb, err := c.rollbackRun(t, 4823)
				if err != nil || rb.Status != model.OpRolledBack {
					t.Fatalf("rollback: %v (%+v)", err, rb)
				}
			}
		})
	}
}
