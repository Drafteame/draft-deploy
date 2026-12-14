package run

// T1h (DEV-856), chaos annex "8. IAM, HTTP API and triggers", rows CH-08.1 to CH-08.4. Every test
// drives the whole deploy (Run, Execute, Resume, and recover.Rollback) against the fakes of the
// testkit plus the chiWorld of chaos_iam_fakes_test.go (IAM role, HTTP API, event sources).
//
// The process "dies" with a panic raised by the world right after a chosen mutating call landed in
// AWS (nothing after it runs: no block, no restore), and a run that is cut is compared with a
// control: the same service and package deployed by ONE process that never died.

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/lambda"

	"github.com/Drafteame/draft-deploy/internal/config"
	apiv2 "github.com/Drafteame/draft-deploy/internal/httpapi"
	"github.com/Drafteame/draft-deploy/internal/recovery/awsapi"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/observe"
	"github.com/Drafteame/draft-deploy/internal/recovery/planner"
	rec "github.com/Drafteame/draft-deploy/internal/recovery/recover"
	httpapisteps "github.com/Drafteame/draft-deploy/internal/recovery/steps/httpapi"
	"github.com/Drafteame/draft-deploy/internal/recovery/steps/lifecycle"
	"github.com/Drafteame/draft-deploy/internal/recovery/store"
	"github.com/Drafteame/draft-deploy/internal/recovery/testkit/fakes"
)

const chiRepo = "Drafteame/platform-test"

func chiPolicy(actions ...string) map[string]any {
	acts := make([]any, len(actions))
	for i, a := range actions {
		acts[i] = a
	}
	return map[string]any{"Version": "2012-10-17", "Statement": []any{map[string]any{"Effect": "Allow", "Action": acts, "Resource": "*"}}}
}

// chiSvc is a migrated service with one function "a" (new code in the package), a managed role
// that gains two policies, an HTTP API with one route to a:live, and an SQS queue plus a
// schedule rule as triggers: the deploy has an ENSURE_IAM, a RECONCILE_HTTP_API and a
// SYNC_TRIGGERS step, each of them with several calls.
type chiSvc struct {
	e    *env
	w    *chiWorld
	hash string
	// events is the trigger configuration of the package.
	events []any
	// policies are the policies the deploy wants on the role.
	policies map[string]map[string]any
	// memory, when set, changes the memory of the function (a change of published configuration).
	memory int
	// killOnConfig kills the process right after UpdateFunctionConfiguration landed, once true.
	killOnConfig *atomic.Bool
	// killOnObserve kills the process at the next observation of AWS (the final one of a close), once, when set.
	killOnObserve atomic.Bool
	// sw and file are the Secrets Manager secret and the decrypted EJSON file of the service (secrets_sync_test.go); secrets is
	// the preflight of the file against the secret, which the input carries.
	sw      *secretsWorld
	file    map[string]string
	secrets *SecretsDesired
}

type chiOption func(*chiSvc)

// chiPreviousBatch makes the queue already have a mapping (batch size 10, as a previous deploy
// left it) and the package change it to 5.
func chiPreviousBatch(s *chiSvc) {
	s.w.mu.Lock()
	defer s.w.mu.Unlock()
	s.w.next++
	id := "uuid-prev"
	s.w.mapFn[id] = s.e.names["a"]
	s.w.mappings[id] = chiMapping(id, s.e.names["a"], 10)
}

// chiMemory changes the memory of the function: the deploy has an UPDATE_PUBLISHED_CONFIG step.
func chiMemory(s *chiSvc) {
	s.memory = 256
	s.killOnConfig = &atomic.Bool{}
}

// chiRemovesAPermission makes the package ask for less than the role has.
func chiRemovesAPermission(s *chiSvc) {
	s.w.mu.Lock()
	s.w.roles[chiRoleName].Policies["base"] = chiPolicy("s3:GetObject", "s3:PutObject")
	s.w.mu.Unlock()
	s.policies = map[string]map[string]any{"base": chiPolicy("s3:GetObject")}
}

func newChiSvc(t *testing.T, opts ...chiOption) *chiSvc {
	t.Helper()
	e := newEnv(t)
	e.serverlessFn("a", "code-a")
	e.seedService()
	w := newChiWorld()
	w.seedRole([]string{"lambda.amazonaws.com"}, map[string]map[string]any{"base": chiPolicy("s3:GetObject")})
	s := &chiSvc{e: e, w: w,
		events: []any{
			map[string]any{"sqs": map[string]any{"arn": chiQueue, "batchSize": 5}},
			map[string]any{"schedule": map[string]any{"name": "nightly", "rate": "rate(1 day)"}},
		},
		policies: map[string]map[string]any{"base": chiPolicy("s3:GetObject"), "extra1": chiPolicy("sqs:SendMessage"), "extra2": chiPolicy("sns:Publish")},
	}
	for _, o := range opts {
		o(s)
	}
	cfg := baseConfig()
	if s.memory != 0 {
		cfg["memorySize"] = set(s.memory)
	}
	if s.events != nil {
		cfg["events"] = set(s.events)
	}
	s.hash = e.uploadPkg(i64(1), pkgFn{key: "a", code: "code-a2", config: cfg})
	return s
}

// deps is the deploy with the world behind the IAM, HTTP API, event source and permission clients.
func (s *chiSvc) deps() Deps {
	d := s.e.execDeps()
	d.Clients.IAM, d.Clients.API, d.Clients.APIPerms = s.w, s.w, s.w
	d.Clients.Triggers, d.Clients.EventBridge, d.Clients.Permissions, d.Clients.Lifecycle = s.w, s.w, s.w, s.w
	if s.sw != nil {
		d.Clients.Secrets = s.sw
	}
	if s.killOnConfig != nil {
		d.Clients.Lambda = &chiKillingLambda{Lambda: d.Clients.Lambda, armed: s.killOnConfig}
	}
	d.Observe = func(ctx context.Context, aliasName string, targets []observe.Target) (model.Snapshot, error) {
		if s.killOnObserve.CompareAndSwap(true, false) {
			panic(chiDied{op: "Observe"})
		}
		return observe.Observe(ctx, d.Clients.reader(), aliasName, targets)
	}
	return d
}

// chiKillingLambda kills the process right after a change of the published configuration landed.
type chiKillingLambda struct {
	awsapi.Lambda
	armed *atomic.Bool
}

func (l *chiKillingLambda) UpdateFunctionConfiguration(ctx context.Context, in *lambda.UpdateFunctionConfigurationInput, opts ...func(*lambda.Options)) (*lambda.UpdateFunctionConfigurationOutput, error) {
	out, err := l.Lambda.UpdateFunctionConfiguration(ctx, in, opts...)
	if err == nil && l.armed.Load() {
		panic(chiDied{op: "UpdateFunctionConfiguration"})
	}
	return out, err
}

// withService adds what the service config says (the role and the HTTP API) to an input.
func (s *chiSvc) withService(in Input) Input {
	pol := map[string]config.PolicyConfig{}
	for n, d := range s.policies {
		pol[n] = config.PolicyConfig{Document: d}
	}
	in.IAM = &IAMDesired{Service: rService, Stage: rStage, Role: config.ResourceSpec{ManagedBy: config.ManagedBy, Name: "role"},
		Trust: []string{"lambda.amazonaws.com"}, Policies: pol}
	in.Secrets = s.secrets
	in.HTTPAPI = &httpapisteps.ReconcileInput{Revision: rSHA, Desired: apiv2.Desired{
		APIID: chiAPIID, Name: "dev-svc", AccountID: rAccount, Region: rRegion, Stage: "$default", Owned: true,
		Routes: []apiv2.Route{{Key: "GET /users", Method: "GET", Path: "/users", FunctionName: s.e.names["a"],
			FunctionARN: "arn:aws:lambda:" + rRegion + ":" + rAccount + ":function:" + s.e.names["a"] + ":live"}},
		OpenAPI: []byte(`{"openapi":"3.0.1"}`), Hash: "hash-1",
	}}
	return in
}

func (s *chiSvc) input(owner string) Input { return s.withService(s.e.execInput(s.hash, owner)) }

func (s *chiSvc) resumeInput(t *testing.T) ResumeInput {
	t.Helper()
	in, _ := s.e.resumeInput(t, s.hash)
	in.Input = s.withService(in.Input)
	return in
}

// control is the deploy of the same service by one process that never dies.
func chiControl(t *testing.T, opts ...chiOption) (chiSnapshot, []model.StepKind) {
	t.Helper()
	c := newChiSvc(t, opts...)
	rep, err := Deploy(t.Context(), c.deps(), c.input("control"))
	if err != nil || rep.Result != "SUCCEEDED" {
		t.Fatalf("control deploy: %v (%+v)", err, rep)
	}
	if v := c.e.aliasVersion(t, "a"); v != "2" {
		t.Fatalf("control: alias on %q, want 2", v)
	}
	return c.w.snapshot(), stepKinds(c.e.steps(t, rep.OperationID))
}

// runUntilDeath runs the deploy and reports whether the world killed the process.
func (s *chiSvc) runUntilDeath(t *testing.T, owner string) (sess *Session, res *Result, died bool) {
	t.Helper()
	var err error
	sess, err = Run(t.Context(), s.deps(), s.input(owner))
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	defer func() {
		if r := recover(); r != nil {
			if _, ok := r.(chiDied); !ok {
				panic(r)
			}
			died = true
		}
	}()
	res, _ = sess.Execute()
	return sess, res, false
}

// opOf is the operation of the service as STATE names it.
func (s *chiSvc) opOf(t *testing.T) (model.State, model.Op) {
	t.Helper()
	st := s.e.state(t)
	return st, s.e.op(t, st.ActiveOperationID)
}

// requireStopped checks what a dead process leaves: the operation RUNNING under its old lease,
// the service BUSY, every step CONFIRMED but the last one, which is the given kind and is INTENT.
func (s *chiSvc) requireStopped(t *testing.T, kind model.StepKind) []model.Step {
	t.Helper()
	st, op := s.opOf(t)
	if st.Availability != model.AvailabilityBusy || st.LeaseOwner == "" || op.Status != model.OpRunning {
		t.Fatalf("a dead process must leave the service BUSY under its operation: state %+v op %+v", st, op)
	}
	rows := s.e.steps(t, op.SK[len("OP#"):])
	last := rows[len(rows)-1]
	if last.Kind != kind || last.Status != model.StepIntent {
		t.Fatalf("ledger tail = %s %s, want %s left INTENT", last.Kind, last.Status, kind)
	}
	for _, r := range rows[:len(rows)-1] {
		if r.Status != model.StepConfirmed {
			t.Fatalf("step %s (%s) is %s: only the last one may be open", r.SK, r.Kind, r.Status)
		}
	}
	return rows
}

func chiLimited(t *testing.T, got, want chiSnapshot, what string) {
	t.Helper()
	if got.String() != want.String() {
		t.Fatalf("%s:\n got %s\nwant %s", what, got, want)
	}
}

// requireSupersededOnce checks the ledger after a resume: nothing is pending, exactly one step is
// FAILED (the one the cut left INTENT, closed without reading AWS) and the same kind ran again
// and is CONFIRMED after it.
func requireSupersededOnce(t *testing.T, rows []model.Step, kind model.StepKind, seq int64) {
	t.Helper()
	var failed []model.Step
	for _, r := range rows {
		switch r.Status {
		case model.StepIntent, model.StepUnknown:
			t.Fatalf("step %s (%s) is still %s", r.SK, r.Kind, r.Status)
		case model.StepFailed:
			failed = append(failed, r)
		}
	}
	if len(failed) != 1 || failed[0].Kind != kind || stepSeq(failed[0]) != seq {
		t.Fatalf("FAILED steps = %+v, want only step %d (%s)", failed, seq, kind)
	}
	for _, r := range rows {
		if r.Kind == kind && stepSeq(r) > seq && r.Status == model.StepConfirmed {
			return
		}
	}
	t.Fatalf("the %s step cut at %d did not run again CONFIRMED", kind, seq)
}

// chiNoEvents is a service whose functions declare no event source: its plan has no SYNC_TRIGGERS.
func chiNoEvents(s *chiSvc) { s.events = nil }

// chiCut is one CH-08.1 case: kill the process after the nth landed call of op, in the step of the given kind.
type chiCut struct {
	name  string
	kind  model.StepKind
	op    string
	n     int
	check func(t *testing.T, c *chiSvc, s chiSnapshot) // what AWS holds while the process is dead
}

func chiCuts() []chiCut {
	return []chiCut{
		{"IAM in the middle", model.StepEnsureIAM, "PutPolicy", 1, func(t *testing.T, c *chiSvc, s chiSnapshot) {
			if len(s.Role) != 3 { // trust, base and exactly one of the two new policies
				t.Fatalf("role = %v, want one of the two new policies", s.Role)
			}
			if v := c.e.aliasVersion(t, "a"); v != "1" {
				t.Fatalf("IAM is the first step: no function was touched (alias on %s)", v)
			}
		}},
		{"IAM after the last call", model.StepEnsureIAM, "PutPolicy", 2, func(t *testing.T, c *chiSvc, s chiSnapshot) {
			if len(s.Role) != 4 {
				t.Fatalf("role = %v, want both new policies", s.Role)
			}
		}},
		{"HTTP API in the middle", model.StepReconcileHTTPAPI, "ReimportAPI", 1, func(t *testing.T, c *chiSvc, s chiSnapshot) {
			if s.ServesNew || s.Definition == "" {
				t.Fatalf("snapshot = %s, want the definition reimported and the stage on the previous deployment (the route is missing)", s)
			}
			if v := c.e.aliasVersion(t, "a"); v != "2" {
				t.Fatalf("alias on %q, want the new version (a is already served)", v)
			}
		}},
		{"HTTP API after the last call", model.StepReconcileHTTPAPI, "PromoteStage", 1, func(t *testing.T, c *chiSvc, s chiSnapshot) {
			if !s.ServesNew {
				t.Fatalf("snapshot = %s, want the stage on the new deployment", s)
			}
		}},
		{"triggers in the middle", model.StepSyncTriggers, "CreateEventSourceMapping", 1, func(t *testing.T, c *chiSvc, s chiSnapshot) {
			if len(s.Mappings) != 1 || len(s.Rules) != 0 || len(s.Targets) != 0 {
				t.Fatalf("snapshot = %s, want the queue mapping and no schedule rule yet (a trigger is missing)", s)
			}
		}},
		{"triggers after the last call", model.StepSyncTriggers, "AddPermission", 1, func(t *testing.T, c *chiSvc, s chiSnapshot) {
			if len(s.Mappings) != 1 || len(s.Rules) != 1 || len(s.Targets) != 1 || len(s.Statements) != 1 {
				t.Fatalf("snapshot = %s, want every trigger in place", s)
			}
		}},
	}
}

// kill runs the deploy until the world kills the process and checks what it leaves.
func (tc chiCut) kill(t *testing.T, c *chiSvc) (sess *Session, opID string, cutSeq int64) {
	t.Helper()
	c.w.killAfter(tc.op, tc.n)
	sess, _, died := c.runUntilDeath(t, "x1")
	if !died {
		t.Fatalf("the process never died at %s #%d", tc.op, tc.n)
	}
	c.w.killAfter("", 0)
	rows := c.requireStopped(t, tc.kind)
	tc.check(t, c, c.w.snapshot())
	_, op := c.opOf(t)
	return sess, op.SK[len("OP#"):], stepSeq(rows[len(rows)-1])
}

// CH-08.1: the process dies while the IAM role, the HTTP API or the triggers change, in the middle
// of the step (some calls landed, others did not) or after its last call (everything landed and
// only the confirmation is missing). Annex A: the step is left INTENT; those steps can be repeated
// without effects, so on resume they run again; until then a route or a trigger of the new
// function can be missing. R3 does not read AWS to close them: the pending row is closed FAILED
// ("superseded", it runs again) even when AWS already has everything (a verify would have said
// CONFIRMED in the "after the last call" cases), and the end state is the one of the deploy that
// never died. About "a route is missing": the world has no routes (see the fidelity limit in
// chaos_iam_fakes_test.go), so it is only measured through ServesNew. This test is the service with NO event sources (IAM and HTTP API cuts): see the
// next test for a service whose plan also removes stale triggers.
//
// The surviving mutation M13 of the review (validationComplete never true, so a resume that already has its
// validation CONFIRMED and passed would run it again, or skip it wrongly) is not killed here: it is covered
// by resume_restored_test.go (TestResumeAfterAForwardValidationThatPassedStillSucceeds and
// TestResumeAfterAValidationFailedOnARestoredAliasBlocksInsteadOfSucceeding).
func TestChaos_CH08_1_ProcessDiesWhileIAMOrTheHTTPAPIChange(t *testing.T) {
	want, _ := chiControl(t, chiNoEvents)
	for _, tc := range chiCuts() {
		if tc.kind == model.StepSyncTriggers {
			continue // a service without events has no SYNC_TRIGGERS
		}
		t.Run(tc.name, func(t *testing.T) {
			c := newChiSvc(t, chiNoEvents)
			sess, opID, cutSeq := tc.kill(t, c)
			c.e.die(sess)

			rep, err := Resume(t.Context(), c.deps(), c.resumeInput(t))
			if err != nil || rep.Result != "SUCCEEDED" || rep.ExitCode != ExitOK || rep.OperationID != opID || rep.ClosedGeneration != 2 {
				t.Fatalf("Resume: %v (%+v)", err, rep)
			}
			chiLimited(t, c.w.snapshot(), want, "after the resume, AWS must be what the deploy that never died left")
			rows := c.e.steps(t, opID)
			requireSupersededOnce(t, rows, tc.kind, cutSeq)
			if v := c.e.aliasVersion(t, "a"); v != "2" {
				t.Fatalf("alias on %q after the resume, want 2", v)
			}
			if st := c.e.state(t); st.Availability != model.AvailabilityAvailable || st.Generation != 2 || st.ActiveOperationID != "" || st.LeaseOwner != "" {
				t.Fatalf("state after the resume = %+v", st)
			}
			if tc.kind != model.StepReconcileHTTPAPI {
				return
			}
			// A re-run must not take the half-promoted deployment as "the previous one": both rows
			// of the step keep the deployment the stage served before the deploy, so a rollback can go back to it.
			for _, r := range rows {
				if r.Kind == model.StepReconcileHTTPAPI && !strings.Contains(r.Desired, `"previousDeployment":"`+chiPrevious+`"`) {
					t.Fatalf("step %d records %s: the previous deployment must stay %s", stepSeq(r), r.Desired, chiPrevious)
				}
			}
		})
	}
}

// CH-08.1 for a service that declares event sources (the usual one): its plan ends with the
// removal of stale triggers, which X8 does only behind a ledger where every step is CONFIRMED.
// R3 closes the step the cut left INTENT as FAILED (superseded) and that makes the ledger not
// clean, so resume does NOT run the step again: it blocks CHECK_FAILED (exit 2) before it sends a
// single call.
//
// DIVERGES from Annex A CH-08.1: the Annex says "these steps can be repeated without effects, so on
// resume they run again" (level "one click", way out "re-run"). For every plan with SYNC_TRIGGERS
// (any function with events) or with deletes, resume refuses (LedgerNotCleanError) and the way
// out is `rollback` or `adopt`, not a re-run. The cases are pinned as the code behaves today.
func TestChaos_CH08_1_b_ResumeOfAPlanThatRemovesStaleTriggersAfterACutIsBlocked(t *testing.T) {
	for _, tc := range chiCuts() {
		t.Run(tc.name, func(t *testing.T) {
			c := newChiSvc(t)
			sess, opID, cutSeq := tc.kill(t, c)
			c.e.die(sess)
			awsBefore, lambdaBefore, snapBefore := c.w.mutations(), c.e.mutations(), c.w.snapshot()

			rep, err := Resume(t.Context(), c.deps(), c.resumeInput(t))

			var nc *LedgerNotCleanError
			if !errors.As(err, &nc) || nc.Step != cutSeq {
				t.Fatalf("Resume: %v, want the ledger refused at the step the cut left (%d)", err, cutSeq)
			}
			if rep.Result != "BLOCKED" || rep.Reason != string(model.BlockCheckFailed) || rep.ExitCode != ExitBlocked || rep.OperationID != opID {
				t.Fatalf("report = %+v", rep)
			}
			if c.w.mutations() != awsBefore || c.e.mutations() != lambdaBefore {
				t.Fatalf("the refused resume sent calls to AWS (world %d -> %d, Lambda %d -> %d)", awsBefore, c.w.mutations(), lambdaBefore, c.e.mutations())
			}
			chiLimited(t, c.w.snapshot(), snapBefore, "a refused resume must leave AWS as the cut left it")
			rows := c.e.steps(t, opID)
			var failed []model.Step
			for _, r := range rows {
				if r.Status == model.StepIntent || r.Status == model.StepUnknown {
					t.Fatalf("step %d (%s) is still %s", stepSeq(r), r.Kind, r.Status)
				}
				if r.Status == model.StepFailed {
					failed = append(failed, r)
				}
			}
			if len(failed) != 1 || stepSeq(failed[0]) != cutSeq || failed[0].Kind != tc.kind {
				t.Fatalf("FAILED rows = %+v, want only the cut step %d (%s)", failed, cutSeq, tc.kind)
			}
			if st, op := c.opOf(t); st.Availability != model.AvailabilityBlocked || op.Status != model.OpBlocked || op.BlockReason != model.BlockCheckFailed {
				t.Fatalf("state %+v op %+v, want the service BLOCKED (CHECK_FAILED)", st, op)
			}
		})
	}
}

// deploy is execute() over the world.
func (s *chiSvc) deploy(t *testing.T, owner string) (*Session, *Result, error) {
	t.Helper()
	sess, err := Run(t.Context(), s.deps(), s.input(owner))
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	t.Cleanup(func() { sess.Finish(nil) })
	res, err := sess.Execute()
	return sess, res, err
}

// CH-08.1, the same steps failing instead of being cut: AWS refuses a call in the middle of the
// step (the role lacks a permission). The refusal is final (not retried) and part of the step has
// landed, so the step is FAILED WITHOUT a verify that says "not applied": the operation must not
// close FAILED or ROLLED_BACK as if nothing changed. It BLOCKS for a person (exit 2) and the aliases
// the run had moved are already back on the previous version. The way out is the permission back
// and a resume, or `rollback`.
func TestChaos_CH08_1_c_AMultiCallStepThatFailsBlocksWithTheAliasesBack(t *testing.T) {
	for _, tc := range []struct {
		name   string
		kind   model.StepKind
		op     string
		after  int
		events bool
		moved  bool                   // an alias had moved when the step failed
		landed func(chiSnapshot) bool // part of the step is in AWS
	}{
		{"IAM", model.StepEnsureIAM, "PutPolicy", 1, false, false, func(s chiSnapshot) bool { return len(s.Role) == 3 }},
		{"HTTP API", model.StepReconcileHTTPAPI, "PromoteStage", 0, false, true, func(s chiSnapshot) bool { return !s.ServesNew && s.Definition != "" && len(s.Permissions) == 1 }},
		{"triggers", model.StepSyncTriggers, "PutTargets", 0, true, true, func(s chiSnapshot) bool { return len(s.Mappings) == 1 && len(s.Rules) == 1 && len(s.Targets) == 0 }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var opts []chiOption
			if !tc.events {
				opts = append(opts, chiNoEvents)
			}
			c := newChiSvc(t, opts...)
			before := c.e.state(t)
			c.w.refuse(tc.op, tc.after, chiDenied(tc.op))
			sess, res, err := c.deploy(t, "x1")

			var be *BlockedError
			if !errors.As(err, &be) || errors.As(err, new(*OperationFailedError)) || errors.As(err, new(*RolledBackError)) {
				t.Fatalf("err = %v, want the operation BLOCKED (not FAILED, not ROLLED_BACK)", err)
			}
			rep := reportOfError(err, res, "")
			if rep.Result != "BLOCKED" || rep.Reason != string(model.BlockAWSError) || rep.ExitCode != ExitBlocked || res.Status != model.OpBlocked {
				t.Fatalf("report = %+v result = %+v", rep, res)
			}
			if got := c.w.refusals(tc.op); got != 1 {
				t.Fatalf("%s was refused %d times, want once (a permission is not retried)", tc.op, got)
			}
			var failed []model.Step
			for _, r := range c.e.steps(t, res.OpID) {
				if r.Status == model.StepFailed {
					failed = append(failed, r)
				}
				if r.Status == model.StepIntent || r.Status == model.StepUnknown {
					t.Fatalf("step %d (%s) is %s: AccessDenied is a definite answer", stepSeq(r), r.Kind, r.Status)
				}
			}
			if len(failed) != 1 || failed[0].Kind != tc.kind || res.BlockStep != stepSeq(failed[0]) {
				t.Fatalf("FAILED steps = %+v (blocked at %d), want only %s", failed, res.BlockStep, tc.kind)
			}
			if !tc.landed(c.w.snapshot()) {
				t.Fatalf("snapshot = %s: the step was meant to be partly applied", c.w.snapshot())
			}
			// The traffic is on the previous version (a restored alias, or never moved).
			if v := c.e.aliasVersion(t, "a"); v != "1" {
				t.Fatalf("alias on %q, want the previous version 1", v)
			}
			if st := c.e.state(t); st.Availability != model.AvailabilityBlocked || st.ActiveOperationID != res.OpID || st.Generation != before.Generation || st.BaselineRef != before.BaselineRef {
				t.Fatalf("state = %+v, want BLOCKED under the operation with generation and baseline unchanged", st)
			}
			c.e.die(sess)

			if tc.events {
				// DIVERGES from Annex A CH-08.1 (see the test of the plans that remove stale triggers): the
				// resume is refused for a plan with SYNC_TRIGGERS, whatever the permission. `rollback` is the way out.
				if _, err := Resume(t.Context(), c.deps(), c.resumeInput(t)); !errors.Is(err, lifecycle.ErrLedgerNotClean) {
					t.Fatalf("Resume: %v, want the ledger refused", err)
				}
				c.e.clk.Advance(store.LeaseDuration + time.Minute)
				rb, err := c.rollbackRun(t, 4823) // the refused resume was run 4822
				if err != nil || rb.Status != model.OpRolledBack {
					t.Fatalf("rollback: %v (%+v)", err, rb)
				}
				if v := c.e.aliasVersion(t, "a"); v != "1" || c.w.servedDeployment() != chiPrevious {
					t.Fatalf("after the rollback alias %s and stage %s, want the previous version and %s", v, c.w.servedDeployment(), chiPrevious)
				}
				return
			}
			// The permission is back and a person resumes.
			want, _ := chiControl(t, chiNoEvents)
			c.w.allow(tc.op)
			if tc.moved {
				// DIVERGES from Annex A CH-08.1 ("they run again on resume", level "one click"): the run restored the
				// alias and validated it (UPDATE_ALIAS back to the previous version, VALIDATE_SERVICE CONFIRMED), so the
				// ledger holds a VALIDATE_SERVICE although the rollout never finished. Resume must not read that as "the
				// rollout is done" (it would skip the FAILED step and close SUCCEEDED with the alias on the OLD version):
				// it BLOCKS (MANUAL_INTERVENTION, exit 2) and the way out is `rollback` or `adopt`.
				requireResumeRefusedAfterRestore(t, c, res.OpID)
				return
			}
			rrep, err := Resume(t.Context(), c.deps(), c.resumeInput(t))
			if err != nil || rrep.Result != "SUCCEEDED" || rrep.ClosedGeneration != 2 {
				t.Fatalf("Resume with the permission back: %v (%+v)", err, rrep)
			}
			chiLimited(t, c.w.snapshot(), want, "after the resume")
			if v := c.e.aliasVersion(t, "a"); v != "2" {
				t.Fatalf("alias on %q after the resume, want 2", v)
			}
		})
	}
}

// requireResumeRefusedAfterRestore runs `resume` on a ledger whose forward run restored the aliases (a
// VALIDATE_SERVICE CONFIRMED written by the restore, the alias on the previous version) and requires it to BLOCK
// MANUAL_INTERVENTION, exit 2, with nothing written and nothing changed in AWS, and `rollback` to still be a way out.
func requireResumeRefusedAfterRestore(t *testing.T, c *chiSvc, opID string) {
	t.Helper()
	// The one row a resume writes before it can refuse anything is the TAKEOVER of the dead process's lease.
	nonTakeover := func() (n int) {
		for _, r := range c.e.steps(t, opID) {
			if r.Kind != model.StepTakeover {
				n++
			}
		}
		return n
	}
	rowsBefore, mutBefore, snap := nonTakeover(), c.w.mutations(), c.w.snapshot()
	stBefore := c.e.state(t)
	rrep, err := Resume(t.Context(), c.deps(), c.resumeInput(t))
	var be *BlockedError
	if !errors.As(err, &be) || be.Reason != model.BlockManualIntervention {
		t.Fatalf("Resume: %v (%+v), want BLOCKED MANUAL_INTERVENTION", err, rrep)
	}
	if rrep.Result != "BLOCKED" || rrep.Reason != string(model.BlockManualIntervention) || rrep.ExitCode != ExitBlocked || rrep.ClosedGeneration != 0 {
		t.Fatalf("report = %+v", rrep)
	}
	for _, want := range []string{"restored alias", "rollback", "adopt"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("error %q does not say %q", err, want)
		}
	}
	if v := c.e.aliasVersion(t, "a"); v != "1" {
		t.Fatalf("alias on %q, want the previous version 1: nothing may have been deployed or moved", v)
	}
	if got := c.w.mutations() - mutBefore; got != 0 || !reflect.DeepEqual(c.w.snapshot(), snap) {
		t.Fatalf("the refused resume changed the world (%d changes)", got)
	}
	if n := nonTakeover(); n != rowsBefore {
		t.Fatalf("the refused resume wrote %d step row(s)", n-rowsBefore)
	}
	if st := c.e.state(t); st.Availability != model.AvailabilityBlocked || st.ActiveOperationID != opID || st.Generation != stBefore.Generation || st.BaselineRef != stBefore.BaselineRef {
		t.Fatalf("state = %+v, want BLOCKED under the operation, generation %d and baseline unchanged", st, stBefore.Generation)
	}
	c.e.clk.Advance(store.LeaseDuration + time.Minute)
	rb, err := c.rollbackRun(t, 4823) // the refused resume was run 4822
	if err != nil || rb.Status != model.OpRolledBack {
		t.Fatalf("rollback after the refused resume: %v (%+v)", err, rb)
	}
	if v := c.e.aliasVersion(t, "a"); v != "1" || c.w.servedDeployment() != chiPrevious {
		t.Fatalf("after the rollback alias %s and stage %s, want the previous version and %s", v, c.w.servedDeployment(), chiPrevious)
	}
}

// chiAtValidation is a deploy that has applied IAM, moved the alias, promoted the stage and synced
// the triggers, and then stops at its service validation: either the new version fails its
// healthcheck ("fail": the run itself restores the alias, and blocks because the stage and the
// triggers are not undone by it) or the process dies ("die": the alias stays on the new version).
// Either way the service is left for `rollback`.
func chiAtValidation(t *testing.T, mode string, opts ...chiOption) (*chiSvc, string) {
	t.Helper()
	c := newChiSvc(t, opts...)
	c.e.lam.SetInvokeHandler(c.e.names["a"], "2", func(string, []byte) (fakes.InvokeResult, error) {
		if !c.w.has("PromoteStage") { // PREFLIGHT and VALIDATE_STAGE, before the stage moved
			return fakes.InvokeResult{}, nil
		}
		if mode == "die" {
			panic(chiDied{op: "Invoke"})
		}
		return fakes.InvokeResult{FunctionError: "Unhandled", Payload: []byte(`{"errorMessage":"boom"}`)}, nil
	})
	sess, res, died := c.runUntilDeath(t, "x1")
	if (mode == "die") != died {
		t.Fatalf("setup: died = %v in mode %s", died, mode)
	}
	if mode == "fail" {
		if res == nil || res.Status != model.OpBlocked {
			t.Fatalf("setup: result = %+v, want BLOCKED", res)
		}
		sess.Finish(nil)
	} else {
		c.e.die(sess)
	}
	c.e.clk.Advance(store.LeaseDuration + time.Minute)
	st, op := c.opOf(t)
	_ = st
	return c, op.SK[len("OP#"):]
}

// rollback runs `rollback` as a new process (run 4822) once GitHub says the run of the deploy ended.
func (s *chiSvc) rollback(t *testing.T) (rec.RollbackResult, error) { return s.rollbackRun(t, 4822) }

// rollbackRun is rollback as the process of the given workflow run (a rollback that was cut is
// finished by another run). GitHub says every earlier run ended.
func (s *chiSvc) rollbackRun(t *testing.T, run int64) (rec.RollbackResult, error) {
	t.Helper()
	gh := fakes.NewGitHub()
	for r := int64(4821); r < run; r++ {
		gh.SetRun(chiRepo, r, 1, awsapi.RunCompleted)
	}
	owner, err := store.NewOwner(run, 1, "rb")
	if err != nil {
		t.Fatal(err)
	}
	d := s.e.execDeps()
	return rec.Rollback(t.Context(), rec.RollbackDeps{
		Store: s.e.store, Baseline: s.e.bl, GitHub: gh, Clock: s.e.clk,
		Clients: rec.RollbackClients{Lambda: d.Clients.Lambda, Invoker: s.e.lam, Metrics: stubMetrics{}, Aliases: stubAliases{}, Lifecycle: s.w, API: s.w, APIPerms: s.w},
		Sleep:   func(ctx context.Context, _ time.Duration) error { <-ctx.Done(); return ctx.Err() },
		// The previous run is over and its lease expired: nothing to wait for.
		TakeoverSleep: func(context.Context, time.Duration) error { return nil }, PollEvery: time.Second, WaitMax: 3 * time.Second,
	}, rec.RollbackInput{Service: rService, Stage: rStage, Account: rAccount, Region: rRegion, Repo: chiRepo, Owner: owner})
}

// total is how many calls of the given operations the world has seen.
func (w *chiWorld) total(ops ...string) int {
	n := 0
	for _, op := range ops {
		n += w.count(op)
	}
	return n
}

var chiIAMCalls = []string{"GetRole", "CreateRole", "UpdateTrust", "PutPolicy"}

// requireWarning fails unless a warning of the rollback contains want.
func requireWarning(t *testing.T, res rec.RollbackResult, want string) {
	t.Helper()
	for _, w := range res.Warnings {
		if strings.Contains(w, want) {
			return
		}
	}
	t.Fatalf("warnings = %q, want one with %q", res.Warnings, want)
}

// CH-08.1, the pending SYNC_TRIGGERS: the process dies in the middle of the sync and a person runs
// `rollback` before `resume`. The sync may have ADDED an event source that the previous code would
// receive and the ledger does not say which one, so rollback refuses BEFORE it takes the lease:
// it writes nothing (no row, no STATE change, no lease), the operation stays in the forward
// direction (resume and adopt remain available) and AWS is not read or changed.
func TestChaos_CH08_1_d_RollbackRefusesAPendingSyncTriggersBeforeTheLease(t *testing.T) {
	c := newChiSvc(t)
	cut := chiCuts()[4] // triggers in the middle
	sess, opID, cutSeq := cut.kill(t, c)
	c.e.die(sess)
	stBefore, opBefore, rowsBefore, dbRows := c.e.state(t), c.e.op(t, opID), c.e.steps(t, opID), c.e.ddb.Len()
	worldCalls, lambdaMut := c.w.total("ListEventSourceMappings", "GetPolicy", "DescribeRule"), c.e.mutations()
	snap := c.w.snapshot()

	res, err := c.rollback(t)

	if !errors.Is(err, rec.ErrRollbackPending) || !strings.Contains(err.Error(), "may have added an event source") || !strings.Contains(err.Error(), "`draft-deploy resume` completes the deploy forward") || res.Status != "" {
		t.Fatalf("rollback: %v (%+v), want it refused because of the pending SYNC_TRIGGERS", err, res)
	}
	if after := c.e.state(t); !reflect.DeepEqual(after, stBefore) {
		t.Fatalf("STATE changed: %+v -> %+v (the lease was taken)", stBefore, after)
	}
	if after := c.e.op(t, opID); !reflect.DeepEqual(after, opBefore) || after.Direction != model.DirectionForward {
		t.Fatalf("OP changed: %+v -> %+v, it must stay FORWARD", opBefore, after)
	}
	if after := c.e.steps(t, opID); !reflect.DeepEqual(after, rowsBefore) || after[len(after)-1].Status != model.StepIntent || stepSeq(after[len(after)-1]) != cutSeq {
		t.Fatalf("the ledger changed: %+v", after)
	}
	if n := c.e.ddb.Len(); n != dbRows {
		t.Fatalf("the table holds %d rows, want %d: a refusal must not write", n, dbRows)
	}
	chiLimited(t, c.w.snapshot(), snap, "a refused rollback must not touch the triggers")
	if c.w.total("ListEventSourceMappings", "GetPolicy", "DescribeRule") != worldCalls || c.e.mutations() != lambdaMut {
		t.Fatal("a refused rollback read or changed AWS")
	}
}

// CH-08.2: rollback of a deploy that changed IAM permissions. A deploy only adds permissions (a
// removal is refused before it starts, next test), so the previous code still has everything it
// used: rollback does not touch the role (it has no IAM client at all), the traffic goes back by
// itself, the added permissions stay (a later deploy removes them) and the report says so. The
// operation is ROLLED_BACK and the service free, whether the run itself restored the alias (the
// new version failed its validation) or the process died with the alias on the new version.
func TestChaos_CH08_2_RollbackOfADeployThatAddedPermissionsLeavesTheRoleAlone(t *testing.T) {
	for _, mode := range []string{"fail", "die"} {
		t.Run(mode, func(t *testing.T) {
			c, opID := chiAtValidation(t, mode)
			role := c.w.snapshot().Role
			if len(role) != 4 {
				t.Fatalf("setup: the deploy must have added both policies: %v", role)
			}
			iamBefore, mutBefore := c.w.total(chiIAMCalls...), c.w.mutations()
			ensure := 0
			for _, r := range c.e.steps(t, opID) {
				if r.Kind == model.StepEnsureIAM {
					ensure++
				}
			}

			res, err := c.rollback(t)

			if err != nil || res.Status != model.OpRolledBack || res.ClosedGeneration != 2 || res.OpID != opID {
				t.Fatalf("rollback: %v (%+v)", err, res)
			}
			if v := c.e.aliasVersion(t, "a"); v != "1" {
				t.Fatalf("alias on %q, want the previous version 1: the traffic must come back", v)
			}
			if got := c.w.snapshot().Role; !reflect.DeepEqual(got, role) {
				t.Fatalf("the role changed: %v -> %v", role, got)
			}
			if _, ok := role["base"]; !ok {
				t.Fatal("the old permissions are gone")
			}
			if c.w.total(chiIAMCalls...) != iamBefore {
				t.Fatalf("rollback called IAM %d time(s)", c.w.total(chiIAMCalls...)-iamBefore)
			}
			// Rollback restored the stage (its own step), and nothing else of the world.
			if got := c.w.mutations() - mutBefore; got != 1 || c.w.servedDeployment() != chiPrevious {
				t.Fatalf("rollback made %d change(s) in the world and the stage serves %s, want only the stage back on %s", got, c.w.servedDeployment(), chiPrevious)
			}
			n := 0
			for _, r := range c.e.steps(t, opID) {
				if r.Kind == model.StepEnsureIAM {
					n++
				}
			}
			if n != ensure {
				t.Fatalf("rollback wrote %d ENSURE_IAM step(s)", n-ensure)
			}
			requireWarning(t, res, "IAM permissions the deploy added stay")
			if st := c.e.state(t); st.Availability != model.AvailabilityAvailable || st.ActiveOperationID != "" || st.LeaseOwner != "" || st.Generation != 2 {
				t.Fatalf("state = %+v, want the service free at generation 2", st)
			}
		})
	}
}

// CH-08.2, the other half of the row: "if a deploy removes a permission it is rejected before it
// starts". The package asks for less than the role has; the plan refuses it, UNSUPPORTED_CHANGE,
// before any call that changes AWS: the role, the Lambda functions, the HTTP API and the
// triggers are as they were, and no step was written.
func TestChaos_CH08_2_b_ADeployThatRemovesAPermissionIsRejectedBeforeItStarts(t *testing.T) {
	c := newChiSvc(t, chiRemovesAPermission)
	role := c.w.snapshot().Role
	mutBefore, lambdaBefore, before := c.w.mutations(), c.e.mutations(), c.e.state(t)

	rep, err := Deploy(t.Context(), c.deps(), c.input("x1"))

	var be *BlockedError
	if !errors.As(err, &be) || rep.Result != "BLOCKED" || rep.Reason != string(model.BlockUnsupportedChange) || rep.ExitCode != ExitBlocked {
		t.Fatalf("deploy: %v, report %+v, want it refused as UNSUPPORTED_CHANGE", err, rep)
	}
	if !errors.Is(err, planner.ErrIAMRemoval) && !errors.Is(err, planner.ErrIAMReasonRequired) && !errors.Is(err, planner.ErrIAMRemovalOnly) {
		t.Fatalf("err = %v, want the IAM rule", err)
	}
	if c.w.mutations() != mutBefore || c.e.mutations() != lambdaBefore {
		t.Fatalf("something was changed in AWS (world %d -> %d, Lambda %d -> %d)", mutBefore, c.w.mutations(), lambdaBefore, c.e.mutations())
	}
	if got := c.w.snapshot().Role; !reflect.DeepEqual(got, role) {
		t.Fatalf("the role changed: %v -> %v", role, got)
	}
	if v := c.e.aliasVersion(t, "a"); v != "1" {
		t.Fatalf("alias on %q, want 1", v)
	}
	if rows := c.e.steps(t, rep.OperationID); len(rows) != 0 {
		t.Fatalf("the ledger has %d step(s): the refusal must come before any step", len(rows))
	}
	if st := c.e.state(t); st.Generation != before.Generation || st.BaselineRef != before.BaselineRef {
		t.Fatalf("generation or baseline changed: %+v", st)
	}
}

// CH-08.2, the pending ENSURE_IAM and UPDATE_PUBLISHED_CONFIG: the process dies in the middle of
// them (the change landed, the confirmation did not) and a person rolls back. Neither moves
// traffic and rollback reverts neither, so it closes them FAILED WITHOUT reading AWS: the row says
// "superseded by rollback; effect not verified" (a verify would have said CONFIRMED, the change is
// there) and the report warns what stays. The operation closes ROLLED_BACK with the permissions
// (or the configuration of $LATEST) that had landed left as they are.
func TestChaos_CH08_2_c_RollbackClosesAPendingEnsureIAMOrConfigWithoutReadingAWS(t *testing.T) {
	for _, tc := range []struct {
		name string
		kind model.StepKind
		opts []chiOption
		kill func(t *testing.T, c *chiSvc) (*Session, string, int64)
		note string
	}{
		{"ENSURE_IAM", model.StepEnsureIAM, nil, func(t *testing.T, c *chiSvc) (*Session, string, int64) { return chiCuts()[1].kill(t, c) }, "IAM permissions it may have added stay"},
		{"UPDATE_PUBLISHED_CONFIG", model.StepUpdatePublishedConfig, []chiOption{chiMemory}, func(t *testing.T, c *chiSvc) (*Session, string, int64) {
			c.killOnConfig.Store(true)
			sess, _, died := c.runUntilDeath(t, "x1")
			if !died {
				t.Fatal("the process never died at UpdateFunctionConfiguration")
			}
			c.killOnConfig.Store(false)
			rows := c.requireStopped(t, model.StepUpdatePublishedConfig)
			_, op := c.opOf(t)
			return sess, op.SK[len("OP#"):], stepSeq(rows[len(rows)-1])
		}, "$LATEST may have the configuration it applied"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newChiSvc(t, tc.opts...)
			sess, opID, seq := tc.kill(t, c)
			c.e.die(sess)
			role, snap := c.w.snapshot().Role, c.w.snapshot()
			iamBefore, mutBefore := c.w.total(chiIAMCalls...), c.w.mutations()
			var latest string
			if tc.kind == model.StepUpdatePublishedConfig {
				out, err := c.e.lam.GetFunction(t.Context(), &lambda.GetFunctionInput{FunctionName: aws.String(c.e.names["a"])})
				if err != nil || aws.ToInt32(out.Configuration.MemorySize) != 256 {
					t.Fatalf("setup: $LATEST must have the new memory: %v", err)
				}
				latest = aws.ToString(out.Configuration.RevisionId)
			}

			res, err := c.rollback(t)

			if err != nil || res.Status != model.OpRolledBack || res.ClosedGeneration != 2 {
				t.Fatalf("rollback: %v (%+v)", err, res)
			}
			var row model.Step
			for _, r := range c.e.steps(t, opID) {
				if stepSeq(r) == seq {
					row = r
				}
			}
			if row.Kind != tc.kind || row.Status != model.StepFailed || row.Result != "superseded by rollback; effect not verified" {
				t.Fatalf("step %d = %s %s %q, want FAILED and marked superseded", seq, row.Kind, row.Status, row.Result)
			}
			requireWarning(t, res, "closed FAILED without reading AWS")
			requireWarning(t, res, tc.note)
			if v := c.e.aliasVersion(t, "a"); v != "1" {
				t.Fatalf("alias on %q, want 1", v)
			}
			if tc.kind == model.StepEnsureIAM {
				if c.w.total(chiIAMCalls...) != iamBefore || !reflect.DeepEqual(c.w.snapshot().Role, role) {
					t.Fatal("rollback read or changed the role (it has no IAM client)")
				}
			}
			if c.w.mutations() != mutBefore {
				t.Fatalf("rollback changed the world: %d -> %d", mutBefore, c.w.mutations())
			}
			chiLimited(t, c.w.snapshot(), snap, "the world after the rollback")
			if tc.kind == model.StepUpdatePublishedConfig {
				// The configuration that landed is not reverted, and not looked for either.
				out, err := c.e.lam.GetFunction(t.Context(), &lambda.GetFunctionInput{FunctionName: aws.String(c.e.names["a"])})
				if err != nil || aws.ToInt32(out.Configuration.MemorySize) != 256 || aws.ToString(out.Configuration.RevisionId) != latest {
					t.Fatalf("$LATEST changed during the rollback: %v %+v", err, out.Configuration)
				}
			}
		})
	}
}

// CH-08.3: rollback after the HTTP API stage was promoted. The stage goes back to the deployment
// that served before, which RECONCILE_HTTP_API wrote down in its own row, with one call; the alias
// goes back; the result is ROLLED_BACK with the traffic on the previous version.
func TestChaos_CH08_3_RollbackAfterThePromotedStageGoesBackToThePreviousDeployment(t *testing.T) {
	for _, mode := range []string{"fail", "die"} {
		t.Run(mode, func(t *testing.T) {
			c, opID := chiAtValidation(t, mode)
			if !c.w.snapshot().ServesNew {
				t.Fatal("setup: the stage must serve the new deployment")
			}
			promotes := c.w.count("PromoteStage")

			res, err := c.rollback(t)

			if err != nil || res.Status != model.OpRolledBack || res.ClosedGeneration != 2 {
				t.Fatalf("rollback: %v (%+v)", err, res)
			}
			if got := c.w.servedDeployment(); got != chiPrevious {
				t.Fatalf("the stage serves %s, want the previous deployment %s", got, chiPrevious)
			}
			if got := c.w.count("PromoteStage") - promotes; got != 1 {
				t.Fatalf("rollback promoted %d time(s), want exactly one call", got)
			}
			if v := c.e.aliasVersion(t, "a"); v != "1" {
				t.Fatalf("alias on %q, want 1", v)
			}
			var restore *model.Step
			for _, r := range c.e.steps(t, opID) {
				if r.Kind == model.StepReconcileHTTPAPI && strings.Contains(r.Desired, `"action":"restore"`) {
					restore = &r
				}
			}
			if restore == nil || restore.Status != model.StepConfirmed || !strings.Contains(restore.Desired, `"deployment":"`+chiPrevious+`"`) {
				t.Fatalf("restore row = %+v, want a CONFIRMED restore to %s", restore, chiPrevious)
			}
			if st := c.e.state(t); st.Availability != model.AvailabilityAvailable || st.ActiveOperationID != "" || st.Generation != 2 {
				t.Fatalf("state = %+v", st)
			}
		})
	}
}

// CH-08.3, the rollback itself is cut right after the stage went back: another run finishes it
// and the stage is not promoted a second time (RestoreStage reads the stage first and makes no
// call when it already serves the recorded deployment).
func TestChaos_CH08_3_b_ARollbackCutAfterTheStageWentBackIsFinishedWithoutPromotingAgain(t *testing.T) {
	c, opID := chiAtValidation(t, "die")
	c.w.killAfter("PromoteStage", 1) // the deploy's promotion is already behind: this is the rollback's
	func() {
		defer func() {
			r := recover()
			if _, ok := r.(chiDied); !ok {
				t.Fatalf("the rollback did not die: %v", r)
			}
		}()
		_, _ = c.rollback(t)
	}()
	c.w.killAfter("", 0)
	if got := c.w.servedDeployment(); got != chiPrevious {
		t.Fatalf("setup: the stage serves %s, want it already back on %s", got, chiPrevious)
	}
	promotes := c.w.count("PromoteStage")
	c.e.clk.Advance(store.LeaseDuration + time.Minute)

	res, err := c.rollbackRun(t, 4823)

	if err != nil || res.Status != model.OpRolledBack || !res.Resumed || res.ClosedGeneration != 2 {
		t.Fatalf("second rollback: %v (%+v)", err, res)
	}
	if got := c.w.count("PromoteStage"); got != promotes {
		t.Fatalf("the stage was promoted %d more time(s) by the second rollback", got-promotes)
	}
	if v := c.e.aliasVersion(t, "a"); v != "1" || c.w.servedDeployment() != chiPrevious {
		t.Fatalf("alias %s stage %s, want the previous version and deployment", v, c.w.servedDeployment())
	}
	for _, r := range c.e.steps(t, opID) {
		if r.Status == model.StepIntent || r.Status == model.StepUnknown {
			t.Fatalf("step %d (%s) is still %s", stepSeq(r), r.Kind, r.Status)
		}
	}
}

// CH-08.4: rollback of a change of the batch size of a trigger. The deploy changed an existing
// SQS mapping from batch 10 to 5. Rollback does not undo it: the mapping keeps the new batch,
// pointing at the alias, which does go back, so the previous version receives events with the new
// batch. Rollback makes no call to the triggers and says so in its report ("a person decides").
// Way out, as the Annex says: a new deploy with the previous value, here a NEW package prepared
// against the generation the rollback closed.
func TestChaos_CH08_4_RollbackOfATriggerChangeLeavesTheNewConfigurationOnTheAlias(t *testing.T) {
	for _, mode := range []string{"fail", "die"} {
		t.Run(mode, func(t *testing.T) {
			c, opID := chiAtValidation(t, mode, chiPreviousBatch)
			if got := c.w.snapshot().Mappings; !reflect.DeepEqual(got, []string{chiQueue + "/5"}) {
				t.Fatalf("setup: the deploy must have changed the batch to 5: %v", got)
			}
			updates, trig := c.w.count("UpdateEventSourceMapping"), c.w.total("CreateEventSourceMapping", "UpdateEventSourceMapping", "DeleteEventSourceMapping", "PutRule", "PutTargets", "DeleteRule", "RemoveTargets", "AddPermission", "RemovePermission")
			syncs := 0
			for _, r := range c.e.steps(t, opID) {
				if r.Kind == model.StepSyncTriggers {
					syncs++
				}
			}

			res, err := c.rollback(t)

			if err != nil || res.Status != model.OpRolledBack || res.ClosedGeneration != 2 {
				t.Fatalf("rollback: %v (%+v)", err, res)
			}
			requireWarning(t, res, "new sources, filters and batch sizes are not undone (CH-08.4)")
			if got := c.w.snapshot().Mappings; !reflect.DeepEqual(got, []string{chiQueue + "/5"}) {
				t.Fatalf("mappings = %v: the new batch must stay", got)
			}
			if got := c.w.total("CreateEventSourceMapping", "UpdateEventSourceMapping", "DeleteEventSourceMapping", "PutRule", "PutTargets", "DeleteRule", "RemoveTargets", "AddPermission", "RemovePermission"); got != trig || c.w.count("UpdateEventSourceMapping") != updates {
				t.Fatalf("rollback made %d call(s) to the triggers", got-trig)
			}
			n := 0
			for _, r := range c.e.steps(t, opID) {
				if r.Kind == model.StepSyncTriggers {
					n++
				}
			}
			if n != syncs {
				t.Fatalf("rollback wrote %d SYNC_TRIGGERS step(s)", n-syncs)
			}
			// The mapping points at the alias, and the alias is back: the old code receives the new batch.
			list, err := c.w.ListEventSourceMappings(t.Context(), &lambda.ListEventSourceMappingsInput{FunctionName: aws.String(c.e.names["a"])})
			if err != nil || len(list.EventSourceMappings) != 1 || !strings.HasSuffix(aws.ToString(list.EventSourceMappings[0].FunctionArn), ":live") {
				t.Fatalf("mappings = %+v (%v), want one delivering to the live alias", list, err)
			}
			if v := c.e.aliasVersion(t, "a"); v != "1" {
				t.Fatalf("alias on %q, want 1", v)
			}

			// If it bothers: a deploy with the previous value. The package is prepared against generation 2.
			cfg := baseConfig()
			cfg["events"] = set([]any{
				map[string]any{"sqs": map[string]any{"arn": chiQueue, "batchSize": 10}},
				map[string]any{"schedule": map[string]any{"name": "nightly", "rate": "rate(1 day)"}},
			})
			h2 := c.e.uploadPkg(i64(2), pkgFn{key: "a", code: "code-a3", config: cfg})
			in := c.withService(c.e.execInput(h2, "x2"))
			in.RequestID = "req-2"
			rep, err := Deploy(t.Context(), c.deps(), in)
			if err != nil || rep.Result != "SUCCEEDED" {
				t.Fatalf("the deploy with the previous value: %v (%+v)", err, rep)
			}
			if got := c.w.snapshot().Mappings; !reflect.DeepEqual(got, []string{chiQueue + "/10"}) {
				t.Fatalf("mappings = %v after the new deploy, want batch 10 again", got)
			}
		})
	}
}
