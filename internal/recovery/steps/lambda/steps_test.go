package lambda_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	awslambda "github.com/aws/aws-sdk-go-v2/service/lambda"
	lambdatypes "github.com/aws/aws-sdk-go-v2/service/lambda/types"

	"github.com/Drafteame/draft-deploy/internal/recovery/engine"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/steps/lambda"
)

func (e *env) publish(s *lambda.Steps, memory int32) (lambda.PublishResult, error) {
	return s.Publish(e.t.Context(), lambda.Publish{Function: fnName, Want: e.want(memory)})
}

// The ficha: repeating the publish step must not create a second version.
func TestRepeatPublishDoesNotDuplicate(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	s := e.steps()
	e.prepare(s, 256)

	first, err := e.publish(s, 256)
	if err != nil || first.Version != "1" || first.Reused {
		t.Fatalf("first publish = %+v, %v", first, err)
	}
	again, err := e.publish(s, 256) // the step repeated: a new step, the same wish
	if err != nil || again.Version != "1" || !again.Reused {
		t.Fatalf("repeat publish = %+v, %v", again, err)
	}
	if got := len(e.versions()); got != 1 {
		t.Fatalf("versions = %d, want 1", got)
	}
	if got := e.lam.CallCount("PublishVersion"); got != 1 {
		t.Fatalf("PublishVersion calls = %d, want 1", got)
	}
	steps := e.ledger()
	last := steps[len(steps)-1]
	if last.Kind != model.StepPublishVersion || last.Status != model.StepConfirmed || last.Result != "1" {
		t.Fatalf("the repeated step must close CONFIRMED with the version: %+v", last)
	}
}

func TestPublishComparesCodeAndConfigurationWithTheLastVersion(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	s := e.steps()
	e.prepare(s, 256)
	if r, err := e.publish(s, 256); err != nil || r.Version != "1" {
		t.Fatalf("v1: %+v %v", r, err)
	}
	// Configuration changed: a new version.
	if _, err := s.UpdateSettings(t.Context(), lambda.SettingsChange{Function: fnName, Settings: lambda.Settings{MemoryMB: 512}}); err != nil {
		t.Fatal(err)
	}
	if r, err := e.publish(s, 512); err != nil || r.Version != "2" || r.Reused {
		t.Fatalf("config change: %+v %v", r, err)
	}
	// Code changed: a new version.
	if _, err := s.UpdateCode(t.Context(), e.code("ver-2")); err != nil {
		t.Fatal(err)
	}
	w := lambda.Published{CodeSHA256: fakeSha(zipKey, "ver-2"), Settings: lambda.Settings{MemoryMB: 512}}
	if r, err := s.Publish(t.Context(), lambda.Publish{Function: fnName, Want: w}); err != nil || r.Version != "3" || r.Reused {
		t.Fatalf("code change: %+v %v", r, err)
	}
	// Nothing changed: reused.
	if r, err := s.Publish(t.Context(), lambda.Publish{Function: fnName, Want: w}); err != nil || r.Version != "3" || !r.Reused {
		t.Fatalf("no change: %+v %v", r, err)
	}
	if got := e.lam.CallCount("PublishVersion"); got != 3 {
		t.Fatalf("PublishVersion calls = %d, want 3", got)
	}
}

func TestPublishRefusesWhenLatestIsNotTheDesiredState(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	s := e.steps()
	e.prepare(s, 256)
	_, err := e.publish(s, 999) // the package asks for 999 MB, $LATEST has 256
	if !errors.Is(err, lambda.ErrLatestMismatch) {
		t.Fatalf("err = %v", err)
	}
	if !strings.Contains(err.Error(), "memorySize") {
		t.Fatalf("the error must name the field: %v", err)
	}
	if e.lam.CallCount("PublishVersion") != 0 || len(e.versions()) != 0 {
		t.Fatal("a $LATEST that is not the desired state must not be published")
	}
	steps := e.ledger()
	if steps[len(steps)-1].Status != model.StepFailed {
		t.Fatalf("the step must be FAILED: %+v", steps[len(steps)-1])
	}
}

// Requirement of the orchestrator: before the alias moves, the PUBLISHED
// version must have the desired configuration, not only $LATEST.
func TestPublishConfirmsOnlyIfThePublishedVersionHasTheDesiredConfig(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	s := e.steps()
	e.prepare(s, 256)
	e.lam.tamper = func(c *lambdatypes.FunctionConfiguration) { c.MemorySize = aws.Int32(128) }
	_, err := e.publish(s, 256)
	if !errors.Is(err, lambda.ErrPublishedMismatch) {
		t.Fatalf("err = %v", err)
	}
	steps := e.ledger()
	if steps[len(steps)-1].Status != model.StepFailed {
		t.Fatalf("the step must be FAILED, the alias must not move: %+v", steps[len(steps)-1])
	}

	// The same check, on its own, for the step that moves the alias (X6).
	e.lam.tamper = nil
	if err := s.CheckPublishedVersion(t.Context(), fnName, "1", e.want(256)); err != nil {
		t.Fatalf("a published version with the desired config must pass: %v", err)
	}
	if err := s.CheckPublishedVersion(t.Context(), fnName, "1", e.want(512)); !errors.Is(err, lambda.ErrPublishedMismatch) {
		t.Fatalf("err = %v", err)
	}
	if err := s.CheckPublishedVersion(t.Context(), fnName, "$LATEST", e.want(256)); !errors.Is(err, lambda.ErrInvalidParams) {
		t.Fatalf("$LATEST is not a published version: %v", err)
	}
}

func TestLostPublishResponseIsFoundByDescription(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	s := e.steps()
	e.prepare(s, 256)
	e.lam.LoseResponse("PublishVersion", 1)
	r, err := e.publish(s, 256)
	if err != nil || r.Version != "1" || !r.AlreadyApplied {
		t.Fatalf("publish = %+v, %v", r, err)
	}
	if got := len(e.versions()); got != 1 {
		t.Fatalf("versions = %d, want 1", got)
	}
	if v := e.versions()[0]; !strings.Contains(aws.ToString(v.Description), opID) {
		t.Fatalf("the version must carry the operation in its description: %q", aws.ToString(v.Description))
	}
	if r, err := e.publish(s, 256); err != nil || !r.Reused || len(e.versions()) != 1 {
		t.Fatalf("repeat: %+v %v versions=%d", r, err, len(e.versions()))
	}
}

// noVerify is a runner that drops the step's Verify, like a process cut between
// the call and the confirmation: the step stays UNKNOWN for the next process.
type noVerify struct{ *engine.Engine }

func (n noVerify) Run(ctx context.Context, spec engine.Spec) (engine.Result, error) {
	spec.Verify = nil
	return n.Engine.Run(ctx, spec)
}

func TestResumeResolvesAnUnknownPublishWithoutDuplicating(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.prepare(e.steps(), 256)
	cut := e.stepsOn(noVerify{e.engine()}, e.lam)
	e.lam.LoseResponse("PublishVersion", 1)
	p := lambda.Publish{Function: fnName, Want: e.want(256)}
	r, err := cut.Publish(t.Context(), p)
	if !errors.Is(err, engine.ErrResultUnknown) || r.Status != model.StepUnknown {
		t.Fatalf("publish = %+v, %v", r, err)
	}

	// A new process: it reads the ledger, finds the UNKNOWN step and resolves it.
	en := e.engine()
	next := e.stepsOn(en, e.lam)
	res, err := en.Resolve(t.Context(), engine.ResolveSpec{Function: fnName, Verify: next.VerifyPublish(p, r.Seq)})
	if err != nil || res.Status != model.StepConfirmed || res.Result != "1" {
		t.Fatalf("resolve = %+v, %v", res, err)
	}
	if got := len(e.versions()); got != 1 {
		t.Fatalf("versions = %d, want 1", got)
	}
	if again, err := next.Publish(t.Context(), p); err != nil || !again.Reused || e.lam.CallCount("PublishVersion") != 1 {
		t.Fatalf("after the resume: %+v %v calls=%d", again, err, e.lam.CallCount("PublishVersion"))
	}
}

func TestUpdateCodePinsTheVerifiedS3Version(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	s := e.steps()
	res, err := s.UpdateCode(t.Context(), e.code("ver-7"))
	if err != nil || res.Status != model.StepConfirmed {
		t.Fatalf("UpdateCode = %+v, %v", res, err)
	}
	// The fake derives CodeSha256 from bucket, key AND object version.
	if got := aws.ToString(e.latest().CodeSha256); got != fakeSha(zipKey, "ver-7") {
		t.Fatalf("CodeSha256 = %q", got)
	}
	steps := e.ledger()
	if steps[0].Kind != model.StepUpdateCode || !strings.Contains(steps[0].Desired, `"s3ObjectVersion":"ver-7"`) {
		t.Fatalf("the ledger must record what was asked: %+v", steps[0])
	}
}

func TestUpdateCodeRefusesWithoutTheObjectVersion(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	s := e.steps()
	c := e.code("")
	if _, err := s.UpdateCode(t.Context(), c); !errors.Is(err, lambda.ErrVersionIDRequired) {
		t.Fatalf("err = %v", err)
	}
	if len(e.ledger()) != 0 || e.lam.CallCount("UpdateFunctionCode") != 0 {
		t.Fatal("nothing may be written or called without the object version")
	}
}

func TestUpdateCodeFailsWhenLambdaHasOtherCode(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	s := e.steps()
	c := e.code("ver-1")
	c.CodeSHA256 = "not-what-lambda-computes"
	if _, err := s.UpdateCode(t.Context(), c); !errors.Is(err, lambda.ErrLatestMismatch) {
		t.Fatalf("err = %v", err)
	}
	if st := e.ledger(); st[0].Status != model.StepFailed {
		t.Fatalf("step = %+v", st[0])
	}
}

func TestUpdateSettingsAppliesOnlyTheFieldsThatAreSet(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	s := e.steps()
	set := func(st lambda.Settings) {
		t.Helper()
		if r, err := s.UpdateSettings(t.Context(), lambda.SettingsChange{Function: fnName, Settings: st}); err != nil || r.Status != model.StepConfirmed {
			t.Fatalf("UpdateSettings(%+v) = %+v, %v", st, r, err)
		}
	}
	set(lambda.Settings{MemoryMB: 512})
	c := e.latest()
	if aws.ToInt32(c.MemorySize) != 512 || aws.ToInt32(c.Timeout) != 10 || aws.ToString(c.Handler) != "bootstrap" {
		t.Fatalf("only memory may change: mem=%d timeout=%d handler=%s", aws.ToInt32(c.MemorySize), aws.ToInt32(c.Timeout), aws.ToString(c.Handler))
	}
	set(lambda.Settings{TimeoutSec: 30, Layers: []string{"arn:aws:lambda:us-east-1:1:layer:otel:9"}, Env: map[string]string{"A": "1"}, SnapStart: "PublishedVersions"})
	c = e.latest()
	if aws.ToInt32(c.MemorySize) != 512 || aws.ToInt32(c.Timeout) != 30 || len(c.Layers) != 1 || c.Environment.Variables["A"] != "1" ||
		c.SnapStart == nil || c.SnapStart.ApplyOn != lambdatypes.SnapStartApplyOnPublishedVersions {
		t.Fatalf("config = %+v", c)
	}
	// An explicit empty value is REMOVE.
	set(lambda.Settings{Layers: []string{}, Env: map[string]string{}})
	c = e.latest()
	if len(c.Layers) != 0 || len(c.Environment.Variables) != 0 || aws.ToInt32(c.Timeout) != 30 {
		t.Fatalf("remove: %+v", c)
	}
	if _, err := s.UpdateSettings(t.Context(), lambda.SettingsChange{Function: fnName}); !errors.Is(err, lambda.ErrInvalidParams) {
		t.Fatalf("an empty change must be refused: %v", err)
	}
}

func TestSettingsLedgerNeverHoldsEnvironmentValues(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	s := e.steps()
	const secret = "s3cr3t-env-value-1234"
	if _, err := s.UpdateSettings(t.Context(), lambda.SettingsChange{Function: fnName, Settings: lambda.Settings{Env: map[string]string{"DB_PASSWORD": secret}}}); err != nil {
		t.Fatal(err)
	}
	st := e.ledger()[0]
	if strings.Contains(st.Desired, secret) || strings.Contains(st.Result, secret) {
		t.Fatalf("a secret reached the ledger: %+v", st)
	}
	if !strings.Contains(st.Desired, `"DB_PASSWORD"`) || !strings.Contains(st.Desired, `"sha256":`) {
		t.Fatalf("the ledger keeps the keys and a digest: %s", st.Desired)
	}
	// And a mismatch error names fields, not values.
	_, err := s.Publish(t.Context(), lambda.Publish{Function: fnName, Want: lambda.Published{
		CodeSHA256: aws.ToString(e.latest().CodeSha256), Settings: lambda.Settings{Env: map[string]string{"DB_PASSWORD": secret + "x"}},
	}})
	if err == nil || strings.Contains(err.Error(), secret) {
		t.Fatalf("err must not carry the value: %v", err)
	}
}

func TestStepWaitsWhileTheFunctionIsUpdating(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	s := e.steps()
	e.lam.busy = 2 // a previous update is still running when the step starts
	r, err := s.UpdateSettings(t.Context(), lambda.SettingsChange{Function: fnName, Settings: lambda.Settings{MemoryMB: 256}})
	if err != nil || r.Status != model.StepConfirmed {
		t.Fatalf("UpdateSettings = %+v, %v", r, err)
	}
	if len(e.clock.Sleeps) != 2 {
		t.Fatalf("polls = %v, want 2", e.clock.Sleeps)
	}
	if e.lam.CallCount("UpdateFunctionConfiguration") != 1 {
		t.Fatal("the update must be sent once, after the wait")
	}
}

func TestBusyFunctionNeverGetsAnUpdateCall(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	s := e.steps()
	e.lam.busy = 1 << 20
	_, err := s.UpdateSettings(t.Context(), lambda.SettingsChange{Function: fnName, Settings: lambda.Settings{MemoryMB: 256}})
	if !errors.Is(err, lambda.ErrBusy) {
		t.Fatalf("err = %v", err)
	}
	if e.lam.CallCount("UpdateFunctionConfiguration") != 0 {
		t.Fatal("a function that is still updating must not receive another update")
	}
	if st := e.ledger(); st[0].Status.IsClosed() {
		t.Fatalf("nothing was applied and AWS could not be read: the step stays pending for resume: %+v", st[0])
	}
}

func TestFailedUpdateStatusFailsTheStepWithoutRetry(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	s := e.steps()
	e.lam.failed = true
	_, err := s.UpdateSettings(t.Context(), lambda.SettingsChange{Function: fnName, Settings: lambda.Settings{MemoryMB: 256}})
	if !errors.Is(err, lambda.ErrUpdateFailed) {
		t.Fatalf("err = %v", err)
	}
	if e.lam.CallCount("UpdateFunctionConfiguration") != 1 {
		t.Fatal("a failed update is final: it is not retried")
	}
	if st := e.ledger(); st[0].Status != model.StepFailed {
		t.Fatalf("step = %+v", st[0])
	}
}

func TestUpdateThatNeverSettlesLeavesTheStepUnknown(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	s := e.steps()
	e.lam.stuck = true
	_, err := s.UpdateSettings(t.Context(), lambda.SettingsChange{Function: fnName, Settings: lambda.Settings{MemoryMB: 256}})
	if !errors.Is(err, engine.ErrResultUnknown) {
		t.Fatalf("err = %v", err)
	}
	if e.lam.CallCount("UpdateFunctionConfiguration") != 1 {
		t.Fatal("the update was sent once and must not be sent again")
	}
	if st := e.ledger(); st[0].Status != model.StepUnknown {
		t.Fatalf("AWS may have applied it: the step must be UNKNOWN: %+v", st[0])
	}
}

func TestStaleRevisionIdIsNotRetriedAndANewStepNeedsAFreshOne(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	s := e.steps()
	stale := *e.latest().RevisionId
	if _, err := s.UpdateSettings(t.Context(), lambda.SettingsChange{Function: fnName, Settings: lambda.Settings{TimeoutSec: 20}}); err != nil {
		t.Fatal(err)
	}
	// Someone changed the function after the revision was read: 412.
	_, err := s.UpdateSettings(t.Context(), lambda.SettingsChange{Function: fnName, Settings: lambda.Settings{MemoryMB: 256}, RevisionID: stale})
	var failed *engine.StepFailedError
	if !errors.As(err, &failed) {
		t.Fatalf("err = %v", err)
	}
	if got := e.lam.CallCount("UpdateFunctionConfiguration"); got != 2 { // the first step and the refused one: no retry
		t.Fatalf("UpdateFunctionConfiguration calls = %d, want 2", got)
	}
	if e.latest().MemorySize == nil || aws.ToInt32(e.latest().MemorySize) != 128 {
		t.Fatal("the refused call must not change the function")
	}
	// A FAILED step blocks the next one unless the caller says it follows the failure.
	fresh := *e.latest().RevisionId
	c := lambda.SettingsChange{Function: fnName, Settings: lambda.Settings{MemoryMB: 256}, RevisionID: fresh}
	if _, err := s.UpdateSettings(t.Context(), c); !errors.Is(err, engine.ErrPreviousNotConfirmed) {
		t.Fatalf("err = %v", err)
	}
	c.AfterFailed = true
	if r, err := s.UpdateSettings(t.Context(), c); err != nil || r.Status != model.StepConfirmed {
		t.Fatalf("retry with the fresh revision = %+v, %v", r, err)
	}
}

func TestMutatingCallsAreSentWithASingleAttempt(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	s := e.steps()
	e.prepare(s, 256)
	if _, err := e.publish(s, 256); err != nil {
		t.Fatal(err)
	}
	for _, m := range []string{"UpdateFunctionCode", "UpdateFunctionConfiguration", "PublishVersion"} {
		if got := e.lam.attempts[m]; got != 1 {
			t.Errorf("%s was sent with RetryMaxAttempts=%d, want 1 (the engine owns the retries)", m, got)
		}
	}
}

func TestLeaseGuardStopsEveryAWSCall(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	s := e.steps()
	e.lease.refuse(errors.New("lease lost"))
	for name, run := range map[string]func() error{
		"code": func() error { _, err := s.UpdateCode(t.Context(), e.code("ver-1")); return err },
		"settings": func() error {
			_, err := s.UpdateSettings(t.Context(), lambda.SettingsChange{Function: fnName, Settings: lambda.Settings{MemoryMB: 256}})
			return err
		},
		"publish": func() error { _, err := e.publish(s, 256); return err },
	} {
		if err := run(); err == nil {
			t.Fatalf("%s: want an error", name)
		}
	}
	for _, m := range []string{"GetFunction", "ListVersionsByFunction", "UpdateFunctionCode", "UpdateFunctionConfiguration", "PublishVersion"} {
		if got := e.lam.CallCount(m); got != 0 {
			t.Errorf("%s was called %d times without a lease", m, got)
		}
	}
}

func TestCodeSHA256FromHex(t *testing.T) {
	t.Parallel()
	// sha256 of the empty string.
	got, err := lambda.CodeSHA256FromHex("e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855")
	if err != nil || got != "47DEQpj8HBSa+/TImW+5JCeuQeRkm5NMpJWZG3hSuFU=" {
		t.Fatalf("got %q, %v", got, err)
	}
	for _, bad := range []string{"", "zz", "abcd"} {
		if _, err := lambda.CodeSHA256FromHex(bad); !errors.Is(err, lambda.ErrInvalidParams) {
			t.Errorf("%q: err = %v", bad, err)
		}
	}
}

var _ = awslambda.Options{}
