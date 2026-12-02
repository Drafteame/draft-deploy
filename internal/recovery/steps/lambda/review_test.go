package lambda_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awslambda "github.com/aws/aws-sdk-go-v2/service/lambda"
	lambdatypes "github.com/aws/aws-sdk-go-v2/service/lambda/types"

	"github.com/Drafteame/draft-deploy/internal/recovery/engine"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/steps/lambda"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry/telemetrytest"
)

func isMutation(ev string) bool { return strings.HasPrefix(ev, "mutate:") }

// Rule 5: Steps.Guard runs immediately before every mutating call, with nothing
// in between, even after a long wait; and before every poll read.
func TestGuardRunsImmediatelyBeforeEveryMutation(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	s := e.steps()
	e.lam.busy = 2
	e.prepare(s, 256)
	if _, err := e.publish(s, 256); err != nil {
		t.Fatal(err)
	}
	ev := e.eventLog()
	muts, guards := 0, 0
	for i, x := range ev {
		if x == "guard" {
			guards++
		}
		if isMutation(x) {
			muts++
			if i == 0 || ev[i-1] != "guard" {
				t.Fatalf("%s must be right after a guard, events: %v", x, ev)
			}
		}
	}
	if muts != 3 {
		t.Fatalf("mutations = %d, want 3: %v", muts, ev)
	}
	if guards < muts+2 { // the two polls of the busy function guard too
		t.Fatalf("guards = %d, want a guard per mutation and per poll: %v", guards, ev)
	}
}

func TestLeaseLostDuringALongWaitStopsTheMutation(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	s := e.steps()
	e.lam.busy = 3
	// The function is ready again, but the lease was taken while the step waited.
	e.lam.onSettle = func() { e.setGuardErr(errors.New("lease taken")) }
	_, err := s.UpdateSettings(t.Context(), lambda.SettingsChange{Function: fnName, Settings: lambda.Settings{MemoryMB: 256}})
	if err == nil {
		t.Fatal("want an error")
	}
	if got := e.lam.CallCount("UpdateFunctionConfiguration"); got != 0 {
		t.Fatalf("a mutation went out with a lost lease: %d calls", got)
	}
	if e.latest().MemorySize == nil || aws.ToInt32(e.latest().MemorySize) != 128 {
		t.Fatal("the function must be untouched")
	}
}

func TestStepsNeedAGuard(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	if _, err := lambda.New(lambda.Config{Engine: e.engine(), Lambda: e.lam, OpID: opID}); !errors.Is(err, lambda.ErrInvalidParams) {
		t.Fatalf("err = %v", err)
	}
}

func TestPreserveKeepsLayersAndEnvironmentWhenOtherFieldsChange(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	s := e.steps()
	if _, err := s.UpdateSettings(t.Context(), lambda.SettingsChange{Function: fnName, Settings: lambda.Settings{
		Layers: []string{"arn:aws:lambda:us-east-1:1:layer:otel:9"}, Env: map[string]string{"AA": "1"},
	}}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.UpdateSettings(t.Context(), lambda.SettingsChange{Function: fnName, Settings: lambda.Settings{MemoryMB: 512}}); err != nil {
		t.Fatal(err)
	}
	c := e.latest()
	if len(c.Layers) != 1 || c.Environment == nil || c.Environment.Variables["AA"] != "1" {
		t.Fatalf("PRESERVE must not remove layers or env: %+v", c)
	}
}

func TestPublishSendsTheCodeHashAndTheDescription(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	s := e.steps()
	e.prepare(s, 256)
	if _, err := e.publish(s, 256); err != nil {
		t.Fatal(err)
	}
	in := e.lam.lastPublish
	if aws.ToString(in.CodeSha256) != fakeSha(zipKey, "ver-1") {
		t.Fatalf("CodeSha256 sent = %q: Lambda must refuse if $LATEST moved", aws.ToString(in.CodeSha256))
	}
	if d := aws.ToString(in.Description); !strings.Contains(d, "op="+opID) || !strings.Contains(d, "step=3") {
		t.Fatalf("description = %q", d)
	}
}

func TestPublishNeedsTheFullBaseline(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	s := e.steps()
	e.prepare(s, 256)
	p := e.pub(256)
	p.Baseline = lambda.Settings{}
	if _, err := s.Publish(t.Context(), p); !errors.Is(err, lambda.ErrInvalidParams) {
		t.Fatalf("err = %v", err)
	}
	if len(e.ledger()) != 2 || e.lam.CallCount("PublishVersion") != 0 {
		t.Fatal("nothing may be written or called without a baseline")
	}
}

// A manual edit of $LATEST in a field the plan does not touch must not reach a
// published version.
func TestPublishRefusesAManualEditOfAPreservedField(t *testing.T) {
	t.Parallel()
	for name, edit := range map[string]func(*awslambda.UpdateFunctionConfigurationInput){
		"timeout": func(in *awslambda.UpdateFunctionConfigurationInput) { in.Timeout = aws.Int32(99) },
		"ephemeralStorage": func(in *awslambda.UpdateFunctionConfigurationInput) {
			in.EphemeralStorage = &lambdatypes.EphemeralStorage{Size: aws.Int32(2048)}
		},
		"tracing": func(in *awslambda.UpdateFunctionConfigurationInput) {
			in.TracingConfig = &lambdatypes.TracingConfig{Mode: lambdatypes.TracingModeActive}
		},
		"kmsKeyArn": func(in *awslambda.UpdateFunctionConfigurationInput) {
			in.KMSKeyArn = aws.String("arn:aws:kms:us-east-1:1:key/k")
		},
		"environment": func(in *awslambda.UpdateFunctionConfigurationInput) {
			in.Environment = &lambdatypes.Environment{Variables: map[string]string{"XX": "1"}}
		},
		"layers": func(in *awslambda.UpdateFunctionConfigurationInput) {
			in.Layers = []string{"arn:aws:lambda:us-east-1:1:layer:x:1"}
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := newEnv(t)
			s := e.steps()
			e.prepare(s, 256)
			in := &awslambda.UpdateFunctionConfigurationInput{FunctionName: aws.String(fnName)}
			edit(in)
			if _, err := e.lam.Lambda.UpdateFunctionConfiguration(t.Context(), in); err != nil { // the console, not a step
				t.Fatal(err)
			}
			_, err := e.publish(s, 256)
			if !errors.Is(err, lambda.ErrLatestMismatch) || !strings.Contains(err.Error(), name) {
				t.Fatalf("err = %v, want a mismatch on %s", err, name)
			}
			if e.lam.CallCount("PublishVersion") != 0 {
				t.Fatal("must not publish")
			}
		})
	}
}

func TestReuseChecksThePublishedVersion(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	s := e.steps()
	e.prepare(s, 256)
	if _, err := e.publish(s, 256); err != nil {
		t.Fatal(err)
	}
	e.lam.tamper = func(c *lambdatypes.FunctionConfiguration) { c.State = lambdatypes.StateFailed }
	if _, err := e.publish(s, 256); !errors.Is(err, lambda.ErrPublishedMismatch) {
		t.Fatalf("a failed version must not be reused: %v", err)
	}
}

func TestPendingVersionIsWaitedFor(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	s := e.steps()
	e.prepare(s, 256)
	n := 0
	e.lam.tamper = func(c *lambdatypes.FunctionConfiguration) {
		if n++; n <= 2 { // SnapStart optimization: the version is Pending for a while
			c.State = lambdatypes.StatePending
		}
	}
	if r, err := e.publish(s, 256); err != nil || r.Version != "1" {
		t.Fatalf("publish = %+v %v", r, err)
	}
	if got := len(e.clock.Sleeps); got < 2 {
		t.Fatalf("sleeps = %v", e.clock.Sleeps)
	}
}

func TestMismatchOfAPublishedVersionNamesTheOrphan(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	s := e.steps()
	e.prepare(s, 256)
	e.lam.tamper = func(c *lambdatypes.FunctionConfiguration) { c.MemorySize = aws.Int32(128) }
	r, err := e.publish(s, 256)
	if !errors.Is(err, lambda.ErrPublishedMismatch) || r.Orphan != "1" || r.Version != "" {
		t.Fatalf("result = %+v, err = %v", r, err)
	}
	if !strings.Contains(err.Error(), "version 1 stays published") {
		t.Fatalf("the error must say that the version stays: %v", err)
	}
}

func TestVerifyPublishFindsTheTaggedVersionBeforeTheLatest(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.prepare(e.steps(), 256)
	cut := e.stepsOn(noVerify{e.engine()}, e.lam)
	e.lam.LoseResponse("PublishVersion", 1)
	p := e.pub(256)
	if _, err := cut.Publish(t.Context(), p); !errors.Is(err, engine.ErrResultUnknown) {
		t.Fatalf("err = %v", err)
	}
	// Somebody else publishes another version afterwards: the tagged one is not the last.
	if _, err := e.lam.Lambda.UpdateFunctionConfiguration(t.Context(), &awslambda.UpdateFunctionConfigurationInput{FunctionName: aws.String(fnName), MemorySize: aws.Int32(512)}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.lam.Lambda.PublishVersion(t.Context(), &awslambda.PublishVersionInput{FunctionName: aws.String(fnName)}); err != nil {
		t.Fatal(err)
	}
	en := e.engine()
	res, err := e.stepsOn(en, e.lam).ResolvePublish(t.Context(), en, p)
	if err != nil || res.Status != model.StepConfirmed || res.Result != `{"version":"1"}` {
		t.Fatalf("resolve = %+v, %v", res, err)
	}
}

func TestVerifyPublishRejectsATaggedVersionThatDoesNotMatch(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.prepare(e.steps(), 256)
	cut := e.stepsOn(noVerify{e.engine()}, e.lam)
	e.lam.LoseResponse("PublishVersion", 1)
	p := e.pub(256)
	if _, err := cut.Publish(t.Context(), p); !errors.Is(err, engine.ErrResultUnknown) {
		t.Fatalf("err = %v", err)
	}
	p.Want.Settings.MemoryMB = 999 // what was published is not what is asked now
	en := e.engine()
	if _, err := e.stepsOn(en, e.lam).ResolvePublish(t.Context(), en, p); !errors.Is(err, engine.ErrNotApplied) {
		t.Fatalf("err = %v", err)
	}
}

func TestResolvePublishNeedsAPublishStep(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.prepare(e.steps(), 256) // the last step is UPDATE_PUBLISHED_CONFIG
	en := e.engine()
	if _, err := e.stepsOn(en, e.lam).ResolvePublish(t.Context(), en, e.pub(256)); !errors.Is(err, lambda.ErrInvalidParams) {
		t.Fatalf("err = %v", err)
	}
}

type fixedSeq struct{ seq int64 }

func (f fixedSeq) Next() int64 { return 5 }
func (f fixedSeq) Run(context.Context, engine.Spec) (engine.Result, error) {
	return engine.Result{Seq: f.seq, Status: model.StepConfirmed}, nil
}

func TestPublishChecksThatTheEngineUsedTheExpectedStepNumber(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	if _, err := e.stepsOn(fixedSeq{seq: 99}, e.lam).Publish(t.Context(), e.pub(128)); !errors.Is(err, lambda.ErrSeqMismatch) {
		t.Fatalf("err = %v", err)
	}
	// With the right number it passes the check (the stub confirms nothing real).
	if _, err := e.stepsOn(fixedSeq{seq: 5}, e.lam).Publish(t.Context(), e.pub(128)); errors.Is(err, lambda.ErrSeqMismatch) {
		t.Fatalf("err = %v", err)
	}
}

func TestListVersionsFollowsThePages(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	s := e.steps()
	e.prepare(s, 256)
	if _, err := e.publish(s, 256); err != nil {
		t.Fatal(err)
	}
	if _, err := s.UpdateSettings(t.Context(), lambda.SettingsChange{Function: fnName, Settings: lambda.Settings{MemoryMB: 512}}); err != nil {
		t.Fatal(err)
	}
	if r, err := e.publish(s, 512); err != nil || r.Version != "2" {
		t.Fatalf("v2: %+v %v", r, err)
	}
	e.lam.pageSize = 1 // $LATEST, v1 and v2 each on their own page
	if r, err := e.publish(s, 512); err != nil || !r.Reused || r.Version != "2" {
		t.Fatalf("the last version is on the last page: %+v %v", r, err)
	}
	if got := len(e.versions()); got != 2 {
		t.Fatalf("versions = %d", got)
	}
}

func TestReusedVersionIsNotAnotherOneWhenOnlyTheEnvironmentChanged(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	s := e.steps()
	e.prepare(s, 256)
	if _, err := e.publish(s, 256); err != nil {
		t.Fatal(err)
	}
	if _, err := s.UpdateSettings(t.Context(), lambda.SettingsChange{Function: fnName, Settings: lambda.Settings{Env: map[string]string{"AA": "1"}}}); err != nil {
		t.Fatal(err)
	}
	p := e.pub(256)
	p.Want.Settings.Env = map[string]string{"AA": "1"}
	if r, err := s.Publish(t.Context(), p); err != nil || r.Reused || r.Version != "2" {
		t.Fatalf("a changed environment needs a new version: %+v %v", r, err)
	}
}

func TestLostResponseOfCodeAndConfigIsResolvedByVerify(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	s := e.steps()
	e.lam.LoseResponse("UpdateFunctionCode", 1)
	r, err := s.UpdateCode(t.Context(), e.code("ver-1"))
	if err != nil || !r.AlreadyApplied || r.Status != model.StepConfirmed || r.Result != `{"codeSha256":"`+fakeSha(zipKey, "ver-1")+`"}` {
		t.Fatalf("code = %+v %v", r, err)
	}
	e.lam.LoseResponse("UpdateFunctionConfiguration", 1)
	r, err = s.UpdateSettings(t.Context(), lambda.SettingsChange{Function: fnName, Settings: lambda.Settings{MemoryMB: 256}})
	if err != nil || !r.AlreadyApplied {
		t.Fatalf("settings = %+v %v", r, err)
	}
	if e.lam.CallCount("UpdateFunctionCode") != 1 || e.lam.CallCount("UpdateFunctionConfiguration") != 1 {
		t.Fatal("a lost response must not be sent again")
	}
}

// A failed read AFTER the mutation was accepted is ambiguous: the step is UNKNOWN,
// never FAILED, whatever the read error says.
func TestReadErrorAfterTheMutationLeavesTheStepUnknown(t *testing.T) {
	t.Parallel()
	for name, rerr := range map[string]error{
		"not found": &lambdatypes.ResourceNotFoundException{Message: aws.String("gone")},
		"throttle":  &lambdatypes.TooManyRequestsException{Message: aws.String("slow down")},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := newEnv(t)
			s := e.steps()
			e.lam.readErr = rerr
			_, err := s.UpdateSettings(t.Context(), lambda.SettingsChange{Function: fnName, Settings: lambda.Settings{MemoryMB: 256}})
			if !errors.Is(err, engine.ErrResultUnknown) {
				t.Fatalf("err = %v", err)
			}
			if st := e.ledger()[0]; st.Status != model.StepUnknown {
				t.Fatalf("step = %+v, want UNKNOWN", st)
			}
		})
	}
}

func TestEnvironmentThatCannotBeReadIsAClearError(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	s := e.steps()
	e.prepare(s, 256)
	e.lam.envErr = true
	_, err := e.publish(s, 256)
	if !errors.Is(err, lambda.ErrEnvironmentUnreadable) || errors.Is(err, lambda.ErrLatestMismatch) {
		t.Fatalf("err = %v", err)
	}
	if strings.Contains(err.Error(), "secret text") {
		t.Fatalf("the KMS message must not be shown: %v", err)
	}
	// After a mutation it is not a verdict: UNKNOWN.
	e2 := newEnv(t)
	e2.lam.envErr = true
	_, err = e2.steps().UpdateSettings(t.Context(), lambda.SettingsChange{Function: fnName, Settings: lambda.Settings{Env: map[string]string{"AA": "1"}}})
	if !errors.Is(err, engine.ErrResultUnknown) || e2.ledger()[0].Status != model.StepUnknown {
		t.Fatalf("err = %v, step = %+v", err, e2.ledger()[0])
	}
}

func TestTotalWaitIsBoundedPerStepNotPerAttempt(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	s := e.steps() // poll 2s, ReadyTimeout 10s
	e.lam.busy = 1 << 20
	if _, err := s.UpdateSettings(t.Context(), lambda.SettingsChange{Function: fnName, Settings: lambda.Settings{MemoryMB: 256}}); !errors.Is(err, lambda.ErrBusy) {
		t.Fatalf("err = %v", err)
	}
	polls := 0
	for _, d := range e.clock.Sleeps {
		if d == 2*time.Second {
			polls++
		}
	}
	// 5 polls of the step (10 s in total, however many times the engine calls
	// again) and 5 of the verify the engine runs when the retries run out.
	if polls != 10 {
		t.Fatalf("poll sleeps = %d, want 10", polls)
	}
}

func TestAWSErrorTextNeverReachesErrorsOrSpans(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	s := e.steps()
	rec, ctx := telemetrytest.NewRecorder(t)
	const secret = "s3cr3t-quoted-by-aws-77"
	e.lam.RejectNext("UpdateFunctionConfiguration", &lambdatypes.InvalidParameterValueException{Message: aws.String("Environment variable DB=" + secret + " is invalid")})
	_, err := s.UpdateSettings(ctx, lambda.SettingsChange{Function: fnName, Settings: lambda.Settings{Env: map[string]string{"DB": secret}}})
	if err == nil || strings.Contains(err.Error(), secret) {
		t.Fatalf("err = %v", err)
	}
	var failed *engine.StepFailedError
	if !errors.As(err, &failed) {
		t.Fatalf("err = %v", err)
	}
	rec.One(t, telemetry.SpanStep).RequireError(t, telemetry.ClassValidation) // the class survives
	telemetrytest.AssertNoValue(t, rec, secret)
}

func TestReadErrorWhilePollingAfterTheMutationLeavesTheStepUnknown(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	s := e.steps()
	e.lam.stuck = true // the update never finishes...
	e.lam.readErr = &lambdatypes.ResourceNotFoundException{Message: aws.String("gone")}
	e.lam.readErrSkip = 1 // ...and the second read after the mutation fails
	_, err := s.UpdateSettings(t.Context(), lambda.SettingsChange{Function: fnName, Settings: lambda.Settings{MemoryMB: 256}})
	if !errors.Is(err, engine.ErrResultUnknown) || e.ledger()[0].Status != model.StepUnknown {
		t.Fatalf("err = %v, step = %+v", err, e.ledger()[0])
	}
}

func TestPublishErrorTextIsNotShown(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	s := e.steps()
	e.prepare(s, 256)
	const secret = "s3cr3t-in-publish-error"
	e.lam.RejectNext("PublishVersion", &lambdatypes.InvalidParameterValueException{Message: aws.String("bad " + secret)})
	if _, err := e.publish(s, 256); err == nil || strings.Contains(err.Error(), secret) {
		t.Fatalf("err = %v", err)
	}
}

func TestInactiveVersionIsValidAndFailedIsNot(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	s := e.steps()
	e.prepare(s, 256)
	e.lam.tamper = func(c *lambdatypes.FunctionConfiguration) { c.State = lambdatypes.StateInactive }
	if r, err := e.publish(s, 256); err != nil || r.Version != "1" || r.Reused {
		t.Fatalf("an Inactive version is a valid result: %+v %v", r, err)
	}
	if r, err := e.publish(s, 256); err != nil || !r.Reused || r.Version != "1" {
		t.Fatalf("an Inactive version is reused, or every redeploy would be blocked: %+v %v", r, err)
	}
	e.lam.tamper = func(c *lambdatypes.FunctionConfiguration) { c.State = lambdatypes.StateFailed }
	if _, err := e.publish(s, 256); !errors.Is(err, lambda.ErrPublishedMismatch) {
		t.Fatalf("a Failed version is refused: %v", err)
	}
}

func TestGuardRefusingWhilePollingAfterTheMutationLeavesTheStepUnknown(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	s := e.steps()
	e.lam.stuck = true
	e.lam.afterMutate = func() { e.setGuardErr(&lambdatypes.ResourceNotFoundException{Message: aws.String("lease")}) }
	_, err := s.UpdateSettings(t.Context(), lambda.SettingsChange{Function: fnName, Settings: lambda.Settings{MemoryMB: 256}})
	if !errors.Is(err, engine.ErrResultUnknown) || e.ledger()[0].Status != model.StepUnknown {
		t.Fatalf("err = %v, step = %+v", err, e.ledger()[0])
	}
}

func TestSleepFailingAfterTheMutationLeavesTheStepUnknown(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	s := e.steps()
	e.lam.stuck = true
	e.lam.afterMutate = func() { e.clock.sleepErr = &lambdatypes.ResourceNotFoundException{Message: aws.String("x")} }
	_, err := s.UpdateSettings(t.Context(), lambda.SettingsChange{Function: fnName, Settings: lambda.Settings{MemoryMB: 256}})
	if !errors.Is(err, engine.ErrResultUnknown) || e.ledger()[0].Status != model.StepUnknown {
		t.Fatalf("err = %v, step = %+v", err, e.ledger()[0])
	}
}

func TestPublishRequiresTheDesiredCodeInLatest(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	s := e.steps()
	e.prepare(s, 256)
	p := e.pub(256)
	p.Want.CodeSHA256 = fakeSha(zipKey, "another-version")
	_, err := s.Publish(t.Context(), p)
	if !errors.Is(err, lambda.ErrLatestMismatch) || !strings.Contains(err.Error(), "code") || e.lam.CallCount("PublishVersion") != 0 {
		t.Fatalf("err = %v", err)
	}
}

func publishedTagged(t *testing.T, e *env, desc string, memory int32) {
	t.Helper()
	if _, err := e.lam.Lambda.UpdateFunctionConfiguration(t.Context(), &awslambda.UpdateFunctionConfigurationInput{FunctionName: aws.String(fnName), MemorySize: aws.Int32(memory)}); err != nil {
		t.Fatal(err)
	}
	in := &awslambda.PublishVersionInput{FunctionName: aws.String(fnName)}
	if desc != "" {
		in.Description = aws.String(desc)
	}
	if _, err := e.lam.Lambda.PublishVersion(t.Context(), in); err != nil {
		t.Fatal(err)
	}
}

func TestVerifyPublishMatchesTheStepNumberExactly(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	s := e.steps()
	e.prepare(s, 256)
	publishedTagged(t, e, "draft-deploy op="+opID+" step=10", 256) // v1 matches what is asked
	publishedTagged(t, e, "draft-deploy op="+opID+" step=1", 512)  // v2 does not
	p := e.pub(256)
	if ok, _, err := s.VerifyPublish(p, 1)(t.Context()); err != nil || ok {
		t.Fatalf("step 1 is v2, which does not match (step=10 is another step): ok=%v err=%v", ok, err)
	}
	ok, res, err := s.VerifyPublish(p, 10)(t.Context())
	if err != nil || !ok || res != `{"version":"1"}` {
		t.Fatalf("step 10 is v1: ok=%v res=%s err=%v", ok, res, err)
	}
}

func TestVerifyPublishFallbackNeedsTheLastVersionToMatch(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	s := e.steps()
	e.prepare(s, 256)
	publishedTagged(t, e, "", 512) // the last version is not what is asked, and has no tag
	if ok, _, err := s.VerifyPublish(e.pub(256), 99)(t.Context()); err != nil || ok {
		t.Fatalf("ok=%v err=%v", ok, err)
	}
}

func pollSleeps(e *env) int {
	n := 0
	for _, d := range e.clock.Sleeps {
		if d == 2*time.Second {
			n++
		}
	}
	return n
}

func TestEveryStepBoundsItsWaitPerStep(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		run  func(e *env, s *lambda.Steps) error
		want int // polls of the step (5) and of the verify the engine reads with (5 when it waits too)
	}{
		"code": {func(e *env, s *lambda.Steps) error { _, err := s.UpdateCode(t.Context(), e.code("ver-1")); return err }, 10},
		"settings": {func(e *env, s *lambda.Steps) error {
			_, err := s.UpdateSettings(t.Context(), lambda.SettingsChange{Function: fnName, Settings: lambda.Settings{MemoryMB: 256}})
			return err
		}, 10},
		"publish": {func(e *env, s *lambda.Steps) error { _, err := s.Publish(t.Context(), e.pub(128)); return err }, 5},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := newEnv(t)
			s := e.steps()
			e.lam.busy = 1 << 20
			if err := tc.run(e, s); err == nil {
				t.Fatal("want an error")
			}
			if got := pollSleeps(e); got != tc.want {
				t.Fatalf("poll sleeps = %d, want %d (the timeout is per step, not per engine attempt)", got, tc.want)
			}
		})
	}
}

func TestAWSErrorTextIsHiddenInEveryCall(t *testing.T) {
	t.Parallel()
	const secret = "s3cr3t-in-aws-text-4242"
	bad := func() error { return &lambdatypes.InvalidParameterValueException{Message: aws.String("bad " + secret)} }
	for method, run := range map[string]func(e *env, s *lambda.Steps) error{
		"UpdateFunctionCode": func(e *env, s *lambda.Steps) error { _, err := s.UpdateCode(t.Context(), e.code("ver-1")); return err },
		"GetFunction": func(e *env, s *lambda.Steps) error {
			_, err := s.UpdateSettings(t.Context(), lambda.SettingsChange{Function: fnName, Settings: lambda.Settings{MemoryMB: 256}})
			return err
		},
		"ListVersionsByFunction": func(e *env, s *lambda.Steps) error {
			e.prepare(s, 256)
			e.lam.RejectNext("ListVersionsByFunction", bad())
			_, err := e.publish(s, 256)
			return err
		},
	} {
		t.Run(method, func(t *testing.T) {
			t.Parallel()
			e := newEnv(t)
			s := e.steps()
			if method != "ListVersionsByFunction" {
				e.lam.RejectNext(method, bad())
			}
			err := run(e, s)
			if err == nil || strings.Contains(err.Error(), secret) {
				t.Fatalf("err = %v", err)
			}
		})
	}
}

type revCall struct{ fn, rev string }

// Contract (changed with the T0 finding settled.revisionEqualsResponse = no):
// AWS moves the RevisionId of $LATEST between the response of an update and its
// settled state, so the callback gets the RevisionId of the SETTLED function, never
// the one in the response of our call (that one is stale by then). A settled
// configuration that does not match what the step asked for (another actor changed
// the same field meanwhile) is not ours: the callback is not called at all.
func TestOnRevisionReceivesTheSettledRevision(t *testing.T) {
	t.Parallel()
	type tc struct {
		run     func(e *env, s *lambda.Steps) error
		foreign func(e *env) // a change of what the step asked for, right after our mutation
	}
	for name, c := range map[string]tc{
		"code": {
			run: func(e *env, s *lambda.Steps) error { _, err := s.UpdateCode(t.Context(), e.code("ver-1")); return err },
			foreign: func(e *env) {
				if _, err := e.lam.Lambda.UpdateFunctionCode(t.Context(), &awslambda.UpdateFunctionCodeInput{FunctionName: aws.String(fnName), ZipFile: []byte("theirs")}); err != nil {
					t.Error(err)
				}
			},
		},
		"settings": {
			run: func(e *env, s *lambda.Steps) error {
				_, err := s.UpdateSettings(t.Context(), lambda.SettingsChange{Function: fnName, Settings: lambda.Settings{MemoryMB: 256}})
				return err
			},
			foreign: func(e *env) {
				if _, err := e.lam.Lambda.UpdateFunctionConfiguration(t.Context(), &awslambda.UpdateFunctionConfigurationInput{FunctionName: aws.String(fnName), MemorySize: aws.Int32(512)}); err != nil {
					t.Error(err)
				}
			},
		},
	} {
		t.Run(name+"/settled", func(t *testing.T) {
			t.Parallel()
			e := newEnv(t)
			var got []revCall
			am := &afterMutation{probe: e.lam, hook: func() {}}
			s := e.stepsOnWithCallback(am, func(fn, rev string) { got = append(got, revCall{fn, rev}) })
			if err := c.run(e, s); err != nil {
				t.Fatal(err)
			}
			settled := aws.ToString(e.latest().RevisionId)
			if len(got) != 1 || got[0].fn != fnName || got[0].rev != settled || settled == "" {
				t.Fatalf("callback = %+v, settled revision = %q", got, settled)
			}
			if got[0].rev == am.outs[0] {
				t.Fatalf("the callback got the revision of the response (%s), which is stale once settled", am.outs[0])
			}
		})
		t.Run(name+"/foreign change of the same field is not adopted", func(t *testing.T) {
			t.Parallel()
			e := newEnv(t)
			var got []revCall
			am := &afterMutation{probe: e.lam, hook: func() { c.foreign(e) }}
			s := e.stepsOnWithCallback(am, func(fn, rev string) { got = append(got, revCall{fn, rev}) })
			if err := c.run(e, s); !errors.Is(err, lambda.ErrLatestMismatch) {
				t.Fatalf("err = %v, want a latest mismatch", err)
			}
			if len(got) != 0 {
				t.Fatalf("a settled state that is not what we asked for must not be adopted: %+v", got)
			}
		})
	}
}

func TestOnRevisionIsNotCalledWhenTheMutationFails(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	calls := 0
	s := e.stepsWithRevisions(func(string, string) { calls++ })
	e.lam.RejectNext("UpdateFunctionCode", &lambdatypes.InvalidParameterValueException{Message: aws.String("bad")})
	e.lam.RejectNext("UpdateFunctionConfiguration", &lambdatypes.InvalidParameterValueException{Message: aws.String("bad")})
	_, _ = s.UpdateCode(t.Context(), e.code("ver-1"))
	_, _ = s.UpdateSettings(t.Context(), lambda.SettingsChange{Function: fnName, Settings: lambda.Settings{MemoryMB: 256}, AfterFailed: true})
	if calls != 0 {
		t.Fatalf("callback calls = %d, want 0", calls)
	}
}

func TestOnRevisionIsNotCalledForPublish(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	calls := 0
	s := e.stepsWithRevisions(func(string, string) { calls++ })
	e.prepare(s, 256)
	before := calls
	if _, err := e.publish(s, 256); err != nil {
		t.Fatal(err)
	}
	if calls != before {
		t.Fatal("the RevisionId in the output of PublishVersion is the new version's, not $LATEST's: it must not be passed")
	}
}
