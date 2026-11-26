package lambda_test

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	awslambda "github.com/aws/aws-sdk-go-v2/service/lambda"
	lambdatypes "github.com/aws/aws-sdk-go-v2/service/lambda/types"

	"github.com/Drafteame/draft-deploy/internal/recovery/engine"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/steps/lambda"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry/telemetrytest"
)

// permFake is awsapi.LambdaPermissions over the function of the env: it checks
// the RevisionId like Lambda does and moves it when it applies the change.
type permFake struct {
	e        *env
	mu       sync.Mutex
	calls    int
	attempts []int
	last     any
	err      error // answered without applying, when set
}

func (p *permFake) apply(method string, rev *string, opts []func(*awslambda.Options)) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.calls++
	p.e.logEvent("mutate:" + method)
	var o awslambda.Options
	for _, f := range opts {
		f(&o)
	}
	p.attempts = append(p.attempts, o.RetryMaxAttempts)
	if p.err != nil {
		return p.err
	}
	if rev != nil && *rev != aws.ToString(p.e.latest().RevisionId) {
		return &lambdatypes.PreconditionFailedException{Message: aws.String("revision does not match")}
	}
	// A resource policy change moves the RevisionId (ASSUMPTION of X7).
	_, err := p.e.lam.Lambda.UpdateFunctionConfiguration(context.Background(), &awslambda.UpdateFunctionConfigurationInput{
		FunctionName: aws.String(fnName), Description: aws.String(method),
	})
	return err
}

func (p *permFake) AddPermission(_ context.Context, in *awslambda.AddPermissionInput, opts ...func(*awslambda.Options)) (*awslambda.AddPermissionOutput, error) {
	p.last = in
	return &awslambda.AddPermissionOutput{}, p.apply("AddPermission", in.RevisionId, opts)
}

func (p *permFake) RemovePermission(_ context.Context, in *awslambda.RemovePermissionInput, opts ...func(*awslambda.Options)) (*awslambda.RemovePermissionOutput, error) {
	p.last = in
	return &awslambda.RemovePermissionOutput{}, p.apply("RemovePermission", in.RevisionId, opts)
}

func (e *env) revisions() (*lambda.Revisions, *lambda.Steps) {
	e.t.Helper()
	s := e.steps()
	return lambda.NewRevisions(s), s
}

// otherProcessChangesTheFunction is what happens while the first process is
// frozen: somebody else modifies code and configuration, so the RevisionId moves.
func (e *env) otherProcessChangesTheFunction() {
	e.t.Helper()
	if _, err := e.lam.Lambda.UpdateFunctionConfiguration(e.t.Context(), &awslambda.UpdateFunctionConfigurationInput{
		FunctionName: aws.String(fnName), Timeout: aws.Int32(30),
	}); err != nil {
		e.t.Fatal(err)
	}
}

func TestFrozenProcessCannotChangeCodeOrConfig(t *testing.T) {
	t.Parallel()
	for name, run := range map[string]func(e *env, r *lambda.Revisions) error{
		"code": func(e *env, r *lambda.Revisions) error {
			_, err := r.UpdateCode(t.Context(), e.code("ver-1"))
			return err
		},
		"config": func(e *env, r *lambda.Revisions) error {
			_, err := r.UpdateSettings(t.Context(), lambda.SettingsChange{Function: fnName, Settings: lambda.Settings{MemoryMB: 256}})
			return err
		},
		"publish": func(e *env, r *lambda.Revisions) error {
			_, err := r.Publish(t.Context(), e.pub(256))
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := newEnv(t)
			r, s := e.revisions()
			if name == "publish" {
				e.prepare(s, 256) // $LATEST is what the plan asks for
			}
			// The process reads the revision and is frozen (SIGSTOP).
			if _, err := r.Observe(t.Context(), fnName); err != nil {
				t.Fatal(err)
			}
			beforeCode, beforeMem := aws.ToString(e.latest().CodeSha256), aws.ToInt32(e.latest().MemorySize)
			// Meanwhile another process changes the function.
			if name == "publish" { // a change that keeps $LATEST equal to what the plan asks
				if _, err := e.lam.Lambda.UpdateFunctionConfiguration(t.Context(), &awslambda.UpdateFunctionConfigurationInput{FunctionName: aws.String(fnName), Description: aws.String("other")}); err != nil {
					t.Fatal(err)
				}
			} else {
				e.otherProcessChangesTheFunction()
			}
			frozenCalls := e.lam.CallCount("UpdateFunctionCode") + e.lam.CallCount("UpdateFunctionConfiguration") + e.lam.CallCount("PublishVersion")
			// It wakes up: the call goes out and Lambda refuses it.
			err := run(e, r)
			var failed *engine.StepFailedError
			if !errors.As(err, &failed) || !lambda.IsStaleRevision(err) {
				t.Fatalf("err = %v, want a failed step caused by a stale RevisionId", err)
			}
			total := e.lam.CallCount("UpdateFunctionCode") + e.lam.CallCount("UpdateFunctionConfiguration") + e.lam.CallCount("PublishVersion")
			if total != frozenCalls+1 {
				t.Fatalf("mutating calls = %d, want exactly one more than before (never retried with the same RevisionId)", total-frozenCalls)
			}
			if got := aws.ToString(e.latest().CodeSha256); got != beforeCode {
				t.Fatalf("the code changed: %q -> %q", beforeCode, got)
			}
			if got := aws.ToInt32(e.latest().MemorySize); got != beforeMem {
				t.Fatalf("the memory changed: %d -> %d", beforeMem, got)
			}
			if len(e.versions()) != 0 {
				t.Fatal("no version may be published by a stale process")
			}
			if st := e.ledger(); st[len(st)-1].Status != model.StepFailed {
				t.Fatalf("the step must be FAILED: %+v", st[len(st)-1])
			}
			if r.Current(fnName) != "" {
				t.Fatal("a stale RevisionId must not be kept")
			}
		})
	}
}

func TestRevisionCycleRefreshesAfterEachChange(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	r, _ := e.revisions()
	r.Seed(fnName, aws.ToString(e.latest().RevisionId)) // what L1 observed
	if _, err := r.UpdateCode(t.Context(), e.code("ver-1")); err != nil {
		t.Fatalf("UpdateCode: %v", err)
	}
	if got := r.Current(fnName); got != aws.ToString(e.latest().RevisionId) {
		t.Fatalf("after UpdateCode: %q, want the current one", got)
	}
	if _, err := r.UpdateSettings(t.Context(), lambda.SettingsChange{Function: fnName, Settings: lambda.Settings{MemoryMB: 256}}); err != nil {
		t.Fatalf("UpdateSettings: %v", err)
	}
	pr, err := r.Publish(t.Context(), e.pub(256))
	if err != nil || pr.Version != "1" {
		t.Fatalf("Publish = %+v, %v", pr, err)
	}
	if got := r.Current(fnName); got != aws.ToString(e.latest().RevisionId) || got == "" {
		t.Fatalf("after Publish: %q, want the current one", got)
	}
	if e.lam.lastPublish.RevisionId == nil || *e.lam.lastPublish.RevisionId == "" {
		t.Fatal("PublishVersion must carry the RevisionId")
	}
}

func TestMutationWithoutRevisionIsRefusedBeforeAnyStep(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	r, _ := e.revisions()
	perm := &permFake{e: e}
	for name, run := range map[string]func() error{
		"code": func() error { _, err := r.UpdateCode(t.Context(), e.code("ver-1")); return err },
		"settings": func() error {
			_, err := r.UpdateSettings(t.Context(), lambda.SettingsChange{Function: fnName, Settings: lambda.Settings{MemoryMB: 256}})
			return err
		},
		"publish": func() error { _, err := r.Publish(t.Context(), e.pub(256)); return err },
		"add": func() error {
			return r.AddPermission(t.Context(), perm, lambda.PermissionGrant{Function: fnName, StatementID: "s", Action: "lambda:InvokeFunction", Principal: "apigateway.amazonaws.com"})
		},
		"remove": func() error {
			return r.RemovePermission(t.Context(), perm, lambda.PermissionRevoke{Function: fnName, StatementID: "s"})
		},
	} {
		if err := run(); !errors.Is(err, lambda.ErrRevisionRequired) {
			t.Errorf("%s: err = %v", name, err)
		}
	}
	if len(e.ledger()) != 0 || perm.calls != 0 || len(e.eventLog()) != 0 {
		t.Fatalf("nothing may be written or called: ledger=%d perm=%d events=%v", len(e.ledger()), perm.calls, e.eventLog())
	}
	if got := telemetry.ClassifyError(lambda.ErrRevisionRequired); got != telemetry.ClassValidation {
		t.Fatalf("class = %q", got)
	}
}

func TestStaleRevisionNeedsANewObservationAndANewStep(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	r, _ := e.revisions()
	r.Seed(fnName, aws.ToString(e.latest().RevisionId))
	e.otherProcessChangesTheFunction()
	c := lambda.SettingsChange{Function: fnName, Settings: lambda.Settings{MemoryMB: 256}}
	if _, err := r.UpdateSettings(t.Context(), c); !lambda.IsStaleRevision(err) {
		t.Fatalf("err = %v", err)
	}
	// Without a fresh observation the next step is not even built.
	if _, err := r.UpdateSettings(t.Context(), c); !errors.Is(err, lambda.ErrRevisionRequired) {
		t.Fatalf("err = %v", err)
	}
	if _, err := r.Observe(t.Context(), fnName); err != nil {
		t.Fatal(err)
	}
	c.AfterFailed = true // the caller says this NEW step follows the failure
	if res, err := r.UpdateSettings(t.Context(), c); err != nil || res.Status != model.StepConfirmed {
		t.Fatalf("new step = %+v, %v", res, err)
	}
	if aws.ToInt32(e.latest().MemorySize) != 256 {
		t.Fatal("the new step must apply the change")
	}
}

// A 412 goes through Verify: when AWS already has what was asked (another actor,
// or our own earlier attempt, did it) the step is CONFIRMED, not FAILED.
func TestStaleRevisionThatVerifyFindsAppliedIsConfirmed(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	r, _ := e.revisions()
	r.Seed(fnName, aws.ToString(e.latest().RevisionId))
	if _, err := e.lam.Lambda.UpdateFunctionConfiguration(t.Context(), &awslambda.UpdateFunctionConfigurationInput{
		FunctionName: aws.String(fnName), MemorySize: aws.Int32(256),
	}); err != nil {
		t.Fatal(err)
	}
	res, err := r.UpdateSettings(t.Context(), lambda.SettingsChange{Function: fnName, Settings: lambda.Settings{MemoryMB: 256}})
	if err != nil || res.Status != model.StepConfirmed {
		t.Fatalf("= %+v, %v", res, err)
	}
	if e.lam.CallCount("UpdateFunctionConfiguration") != 2 { // the other's and ours, once
		t.Fatal("the stale call must be sent once")
	}
	if r.Current(fnName) != aws.ToString(e.latest().RevisionId) {
		t.Fatal("a confirmed step refreshes the RevisionId")
	}
}

func TestPermissionsCarryTheRevisionGuardAndASingleAttempt(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	r, _ := e.revisions()
	perm := &permFake{e: e}
	first := aws.ToString(e.latest().RevisionId)
	r.Seed(fnName, first)
	g := lambda.PermissionGrant{Function: fnName, StatementID: "api", Action: "lambda:InvokeFunction", Principal: "apigateway.amazonaws.com", SourceARN: "arn:aws:execute-api:us-east-1:1:x/*", Qualifier: "live"}
	if err := r.AddPermission(t.Context(), perm, g); err != nil {
		t.Fatal(err)
	}
	if in := perm.last.(*awslambda.AddPermissionInput); aws.ToString(in.RevisionId) != first {
		t.Fatalf("AddPermission RevisionId = %q, want %q", aws.ToString(in.RevisionId), first)
	}
	second := r.Current(fnName)
	if second == first || second != aws.ToString(e.latest().RevisionId) {
		t.Fatalf("the RevisionId must be refreshed after the change: %q", second)
	}
	if err := r.RemovePermission(t.Context(), perm, lambda.PermissionRevoke{Function: fnName, StatementID: "api", Qualifier: "live"}); err != nil {
		t.Fatal(err)
	}
	if in := perm.last.(*awslambda.RemovePermissionInput); aws.ToString(in.RevisionId) != second {
		t.Fatalf("RemovePermission RevisionId = %q, want %q", aws.ToString(in.RevisionId), second)
	}
	if !slices.Equal(perm.attempts, []int{1, 1}) {
		t.Fatalf("RetryMaxAttempts = %v, want 1 on each", perm.attempts)
	}
	// Rule 5: the Guard is the last thing before each mutation.
	want := []string{"guard", "mutate:AddPermission", "guard", "mutate:RemovePermission"}
	var got []string
	for _, ev := range e.eventLog() {
		if ev == "guard" || ev == "mutate:AddPermission" || ev == "mutate:RemovePermission" {
			got = append(got, ev)
		}
	}
	if !slices.Equal(got, want) {
		t.Fatalf("events = %v, want %v", got, want)
	}
}

func TestPermissionsAreRefusedByGuardAndByAStaleRevision(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	r, _ := e.revisions()
	perm := &permFake{e: e}
	g := lambda.PermissionGrant{Function: fnName, StatementID: "api", Action: "lambda:InvokeFunction", Principal: "apigateway.amazonaws.com"}
	r.Seed(fnName, aws.ToString(e.latest().RevisionId))

	boom := errors.New("lease lost")
	e.setGuardErr(boom)
	if err := r.AddPermission(t.Context(), perm, g); !errors.Is(err, boom) || perm.calls != 0 {
		t.Fatalf("a refused guard must stop the call: %v, calls=%d", err, perm.calls)
	}
	e.setGuardErr(nil)

	e.otherProcessChangesTheFunction() // the process was frozen
	err := r.RemovePermission(t.Context(), perm, lambda.PermissionRevoke{Function: fnName, StatementID: "api"})
	if !lambda.IsStaleRevision(err) || perm.calls != 1 {
		t.Fatalf("err = %v, calls = %d", err, perm.calls)
	}
	if r.Current(fnName) != "" {
		t.Fatal("a stale RevisionId must be dropped")
	}
	if err := r.AddPermission(t.Context(), perm, g); !errors.Is(err, lambda.ErrRevisionRequired) {
		t.Fatalf("err = %v", err)
	}
}

func TestRevisionSpansCarryBeforeAndAfter(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	r, _ := e.revisions()
	rec, ctx := telemetrytest.NewRecorder(t)
	first := aws.ToString(e.latest().RevisionId)
	r.Seed(fnName, first)
	c := lambda.SettingsChange{Function: fnName, Settings: lambda.Settings{MemoryMB: 256, Env: map[string]string{"TOKEN": secretValue}}}
	if _, err := r.UpdateSettings(ctx, c); err != nil {
		t.Fatal(err)
	}
	sp := rec.One(t, telemetry.SpanStep)
	sp.RequireAttr(t, "lambda.revision_id.before", first)
	sp.RequireAttr(t, "lambda.revision_id.after", r.Current(fnName))
	sp.RequireNoAttr(t, "error.class")

	// The same function, now with a stale value: the step carries the class.
	e.otherProcessChangesTheFunction()
	r.Seed(fnName, first)
	c.AfterFailed = false
	if _, err := r.UpdateSettings(ctx, lambda.SettingsChange{Function: fnName, Settings: lambda.Settings{TimeoutSec: 20, Env: map[string]string{"TOKEN": secretValue}}}); !lambda.IsStaleRevision(err) {
		t.Fatalf("err = %v", err)
	}
	spans := rec.Named(telemetry.SpanStep)
	bad := spans[len(spans)-1]
	bad.RequireError(t, telemetry.ClassConflict)
	bad.RequireAttr(t, "step.status", "FAILED")
	bad.RequireAttr(t, "lambda.revision_id.before", first)
	bad.RequireNoAttr(t, "lambda.revision_id.after")
	telemetrytest.AssertNoValue(t, rec, secretValue)
}
