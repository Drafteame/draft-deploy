package triggers_test

import (
	"context"
	"errors"
	"reflect"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/lambda"
	lambdatypes "github.com/aws/aws-sdk-go-v2/service/lambda/types"
	"github.com/aws/smithy-go"

	"github.com/Drafteame/draft-deploy/internal/recovery/engine"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	lambdasteps "github.com/Drafteame/draft-deploy/internal/recovery/steps/lambda"
	"github.com/Drafteame/draft-deploy/internal/recovery/steps/triggers"
	"github.com/Drafteame/draft-deploy/internal/recovery/testkit/fakes"
)

const stream = "arn:aws:kinesis:us-east-1:123456789012:stream/s1"

func sqsFull() []map[string]any {
	return []map[string]any{{"sqs": map[string]any{
		"arn": queue, "batchSize": 5, "functionResponseType": "ReportBatchItemFailures", "maximumConcurrency": 7, "maximumBatchingWindow": 3,
	}}}
}

func kinesisEvents() []map[string]any {
	return []map[string]any{{"kinesis": map[string]any{"arn": stream, "maximumBatchingWindow": 2}}}
}

func inputWith(ev []map[string]any) triggers.SyncInput {
	in := syncInput()
	in.Events = ev
	return in
}

// A cut INSIDE the call (a delete done, the next one not) is resumable: the rerun
// treats what is already gone as done and finishes.
func TestRemoveStaleCutInsideTheCallIsResumable(t *testing.T) {
	t.Parallel()
	for _, failing := range []string{"RemoveTargets", "DeleteRule", "RemovePermission", "DeleteEventSourceMapping"} {
		t.Run(failing, func(t *testing.T) {
			t.Parallel()
			e := newEnv(t)
			e.aws.seedMapping("arn:aws:sqs:us-east-1:123456789012:old", 10)
			e.aws.seedRule(fn + "-eb-old")
			en := e.engine()
			s := e.steps(en)
			in := syncInput()
			if _, err := s.Sync(t.Context(), in); err != nil {
				t.Fatal(err)
			}
			e.validate(en, `{"healthcheck":"passed"}`)
			e.aws.failOn = map[string]error{failing: &smithy.GenericAPIError{Code: "ServiceException"}}
			_, err := s.RemoveStale(t.Context(), in)
			if !errors.Is(err, engine.ErrNotApplied) {
				t.Fatalf("first run: %v", err)
			}
			in.Retry = true
			if _, err := e.steps(e.engine()).RemoveStale(t.Context(), in); err != nil {
				t.Fatalf("the rerun must finish: %v", err)
			}
			if !reflect.DeepEqual(e.aws.mappingArns(), []string{queue}) || len(e.aws.ruleNames()) != 2 {
				t.Fatalf("mappings %v rules %v", e.aws.mappingArns(), e.aws.ruleNames())
			}
			if _, ok := e.aws.statements["eb-"+fn+"-eb-old"]; ok {
				t.Fatal("the stale permission stayed")
			}
		})
	}
}

func TestSQSFieldsAreSentAndVerified(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	s := e.steps(e.engine())
	in := inputWith(sqsFull())
	verify := s.VerifySync(in)
	// A mapping with the same batch size and window but without the other fields
	// is NOT applied: the process died before UpdateEventSourceMapping.
	e.aws.seedMapping(queue, 5)
	for _, m := range e.aws.mappings {
		m.MaximumBatchingWindowInSeconds = aws.Int32(3)
	}
	if ok, _, err := verify(t.Context()); ok || err != nil {
		t.Fatalf("old mapping counted as applied: %v, %v", ok, err)
	}
	if _, err := s.Sync(t.Context(), in); err != nil {
		t.Fatal(err)
	}
	if len(e.aws.updated) != 1 || len(e.aws.updated[0].FunctionResponseTypes) != 1 || aws.ToInt32(e.aws.updated[0].ScalingConfig.MaximumConcurrency) != 7 {
		t.Fatalf("update input = %+v", e.aws.updated)
	}
	if ok, _, err := verify(t.Context()); !ok || err != nil {
		t.Fatalf("applied: %v, %v", ok, err)
	}
	for _, m := range e.aws.mappings {
		m.ScalingConfig = &lambdatypes.ScalingConfig{MaximumConcurrency: aws.Int32(2)}
	}
	if ok, _, _ := verify(t.Context()); ok {
		t.Fatal("a different maximum concurrency counts as applied")
	}
	for _, m := range e.aws.mappings {
		m.ScalingConfig = &lambdatypes.ScalingConfig{MaximumConcurrency: aws.Int32(7)}
		m.FunctionResponseTypes = nil
	}
	if ok, _, _ := verify(t.Context()); ok {
		t.Fatal("a missing function response type counts as applied")
	}
}

func TestKinesisIsCreatedUpdatedAndVerified(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	s := e.steps(e.engine())
	in := inputWith(kinesisEvents())
	if _, err := s.Sync(t.Context(), in); err != nil {
		t.Fatal(err)
	}
	if len(e.aws.created) != 1 || e.aws.created[0].StartingPosition != lambdatypes.EventSourcePositionLatest || aws.ToInt32(e.aws.created[0].BatchSize) != 100 || !aws.ToBool(e.aws.created[0].Enabled) {
		t.Fatalf("create input = %+v", e.aws.created)
	}
	if ok, _, err := s.VerifySync(in)(t.Context()); !ok || err != nil {
		t.Fatalf("verify: %v, %v", ok, err)
	}
	for _, m := range e.aws.mappings {
		m.MaximumBatchingWindowInSeconds = aws.Int32(9)
	}
	if ok, _, _ := s.VerifySync(in)(t.Context()); ok {
		t.Fatal("a different batching window counts as applied")
	}
	// Existing: updated, not created again; the guard is right before the call.
	if _, err := s.Sync(t.Context(), in); err != nil {
		t.Fatal(err)
	}
	if e.aws.count("CreateEventSourceMapping") != 1 || e.aws.count("UpdateEventSourceMapping") != 1 {
		t.Fatalf("create %d update %d", e.aws.count("CreateEventSourceMapping"), e.aws.count("UpdateEventSourceMapping"))
	}
	ev := e.log.get()
	for i, name := range ev {
		if (name == "CreateEventSourceMapping" || name == "UpdateEventSourceMapping") && ev[i-1] != "guard" {
			t.Fatalf("%s is not right after a guard: %v", name, ev)
		}
	}
}

// Only a rollback step or an explicit retry may follow a FAILED step.
func TestAFailedStepBlocksTheNextOneWithoutRetry(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.aws.failOn = map[string]error{"PutRule": &smithy.GenericAPIError{Code: "ValidationException"}}
	in := syncInput()
	if _, err := e.steps(e.engine()).Sync(t.Context(), in); err == nil {
		t.Fatal("no error")
	}
	if _, err := e.steps(e.engine()).Sync(t.Context(), in); !errors.Is(err, engine.ErrPreviousNotConfirmed) {
		t.Fatalf("Sync after FAILED without Retry: %v", err)
	}
	if _, err := e.steps(e.engine()).RemoveStale(t.Context(), in); err == nil {
		t.Fatal("RemoveStale ran after a FAILED apply")
	}
	in.Retry = true
	if _, err := e.steps(e.engine()).Sync(t.Context(), in); err != nil {
		t.Fatalf("with Retry: %v", err)
	}
}

func TestTheGateReadsTheResultAsJSON(t *testing.T) {
	t.Parallel()
	cases := map[string]string{
		"nested passed beside skipped": `{"x":{"healthcheck":"passed"},"healthcheck":"skipped"}`,
		"no healthcheck":               `{"decision":"passed"}`,
		"not json":                     `healthcheck passed`,
	}
	for name, result := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := newEnv(t)
			en := e.engine()
			e.validate(en, result)
			if _, err := e.steps(en).RemoveStale(t.Context(), syncInput()); !errors.Is(err, triggers.ErrValidationPending) {
				t.Fatalf("err = %v", err)
			}
			if e.aws.count("DeleteRule")+e.aws.count("DeleteEventSourceMapping") != 0 {
				t.Fatal("something was deleted")
			}
		})
	}
}

func TestTheGateRefusesAStepThatCameAfterTheValidation(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	en := e.engine()
	e.validate(en, `{"healthcheck":"passed"}`)
	if _, err := en.Run(t.Context(), engine.Spec{Kind: model.StepUpdateAlias, Desired: "{}",
		Call: func(context.Context) (string, error) { return "", nil }}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.steps(en).RemoveStale(t.Context(), syncInput()); !errors.Is(err, triggers.ErrValidationPending) {
		t.Fatalf("err = %v", err)
	}
	// A FAILED apply (not remove_stale) is not tolerated.
	e2 := newEnv(t)
	en2 := e2.engine()
	e2.aws.failOn = map[string]error{"PutRule": &smithy.GenericAPIError{Code: "ValidationException"}}
	_, _ = e2.steps(en2).Sync(t.Context(), syncInput())
	if _, err := e2.steps(e2.engine()).RemoveStale(t.Context(), syncInput()); !errors.Is(err, triggers.ErrLedgerNotClean) {
		t.Fatalf("err = %v", err)
	}
}

func TestMutatingCallsAreSentWithASingleAttempt(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.aws.seedMapping(queue, 1)
	e.aws.seedMapping("arn:aws:sqs:us-east-1:123456789012:old", 10)
	e.aws.seedRule(fn + "-eb-old")
	en := e.engine()
	s := e.steps(en)
	ev := append(events(), kinesisEvents()...)
	in := inputWith(ev)
	if _, err := s.Sync(t.Context(), in); err != nil {
		t.Fatal(err)
	}
	e.validate(en, `{"healthcheck":"passed"}`)
	if _, err := s.RemoveStale(t.Context(), in); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"CreateEventSourceMapping", "UpdateEventSourceMapping", "DeleteEventSourceMapping", "PutRule", "PutTargets", "RemoveTargets", "DeleteRule"} {
		if e.aws.count(name) == 0 {
			t.Fatalf("%s was never called; the test does not cover it", name)
		}
		if got := e.aws.sentWith(name); got != 1 {
			t.Errorf("%s was sent with RetryMaxAttempts=%d, want 1", name, got)
		}
	}
}

func TestPermissionsAreRequired(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	_, err := triggers.New(triggers.Config{Engine: e.engine(), Lambda: e.aws, EventBridge: e.aws, Ledger: e.store, PK: pk, OpID: opID, Guard: e.lease.Guard})
	if !errors.Is(err, triggers.ErrInvalidInput) {
		t.Fatalf("err = %v", err)
	}
}

// The adapter over X7's Revisions reads the revision before EVERY call and sends it.
func TestRevisionPermissionsCarryTheCurrentRevisionId(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	lam := fakes.NewLambda(e.clock.Now)
	if _, err := lam.CreateFunction(t.Context(), &lambda.CreateFunctionInput{
		FunctionName: aws.String(fn), Runtime: lambdatypes.RuntimeProvidedal2023, Handler: aws.String("bootstrap"),
		Role: aws.String("arn:aws:iam::123456789012:role/r"), MemorySize: aws.Int32(128), Timeout: aws.Int32(10),
		Code: &lambdatypes.FunctionCode{ZipFile: []byte("v1")},
	}); err != nil {
		t.Fatal(err)
	}
	rev := lambdasteps.NewRevisions()
	st, err := lambdasteps.New(lambdasteps.Config{Engine: e.engine(), Lambda: lam, OpID: opID, Guard: e.lease.Guard, OnRevision: rev.OnRevision})
	if err != nil {
		t.Fatal(err)
	}
	rev.Bind(st)
	perms := triggers.NewRevisionPermissions(rev, e.aws)
	current := func() string {
		out, err := lam.GetFunction(t.Context(), &lambda.GetFunctionInput{FunctionName: aws.String(fn)})
		if err != nil {
			t.Fatal(err)
		}
		return aws.ToString(out.Configuration.RevisionId)
	}
	add := func(sid string) {
		if err := perms.AddPermission(t.Context(), &lambda.AddPermissionInput{
			FunctionName: aws.String(fn), Qualifier: aws.String("live"), StatementId: aws.String(sid), Action: aws.String("lambda:InvokeFunction"),
			Principal: aws.String("events.amazonaws.com"), SourceArn: aws.String("arn:rule/" + sid),
		}); err != nil {
			t.Fatal(err)
		}
	}
	first := current()
	add("eb-a")
	if got := aws.ToString(e.aws.added[0].RevisionId); got != first {
		t.Fatalf("first RevisionId = %q, want %q", got, first)
	}
	// Someone changes the function: the next call carries the NEW revision.
	if _, err := lam.UpdateFunctionConfiguration(t.Context(), &lambda.UpdateFunctionConfigurationInput{FunctionName: aws.String(fn), MemorySize: aws.Int32(256)}); err != nil {
		t.Fatal(err)
	}
	second := current()
	if second == first {
		t.Fatal("the fake did not move the revision")
	}
	add("eb-b")
	if got := aws.ToString(e.aws.added[1].RevisionId); got != second {
		t.Fatalf("second RevisionId = %q, want %q (re-read before every call)", got, second)
	}
	if e.aws.sentWith("AddPermission") != 1 {
		t.Fatal("the permission call was not sent with a single attempt")
	}
	// A 412 is returned as it is and is not hidden.
	e.aws.failOn = map[string]error{"AddPermission": &smithy.GenericAPIError{Code: "PreconditionFailedException"}}
	err = perms.AddPermission(t.Context(), &lambda.AddPermissionInput{FunctionName: aws.String(fn), StatementId: aws.String("eb-c"), Action: aws.String("lambda:InvokeFunction"), Principal: aws.String("events.amazonaws.com")})
	if !lambdasteps.IsStaleRevision(err) {
		t.Fatalf("err = %v, want the 412", err)
	}
}
