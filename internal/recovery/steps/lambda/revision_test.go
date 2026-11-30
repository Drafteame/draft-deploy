package lambda_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awslambda "github.com/aws/aws-sdk-go-v2/service/lambda"
	lambdatypes "github.com/aws/aws-sdk-go-v2/service/lambda/types"

	"github.com/aws/smithy-go"

	"github.com/Drafteame/draft-deploy/internal/recovery/awsapi"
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
	return e.revisionsOn(e.lam)
}

// revisionsOn builds the steps with the OnRevision callback wired to the tracker.
func (e *env) revisionsOn(api awsapi.Lambda) (*lambda.Revisions, *lambda.Steps) {
	e.t.Helper()
	r := lambda.NewRevisions()
	s, err := lambda.New(lambda.Config{Engine: e.engine(), Lambda: api, OpID: opID, Guard: e.stepGuard, OnRevision: r.OnRevision,
		Clock: e.clock, PollInterval: 2 * time.Second, ReadyTimeout: 10 * time.Second})
	if err != nil {
		e.t.Fatal(err)
	}
	return r.Bind(s), s
}

// afterMutation runs hook right after each update call, before any later read.
type afterMutation struct {
	*probe
	hook func()
	outs []string
}

func (a *afterMutation) UpdateFunctionConfiguration(ctx context.Context, in *awslambda.UpdateFunctionConfigurationInput, opts ...func(*awslambda.Options)) (*awslambda.UpdateFunctionConfigurationOutput, error) {
	out, err := a.probe.UpdateFunctionConfiguration(ctx, in, opts...)
	if err == nil {
		a.outs = append(a.outs, aws.ToString(out.RevisionId))
		a.hook()
	}
	return out, err
}

func (a *afterMutation) UpdateFunctionCode(ctx context.Context, in *awslambda.UpdateFunctionCodeInput, opts ...func(*awslambda.Options)) (*awslambda.UpdateFunctionCodeOutput, error) {
	out, err := a.probe.UpdateFunctionCode(ctx, in, opts...)
	if err == nil {
		a.outs = append(a.outs, aws.ToString(out.RevisionId))
		a.hook()
	}
	return out, err
}

type statusOnly struct{}

func (statusOnly) Error() string       { return "status only" }
func (statusOnly) HTTPStatusCode() int { return 412 }

type status500 struct{ statusOnly }

func (status500) HTTPStatusCode() int { return 500 }

func TestIsStaleRevisionFallsBackToTheHTTPStatus(t *testing.T) {
	t.Parallel()
	if !lambda.IsStaleRevision(statusOnly{}) || !lambda.IsStaleRevision(fmt.Errorf("wrapped: %w", statusOnly{})) {
		t.Fatal("an error that only exposes HTTPStatusCode()==412 is a stale revision")
	}
	if lambda.IsStaleRevision(status500{}) || lambda.IsStaleRevision(errors.New("x")) {
		t.Fatal("only 412 is a stale revision")
	}
}

// The chained RevisionId after our own code or config change is the one of the
// SETTLED function (AWS moves it after the response), and only when the settled
// configuration is what we asked for. If somebody else changed what we asked for
// right after our mutation, their RevisionId is NOT adopted as ours: the saved
// value is forgotten, the step reports the mismatch, and the next call that carries
// a RevisionId is refused locally (ErrRevisionRequired) until the caller Observes,
// so the concurrent change is decided by the verification path, not chained over.
func TestRefreshAfterOwnChangeIgnoresAnotherActorsRevision(t *testing.T) {
	t.Parallel()
	type tc struct {
		first   func(r *lambda.Revisions, e *env) error
		foreign awslambda.UpdateFunctionConfigurationInput
		code    bool
	}
	for name, c := range map[string]tc{
		"config": {
			first: func(r *lambda.Revisions, e *env) error {
				_, err := r.UpdateSettings(t.Context(), lambda.SettingsChange{Function: fnName, Settings: lambda.Settings{MemoryMB: 256}})
				return err
			},
			foreign: awslambda.UpdateFunctionConfigurationInput{FunctionName: aws.String(fnName), MemorySize: aws.Int32(512)},
		},
		"code": {
			first: func(r *lambda.Revisions, e *env) error {
				_, err := r.UpdateCode(t.Context(), e.code("ver-1"))
				return err
			},
			code: true,
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := newEnv(t)
			am := &afterMutation{probe: e.lam}
			r, _ := e.revisionsOn(am)
			r.Seed(fnName, aws.ToString(e.latest().RevisionId))
			am.hook = func() { // another actor changes what we asked for, between our mutation and any later read
				var err error
				if c.code {
					_, err = e.lam.Lambda.UpdateFunctionCode(t.Context(), &awslambda.UpdateFunctionCodeInput{FunctionName: aws.String(fnName), ZipFile: []byte("theirs")})
				} else {
					in := c.foreign
					_, err = e.lam.Lambda.UpdateFunctionConfiguration(t.Context(), &in)
				}
				if err != nil {
					t.Fatal(err)
				}
			}
			if err := c.first(r, e); !errors.Is(err, lambda.ErrLatestMismatch) {
				t.Fatalf("err = %v, want a latest mismatch", err)
			}
			theirs := aws.ToString(e.latest().RevisionId)
			if got := r.Current(fnName); got != "" {
				t.Fatalf("saved %q (our response %q, theirs %q): a foreign revision must not be chained", got, am.outs[0], theirs)
			}
			am.hook = func() {}
			// The next step does not run on top of the other actor's change.
			_, err := r.UpdateSettings(t.Context(), lambda.SettingsChange{Function: fnName, Settings: lambda.Settings{TimeoutSec: 20}})
			if !errors.Is(err, lambda.ErrRevisionRequired) {
				t.Fatalf("err = %v, want ErrRevisionRequired", err)
			}
			if aws.ToInt32(e.latest().Timeout) == 20 {
				t.Fatal("the refused step must not change the function")
			}
			// After Observe the caller decides with the real state in hand.
			if got, err := r.Observe(t.Context(), fnName); err != nil || got != theirs {
				t.Fatalf("Observe = %q, %v; want %q", got, err, theirs)
			}
		})
	}
}

func TestPermissionErrorsKeepOrDropTheRevision(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		err  error
		keep bool
	}{
		"throttle": {&smithy.GenericAPIError{Code: "TooManyRequestsException"}, true},
		"conflict": {&smithy.GenericAPIError{Code: "ResourceConflictException"}, true},
		"stale":    {&lambdatypes.PreconditionFailedException{Message: aws.String("x")}, false},
		"server":   {&smithy.GenericAPIError{Code: "ServiceException"}, false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := newEnv(t)
			r, _ := e.revisions()
			perm := &permFake{e: e, err: tc.err}
			rev := aws.ToString(e.latest().RevisionId)
			r.Seed(fnName, rev)
			err := r.RemovePermission(t.Context(), perm, lambda.PermissionRevoke{Function: fnName, StatementID: "s"})
			if err == nil {
				t.Fatal("want an error")
			}
			if got := r.Current(fnName); (got == rev) != tc.keep || (!tc.keep && got != "") {
				t.Fatalf("Current = %q, keep = %v", got, tc.keep)
			}
		})
	}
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
