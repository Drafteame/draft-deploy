package run

// DEV-1059: the authorization of `deploy --allow-iam-removal --reason` lives in the OP, so `resume`, which never has the
// flag, can finish a removal the deploy started. Two cuts of the same deploy: the process dies before the ENSURE_IAM step
// calls IAM, and after its last call (before the step is confirmed).

import (
	"context"
	"errors"
	"reflect"
	"sync/atomic"
	"testing"

	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/planner"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry"
	"github.com/Drafteame/draft-deploy/internal/resources"
)

// dyingIAM kills the process at the nth GetRole (a read, which the world itself never kills on).
type dyingIAM struct {
	resources.IAM
	calls  atomic.Int32
	dieAt  int32
	opDied string
}

func (d *dyingIAM) GetRole(ctx context.Context, name string) (resources.Role, error) {
	if d.calls.Add(1) == d.dieAt {
		panic(chiDied{op: d.opDied})
	}
	return d.IAM.GetRole(ctx, name)
}

// removalResumeInput is the resume of the removal-only deploy: the input has the role and no flag.
func (s *chiSvc) removalResumeInput(t *testing.T) ResumeInput {
	t.Helper()
	in, _ := s.e.resumeInput(t, s.hash)
	in.Input.IAM = s.roleOnlyInput("x1", false, "").IAM
	return in
}

// runRemoval runs the flagged deploy until the process dies; deps may be wrapped to kill it.
func (s *chiSvc) runRemoval(t *testing.T, d Deps) (sess *Session) {
	t.Helper()
	in := s.roleOnlyInput("x1", true, "s3:PutObject is not used since v12")
	in.IAMActor = telemetry.ActorHash("octocat")
	sess, err := Run(t.Context(), d, in)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	defer func() {
		if r := recover(); r != nil {
			if _, ok := r.(chiDied); !ok {
				panic(r)
			}
		}
	}()
	_, _ = sess.Execute()
	t.Fatal("the process did not die")
	return sess
}

func requireAuditInOp(t *testing.T, s *chiSvc, opID string) {
	t.Helper()
	op := s.e.op(t, opID)
	if op.IAMRemovalReason != "s3:PutObject is not used since v12" || op.IAMRemovalActor != telemetry.ActorHash("octocat").String() {
		t.Fatalf("OP carries reason %q actor %q", op.IAMRemovalReason, op.IAMRemovalActor)
	}
}

// The process dies after the OP is RUNNING and before ENSURE_IAM calls IAM: the role still has the permission. The
// reason is already in the OP, so the resume removes it instead of refusing a removal without the flag.
func TestIAMRemoval_ResumeAfterACutBeforeTheStepKeepsTheAuthorization(t *testing.T) {
	s := newRemovalOnlySvc(t)
	d := s.deps()
	d.Clients.IAM = &dyingIAM{IAM: s.w, dieAt: 2, opDied: "GetRole"} // #1 is the plan, #2 the step
	sess := s.runRemoval(t, d)
	st := s.e.state(t)
	opID := st.ActiveOperationID
	requireAuditInOp(t, s, opID)
	if got := s.w.mutatingCalls(); len(got) != 0 {
		t.Fatalf("IAM was changed before the cut: %v", got)
	}
	s.e.die(sess)

	rep, err := Resume(t.Context(), s.deps(), s.removalResumeInput(t))

	if err != nil || rep.Result != "SUCCEEDED" || rep.OperationID != opID {
		t.Fatalf("Resume: %v (%+v)", err, rep)
	}
	want := map[string]string{"base": `{"Statement":[{"Action":["s3:GetObject"],"Effect":"Allow","Resource":"*"}],"Version":"2012-10-17"}`, "trust": "lambda.amazonaws.com"}
	if got := s.w.snapshot().Role; !reflect.DeepEqual(got, want) {
		t.Fatalf("role = %v, want the removal applied", got)
	}
	requireAuditInOp(t, s, opID)
}

// The process dies after the last IAM call, before ENSURE_IAM is confirmed: the removal landed and the resume closes
// the operation. The reason and the actor are still in the OP (the closing process has no flag to write them again).
func TestIAMRemoval_ResumeAfterACutAfterTheStepKeepsTheReasonInTheOperation(t *testing.T) {
	s := newRemovalOnlySvc(t)
	s.w.killAfter("PutPolicy", 1)
	sess := s.runRemoval(t, s.deps())
	s.w.killAfter("", 0)
	opID := s.e.state(t).ActiveOperationID
	s.e.die(sess)

	rep, err := Resume(t.Context(), s.deps(), s.removalResumeInput(t))

	if err != nil || rep.Result != "SUCCEEDED" || rep.OperationID != opID {
		t.Fatalf("Resume: %v (%+v)", err, rep)
	}
	requireAuditInOp(t, s, opID)
}

// A flag with nothing to remove leaves no audit: the reason and the actor are written only when something is removed.
func TestIAMRemoval_AFlagWithNothingToRemoveLeavesNoAudit(t *testing.T) {
	s := newRemovalOnlySvc(t)
	s.w.seedRole([]string{"lambda.amazonaws.com"}, map[string]map[string]any{"base": chiPolicy("s3:GetObject")}) // already trimmed

	rep, err := Deploy(t.Context(), s.deps(), s.roleOnlyInput("x1", true, "nothing left to remove"))

	if err != nil || rep.Result != "SUCCEEDED" {
		t.Fatalf("deploy: %v (%+v)", err, rep)
	}
	if op := s.e.op(t, rep.OperationID); op.IAMRemovalReason != "" || op.IAMRemovalActor != "" {
		t.Fatalf("an audit was written with nothing removed: reason %q actor %q", op.IAMRemovalReason, op.IAMRemovalActor)
	}
}

// The trust policy goes through the same rule at the plan: a service taken out of it is a removal, refused without the
// flag before anything is written, and applied with the flag and a reason.
func TestIAMRemoval_ATrustServiceRemovedNeedsTheFlag(t *testing.T) {
	trimmed := func(t *testing.T) *chiSvc {
		s := newRemovalOnlySvc(t)
		s.w.seedRole([]string{"lambda.amazonaws.com", "edgelambda.amazonaws.com"}, map[string]map[string]any{"base": chiPolicy("s3:GetObject")})
		return s
	}

	s := trimmed(t)
	before, mutW := s.w.snapshot().Role, s.w.mutations()
	rep, err := Deploy(t.Context(), s.deps(), s.roleOnlyInput("x1", false, ""))
	var be *BlockedError
	if !errors.As(err, &be) || !errors.Is(err, planner.ErrIAMRemoval) || rep.Result != "BLOCKED" || rep.Reason != string(model.BlockUnsupportedChange) {
		t.Fatalf("err = %v report %+v, want BLOCKED / UNSUPPORTED_CHANGE wrapping the IAM removal error", err, rep)
	}
	if got := s.w.snapshot().Role; !reflect.DeepEqual(got, before) || s.w.mutations() != mutW {
		t.Fatalf("the role changed: %v -> %v", before, got)
	}

	// A deploy that leaves the trust as it is (and only adds a permission) is not taken for a removal of the trust.
	s = newRemovalOnlySvc(t)
	s.w.seedRole([]string{"lambda.amazonaws.com"}, map[string]map[string]any{"base": chiPolicy("s3:GetObject")})
	s.policies = map[string]map[string]any{"base": chiPolicy("s3:GetObject", "s3:PutObject")}
	if rep, err = Deploy(t.Context(), s.deps(), s.roleOnlyInput("x1", false, "")); err != nil || rep.Result != "SUCCEEDED" {
		t.Fatalf("a deploy that only adds a permission: %v (%+v)", err, rep)
	}

	s = trimmed(t)
	rep, err = Deploy(t.Context(), s.deps(), s.roleOnlyInput("x1", true, "retire the edge trust"))
	if err != nil || rep.Result != "SUCCEEDED" {
		t.Fatalf("flagged deploy: %v (%+v)", err, rep)
	}
	if got := s.w.snapshot().Role["trust"]; got != "lambda.amazonaws.com" {
		t.Fatalf("trust = %q, want only lambda.amazonaws.com", got)
	}
	if op := s.e.op(t, rep.OperationID); op.IAMRemovalReason == "" {
		t.Fatal("a trust removal left no audit in the OP")
	}
}
