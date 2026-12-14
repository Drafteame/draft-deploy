package triggers_test

import (
	"context"
	"errors"
	"reflect"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	ebtypes "github.com/aws/aws-sdk-go-v2/service/eventbridge/types"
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
	if _, err := en.Run(t.Context(), engine.Spec{Kind: model.StepUpdateAlias, Function: fn, Desired: "{}",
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

func newLambda(t *testing.T, e *env) *fakes.Lambda {
	t.Helper()
	lam := fakes.NewLambda(e.clock.Now)
	if _, err := lam.CreateFunction(t.Context(), &lambda.CreateFunctionInput{
		FunctionName: aws.String(fn), Runtime: lambdatypes.RuntimeProvidedal2023, Handler: aws.String("bootstrap"),
		Role: aws.String("arn:aws:iam::123456789012:role/r"), MemorySize: aws.Int32(128), Timeout: aws.Int32(10),
		Code: &lambdatypes.FunctionCode{ZipFile: []byte("v1")},
	}); err != nil {
		t.Fatal(err)
	}
	return lam
}

func newPerms(t *testing.T, e *env, lam *fakes.Lambda) triggers.Permissions {
	t.Helper()
	rev := lambdasteps.NewRevisions()
	st, err := lambdasteps.New(lambdasteps.Config{Engine: e.engine(), Lambda: lam, OpID: opID, Guard: e.lease.Guard, OnRevision: rev.OnRevision})
	if err != nil {
		t.Fatal(err)
	}
	return triggers.NewRevisionPermissions(rev.Bind(st), e.aws, e.lease.Guard)
}

func addIn(sid, q string) *lambda.AddPermissionInput {
	in := &lambda.AddPermissionInput{
		FunctionName: aws.String(fn), StatementId: aws.String(sid), Action: aws.String("lambda:InvokeFunction"),
		Principal: aws.String("events.amazonaws.com"), SourceArn: aws.String("arn:rule/" + sid),
	}
	if q != "" {
		in.Qualifier = aws.String(q)
	}
	return in
}

// SUPPOSITION (not verified against AWS): the RevisionId of a permission change
// with a Qualifier is the one of the policy of that qualified resource, never the
// one of $LATEST. The fake rejects any other value with a 412.
func TestQualifiedPermissionsCarryTheRevisionOfThatPolicy(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	lam := newLambda(t, e)
	perms := newPerms(t, e, lam)
	latest := func() string {
		out, err := lam.GetFunction(t.Context(), &lambda.GetFunctionInput{FunctionName: aws.String(fn)})
		if err != nil {
			t.Fatal(err)
		}
		return aws.ToString(out.Configuration.RevisionId)
	}
	// The first statement of a qualified resource has no policy yet: no RevisionId.
	if err := perms.AddPermission(t.Context(), addIn("eb-a", "live")); err != nil {
		t.Fatal(err)
	}
	if e.aws.added[0].RevisionId != nil {
		t.Fatalf("first statement sent RevisionId %q", aws.ToString(e.aws.added[0].RevisionId))
	}
	// The second one carries the revision of the policy (pol-live-1), not $LATEST's.
	if err := perms.AddPermission(t.Context(), addIn("eb-b", "live")); err != nil {
		t.Fatalf("a qualified permission must carry the policy revision: %v", err)
	}
	got := aws.ToString(e.aws.added[1].RevisionId)
	if got != "pol-live-1" || got == latest() {
		t.Fatalf("RevisionId = %q (latest %q)", got, latest())
	}
	if e.aws.sentWith("AddPermission") != 1 {
		t.Fatal("not a single attempt")
	}
	// The guard is right before the call and the revision was read first.
	ev := e.log.get()
	for i, name := range ev {
		if name == "AddPermission" && (ev[i-1] != "guard" || ev[i-2] != "GetPolicy") {
			t.Fatalf("AddPermission is not guard after GetPolicy: %v", ev)
		}
	}
	// RemovePermission reads the policy first and carries its CURRENT revision.
	e.log.mu.Lock()
	e.log.ev = nil
	e.log.mu.Unlock()
	if err := perms.RemovePermission(t.Context(), &lambda.RemovePermissionInput{FunctionName: aws.String(fn), Qualifier: aws.String("live"), StatementId: aws.String("eb-a")}); err != nil {
		t.Fatal(err)
	}
	if got := aws.ToString(e.aws.removedPerms[0].RevisionId); got != "pol-live-2" {
		t.Fatalf("remove RevisionId = %q", got)
	}
	ev = e.log.get()
	for i, name := range ev {
		if name == "RemovePermission" && (ev[i-1] != "guard" || ev[i-2] != "GetPolicy") {
			t.Fatalf("RemovePermission is not guard after GetPolicy: %v", ev)
		}
	}
	if e.aws.sentWith("RemovePermission") != 1 {
		t.Fatal("not a single attempt")
	}
	// A 412 is returned as it is.
	e.aws.failOn = map[string]error{"AddPermission": &smithy.GenericAPIError{Code: "PreconditionFailedException"}}
	if err := perms.AddPermission(t.Context(), addIn("eb-c", "live")); !lambdasteps.IsStaleRevision(err) {
		t.Fatalf("err = %v, want the 412", err)
	}
}

func TestQualifiedRemoveDistinguishesGoneFromRealErrors(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	perms := newPerms(t, e, newLambda(t, e))
	rm := func(sid string) error {
		return perms.RemovePermission(t.Context(), &lambda.RemovePermissionInput{FunctionName: aws.String(fn), Qualifier: aws.String("live"), StatementId: aws.String(sid)})
	}
	if err := rm("eb-x"); !errors.Is(err, triggers.ErrStatementGone) { // no policy at all
		t.Fatalf("no policy: %v", err)
	}
	e.aws.seedRule(fn + "-eb-other")
	if err := rm("eb-x"); !errors.Is(err, triggers.ErrStatementGone) { // no such statement
		t.Fatalf("no statement: %v", err)
	}
	e.aws.failOn = map[string]error{"GetPolicy": &smithy.GenericAPIError{Code: "ServiceException"}}
	if err := rm("eb-x"); err == nil || errors.Is(err, triggers.ErrStatementGone) {
		t.Fatalf("a failed read must not look like gone: %v", err)
	}
}

// Without a Qualifier the permission goes through X7 (Observe, the $LATEST
// revision); a NotFound from that read is NOT "the statement is gone".
func TestUnqualifiedPermissionsUseX7AndItsNotFoundIsARealError(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	lam := newLambda(t, e)
	perms := newPerms(t, e, lam)
	out, _ := lam.GetFunction(t.Context(), &lambda.GetFunctionInput{FunctionName: aws.String(fn)})
	if err := perms.AddPermission(t.Context(), addIn("eb-u", "")); err != nil {
		t.Fatal(err)
	}
	if got := aws.ToString(e.aws.added[0].RevisionId); got != aws.ToString(out.Configuration.RevisionId) {
		t.Fatalf("RevisionId = %q, want the function's %q", got, aws.ToString(out.Configuration.RevisionId))
	}
	err := perms.RemovePermission(t.Context(), &lambda.RemovePermissionInput{FunctionName: aws.String("no-such-function"), StatementId: aws.String("eb-u")})
	if err == nil || errors.Is(err, triggers.ErrStatementGone) {
		t.Fatalf("err = %v, want a real error from the read of the function", err)
	}
}

// ResourceConflict means "the statement is there" only after reading the policy.
func TestAConflictIsSuccessOnlyIfTheStatementIsThere(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	// Lambda says conflict (an update in progress) and the statement is NOT there.
	e.aws.failAlways = map[string]error{"AddPermission": &lambdatypes.ResourceConflictException{Message: aws.String("update in progress")}}
	in := inputWith(events()[1:2]) // one schedule rule
	_, err := e.steps(e.engine()).Sync(t.Context(), in)
	if err == nil {
		t.Fatal("a conflict without the statement was taken as success")
	}
	if len(e.aws.statements) != 0 {
		t.Fatal("the statement should not exist")
	}
	// And with the statement already there it is success.
	e2 := newEnv(t)
	e2.aws.seedRule(fn + "-schedule-nightly")
	if _, err := e2.steps(e2.engine()).Sync(t.Context(), in); err != nil {
		t.Fatal(err)
	}
}

// NotFound on a delete means it is already gone: the rest goes on.
func TestRemoveStaleToleratesNotFoundOnEveryDelete(t *testing.T) {
	t.Parallel()
	notFound := func() error { return &ebtypes.ResourceNotFoundException{Message: aws.String("gone")} }
	lamNotFound := func() error { return &lambdatypes.ResourceNotFoundException{Message: aws.String("gone")} }
	for name, err := range map[string]func() error{
		"RemoveTargets": notFound, "DeleteRule": notFound, "DeleteEventSourceMapping": lamNotFound, "RemovePermission": lamNotFound,
	} {
		t.Run(name, func(t *testing.T) {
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
			e.aws.failOn = map[string]error{name: err()}
			if _, err := s.RemoveStale(t.Context(), in); err != nil {
				t.Fatalf("a NotFound on %s must be taken as already done: %v", name, err)
			}
			if e.aws.count(name) == 0 {
				t.Fatalf("%s was never called", name)
			}
		})
	}
}

func TestAnUnknownEventTypeIsRefusedBeforeAnyMutation(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.aws.seedMapping("arn:aws:sqs:us-east-1:123456789012:old", 10)
	en := e.engine()
	in := inputWith([]map[string]any{{"sqs": map[string]any{"arn": queue}}, {"websocket": map[string]any{"x": 1}}})
	for _, f := range []func() error{
		func() error { _, err := e.steps(en).Sync(t.Context(), in); return err },
		func() error { _, err := e.steps(en).RemoveStale(t.Context(), in); return err },
	} {
		if err := f(); !errors.Is(err, triggers.ErrInvalidInput) {
			t.Fatalf("err = %v", err)
		}
	}
	if len(e.aws.calls) != 0 || len(e.ledger()) != 0 {
		t.Fatalf("something was called or written: %v", e.aws.calls)
	}
}

// httpApi events are the function's routes, not triggers: skipped. A function
// with only those does nothing (no step, no deletion of its mappings).
func TestHTTPEventsAreSkippedAndAloneDoNothing(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.aws.seedMapping(queue, 10)
	only := inputWith([]map[string]any{{"httpApi": map[string]any{"path": "/x", "method": "GET"}}})
	res, err := e.steps(e.engine()).Sync(t.Context(), only)
	if err != nil || res.Seq != 0 || len(e.ledger()) != 0 || len(e.aws.calls) != 0 {
		t.Fatalf("res = %+v, err = %v, calls = %v", res, err, e.aws.calls)
	}
	mixed := inputWith(append(sqsFull(), only.Events...))
	if _, err := e.steps(e.engine()).Sync(t.Context(), mixed); err != nil {
		t.Fatal(err)
	}
}
