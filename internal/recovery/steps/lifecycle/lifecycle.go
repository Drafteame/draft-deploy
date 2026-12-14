// Package lifecycle holds the steps that create and delete Lambda functions
// (X5): CREATE_FUNCTION and DELETE_FUNCTION. Both run through the step engine
// (internal/recovery/engine), so each one is recorded as INTENT before the call
// and closed after it.
//
// # Create
//
// CREATE_FUNCTION creates the function from the package in S3 (bucket, key and
// the object VersionId P2 recorded) with Publish=false, and waits until Lambda
// reports it Active. It does not publish a version nor create the alias: the
// planner (L2) orders PUBLISH_VERSION, PREFLIGHT and UPDATE_ALIAS right after it,
// and tags, concurrency and asynchronous invocation are the out-of-version steps
// (X4). A repeated create never duplicates: Lambda answers a conflict and the
// verify finds the function as asked.
//
// The ledger (DynamoDB) gets the function name, the settings and DIGESTS of the
// code and the environment; the value of an environment variable (it may be a
// resolved secret) is never written to the ledger, to the result or to telemetry.
//
// # Delete
//
// DELETE_FUNCTION is the only step that cannot be undone. It runs in one of two
// modes:
//
//   - DeleteAfterValidation: a function that left the package. L2 plans it last,
//     after VALIDATE_SERVICE. Before writing anything the step reads the ledger
//     and refuses (ErrValidationPending) unless the validation of the whole
//     service is CONFIRMED, every step before it is CONFIRMED and nothing but
//     other deletes (or a takeover) follows it. Nothing is written and AWS is not
//     called when it refuses.
//   - DeleteCreated: the rollback of a deploy that created the function. It
//     requires a CONFIRMED CREATE_FUNCTION of that function in the operation
//     that created it (ErrNotCreatedByOperation otherwise), so a rollback can
//     never delete a function that existed before the deploy. It may run after a
//     FAILED step (Spec.AfterFailed), because it IS the rollback; the forward
//     mode never does.
//
// Inside the step, right after the engine's lease guard, the state is read from
// AWS before deleting (rule: an irreversible step is verified against AWS): a
// function that is already gone is confirmed without a call; one with an alias
// other than the managed one, a weighted alias (a rollout in course) or, in the
// forward mode, an event source mapping is refused (ErrDeleteProtected, a
// definite FAILED step). The delete never carries a qualifier (a qualifier
// deletes one version only). If the listings the protection needs are not wired
// the step fails closed (ErrInvalidInput).
//
// # Conventions other tasks must keep
//
// VALIDATE_SERVICE CONFIRMED means the validation passed, and there is one per
// service. The forward delete reads Step.Result: only {"healthcheck":"passed"}
// counts. A CONFIRMED validation that was skipped ({"healthcheck":"skipped"}, X6
// with Health.Enabled=false) or has no such field is "not validated" and the
// delete is refused (ErrValidationPending). Contract request: X6 must keep
// writing that result.
//
// VerifyCreate is the canonical verifier of CREATE_FUNCTION and is strict: the
// function must exist, be Active and carry the asked code and configuration. A
// function that exists with anything else (or in the Failed state) is "not
// applied". R3, R4 and G1 must always wire VerifyCreate in Resolve for
// CREATE_FUNCTION (not a laxer "exists" check from X2), because the rollback
// DELETES what is recorded CONFIRMED: only a function that is exactly ours may
// reach that state.
//
// A function that Lambda created in the Failed state leaves the step FAILED and
// the rollback does not delete it (the step is not CONFIRMED): it stays orphaned
// until a person intervenes. A successful retry of a FAILED step leaves the
// ledger "dirty" (a FAILED row stays forever), which blocks the forward delete of
// that operation. That is the safe side: such an operation is resolved by
// rollback or adopt.
//
// If the lease guard refuses inside the delete, no AWS call is made, but the
// engine cannot leave the step INTENT for an error it does not own: the step is
// closed UNKNOWN or FAILED (verify finds the function still there). Contract
// request: an exported engine type to mark "guard refused" so the step stays INTENT.
//
// The Lambda client that mutates should be built with RetryMaxAttempts=1 (see
// the engine documentation): the engine retries throttling and conflicts itself
// and, with Verify, reads AWS before closing.
package lifecycle

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/lambda"

	"github.com/Drafteame/draft-deploy/internal/recovery/awsapi"
	"github.com/Drafteame/draft-deploy/internal/recovery/engine"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry"
)

// Errors of the lifecycle steps; distinguish them with errors.Is.
var (
	// ErrInvalidInput: the input or the wiring is not valid. Nothing was written.
	ErrInvalidInput = errors.New("lifecycle: invalid input")
	// ErrValidationPending: a forward delete was asked before the validation of
	// the service is CONFIRMED (or after something that is not a delete). Nothing
	// was written and AWS was not called.
	ErrValidationPending = errors.New("lifecycle: the service is not validated yet")
	// ErrLedgerNotClean: the ledger has a step that is not CONFIRMED, so a
	// forward delete is refused.
	ErrLedgerNotClean = errors.New("lifecycle: the ledger has a step that is not confirmed")
	// ErrNotCreatedByOperation: a rollback delete of a function the operation
	// did not create.
	ErrNotCreatedByOperation = errors.New("lifecycle: the function was not created by that operation")
	// ErrDeleteProtected: AWS state forbids the delete (an alias, a rollout or a
	// trigger the deploy does not own). The step is FAILED.
	ErrDeleteProtected = errors.New("lifecycle: the function is protected")
	// ErrCreateFailed: Lambda created the function in the Failed state. The step
	// is FAILED.
	ErrCreateFailed = errors.New("lifecycle: the function was created in a failed state")
)

func init() {
	telemetry.RegisterClassifier(func(err error) (string, bool) {
		for _, e := range []error{ErrInvalidInput, ErrValidationPending, ErrLedgerNotClean, ErrNotCreatedByOperation, ErrDeleteProtected, ErrCreateFailed} {
			if errors.Is(err, e) {
				return telemetry.ClassValidation, true
			}
		}
		return "", false
	})
}

// Runner is the engine (*engine.Engine).
type Runner interface {
	Run(ctx context.Context, spec engine.Spec) (engine.Result, error)
}

// LambdaAPI is the part of Lambda the steps use.
type LambdaAPI interface {
	GetFunction(ctx context.Context, in *lambda.GetFunctionInput, opts ...func(*lambda.Options)) (*lambda.GetFunctionOutput, error)
	CreateFunction(ctx context.Context, in *lambda.CreateFunctionInput, opts ...func(*lambda.Options)) (*lambda.CreateFunctionOutput, error)
	DeleteFunction(ctx context.Context, in *lambda.DeleteFunctionInput, opts ...func(*lambda.Options)) (*lambda.DeleteFunctionOutput, error)
}

// TriggerLister lists the event source mappings of a function. It is not in
// awsapi yet (contract request in the X5 report); *lambda.Client satisfies it.
type TriggerLister interface {
	ListEventSourceMappings(ctx context.Context, in *lambda.ListEventSourceMappingsInput, opts ...func(*lambda.Options)) (*lambda.ListEventSourceMappingsOutput, error)
}

// Steps runs the create and delete steps of ONE operation.
type Steps struct {
	Engine Runner
	// Ledger reads the steps of operations (*store.Store); PK and OpID are the
	// partition of the service and the operation the engine records into.
	Ledger engine.StepReader
	PK     string
	OpID   string

	Lambda LambdaAPI
	// Guard is rule 5 for the delete: the caller (G1) passes lease.Guard. It runs
	// IMMEDIATELY before DeleteFunction, after the reads of AWS and with no I/O in
	// between. Required by DeleteFunction (nil is ErrInvalidInput).
	Guard func() error
	// StrongGuard is Lease.GuardStrong (DEV-898): the guard plus a consistent read of STATE. DeleteFunction runs it
	// instead of Guard when it is set (nil keeps Guard alone).
	StrongGuard func(context.Context) error
	Aliases     awsapi.LambdaAliasLister // required by delete
	Triggers    TriggerLister            // required by the forward delete

	Clock        engine.Clock  // default engine.RealClock
	PollInterval time.Duration // default 2s: wait for Active
	MaxWait      time.Duration // default 5m
}

const (
	defaultPoll    = 2 * time.Second
	defaultMaxWait = 5 * time.Minute
)

func (s *Steps) clock() engine.Clock {
	if s.Clock == nil {
		return engine.RealClock{}
	}
	return s.Clock
}

func (s *Steps) poll() time.Duration {
	if s.PollInterval <= 0 {
		return defaultPoll
	}
	return s.PollInterval
}

func (s *Steps) maxWait() time.Duration {
	if s.MaxWait <= 0 {
		return defaultMaxWait
	}
	return s.MaxWait
}

func (s *Steps) check() error {
	if s.Engine == nil || s.Ledger == nil || s.Lambda == nil || s.PK == "" || s.OpID == "" {
		return fmt.Errorf("%w: engine, ledger, lambda client, partition and operation are required", ErrInvalidInput)
	}
	return nil
}

// functionName is a bare Lambda function name: no ARN, no qualifier. A name with
// a qualifier would delete one version, or point at an alias.
var functionName = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

func validName(n string) error {
	if !functionName.MatchString(n) {
		return fmt.Errorf("%w: %q is not a bare function name", ErrInvalidInput, n)
	}
	return nil
}
