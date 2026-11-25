package telemetry_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws/retry"
	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	ddbtypes "github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	lambdatypes "github.com/aws/aws-sdk-go-v2/service/lambda/types"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"
	smithyhttp "github.com/aws/smithy-go/transport/http"

	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry"
)

type classifyCase struct {
	name string
	err  error
	want string
}

func code(c string) error { return &smithy.GenericAPIError{Code: c, Message: "m"} }

func httpErr(status int) error {
	return &awshttp.ResponseError{
		ResponseError: &smithyhttp.ResponseError{
			Response: &smithyhttp.Response{Response: &http.Response{StatusCode: status}},
			Err:      errors.New("boom"),
		},
		RequestID: "r",
	}
}

func errThrottle() error { return &lambdatypes.TooManyRequestsException{Message: ptr("slow")} }

func ptr[T any](v T) *T { return &v }

type timeoutErr struct{}

func (timeoutErr) Error() string   { return "i/o timeout" }
func (timeoutErr) Timeout() bool   { return true }
func (timeoutErr) Temporary() bool { return true }

func classifyCases() []classifyCase {
	txn := func(codes ...string) error {
		e := &ddbtypes.TransactionCanceledException{}
		for _, c := range codes {
			e.CancellationReasons = append(e.CancellationReasons, ddbtypes.CancellationReason{Code: ptr(c)})
		}
		return e
	}
	return []classifyCase{
		{"lambda too many requests", errThrottle(), telemetry.ClassThrottle},
		{"throttling code", code("ThrottlingException"), telemetry.ClassThrottle},
		{"dynamodb throughput", &ddbtypes.ProvisionedThroughputExceededException{}, telemetry.ClassThrottle},
		{"request limit", code("RequestLimitExceeded"), telemetry.ClassThrottle},
		{"s3 slowdown", code("SlowDown"), telemetry.ClassThrottle},
		{"http 429", httpErr(429), telemetry.ClassThrottle},
		{"wrapped throttle", fmt.Errorf("op: %w", fmt.Errorf("again: %w", errThrottle())), telemetry.ClassThrottle},
		{"max attempts wraps throttle", &retry.MaxAttemptsError{Attempt: 3, Err: errThrottle()}, telemetry.ClassThrottle},
		{"deadline exceeded", context.DeadlineExceeded, telemetry.ClassTimeout},
		{"os deadline", os.ErrDeadlineExceeded, telemetry.ClassTimeout},
		{"net timeout", timeoutErr{}, telemetry.ClassTimeout},
		{"http 408", httpErr(408), telemetry.ClassTimeout},
		{"http 503", httpErr(503), telemetry.ClassServer5xx},
		{"lambda service exception", &lambdatypes.ServiceException{}, telemetry.ClassServer5xx},
		{"dynamodb internal", &ddbtypes.InternalServerError{}, telemetry.ClassServer5xx},
		{"ddb conditional", &ddbtypes.ConditionalCheckFailedException{}, telemetry.ClassConditionalFailed},
		{"txn conditional", txn("None", "ConditionalCheckFailed"), telemetry.ClassConditionalFailed},
		{"txn conflict", txn("None", "TransactionConflict"), telemetry.ClassConflict},
		{"txn conditional beats conflict", txn("TransactionConflict", "ConditionalCheckFailed"), telemetry.ClassConditionalFailed},
		{"txn conflict beats throttle", txn("ThrottlingError", "TransactionConflict"), telemetry.ClassConflict},
		{"txn throttled", txn("ThrottlingError"), telemetry.ClassThrottle},
		{"txn validation", txn("ValidationError"), telemetry.ClassValidation},
		{"txn without reasons", txn(), telemetry.ClassUnknown},
		{"validation", code("ValidationException"), telemetry.ClassValidation},
		{"lambda invalid param", &lambdatypes.InvalidParameterValueException{}, telemetry.ClassValidation},
		{"http 400", httpErr(400), telemetry.ClassValidation},
		{"access denied", code("AccessDeniedException"), telemetry.ClassPermission},
		{"access denied variant", code("AccessDeniedFoo"), telemetry.ClassPermission},
		{"expired token", code("ExpiredToken"), telemetry.ClassPermission},
		{"http 403", httpErr(403), telemetry.ClassPermission},
		{"lambda not found", &lambdatypes.ResourceNotFoundException{}, telemetry.ClassNotFound},
		{"s3 no such key", &s3types.NoSuchKey{}, telemetry.ClassNotFound},
		{"s3 not found", &s3types.NotFound{}, telemetry.ClassNotFound},
		{"http 404", httpErr(404), telemetry.ClassNotFound},
		{"lambda resource conflict", &lambdatypes.ResourceConflictException{}, telemetry.ClassConflict},
		{"precondition failed", &lambdatypes.PreconditionFailedException{}, telemetry.ClassConflict},
		{"idempotent mismatch", &ddbtypes.IdempotentParameterMismatchException{}, telemetry.ClassConflict},
		{"transaction conflict", &ddbtypes.TransactionConflictException{}, telemetry.ClassConflict},
		{"canceled", context.Canceled, telemetry.ClassCanceled},
		{"wrapped canceled", fmt.Errorf("x: %w", context.Canceled), telemetry.ClassCanceled},
		{"smithy canceled", &smithy.CanceledError{Err: errors.New("c")}, telemetry.ClassCanceled},
		{"plain error", errors.New("who knows"), telemetry.ClassUnknown},
		{"unknown aws code", code("SomethingNew"), telemetry.ClassUnknown},
		{"unknown http 418", httpErr(418), telemetry.ClassUnknown},
	}
}

type lostSentinel struct{}

func (lostSentinel) Error() string { return "lost response" }

type storeConflict struct{}

func (storeConflict) Error() string { return "store: lease lost" }

func TestRegisteredSentinelsAreClassified(t *testing.T) {
	t.Parallel()
	// Registrations are process-wide: use types no other test returns.
	telemetry.RegisterLostResponse(lostSentinel{})
	telemetry.RegisterClassifier(func(err error) (string, bool) {
		if errors.Is(err, storeConflict{}) {
			return telemetry.ClassConflict, true
		}
		return "not-in-the-enum", errors.Is(err, errBogus)
	})
	if got := telemetry.ClassifyError(fmt.Errorf("w: %w", lostSentinel{})); got != telemetry.ClassLostResponse {
		t.Fatalf("lost sentinel = %q", got)
	}
	if got := telemetry.ClassifyError(fmt.Errorf("w: %w", storeConflict{})); got != telemetry.ClassConflict {
		t.Fatalf("registered classifier = %q", got)
	}
	// A classifier answering outside the enum is ignored.
	if got := telemetry.ClassifyError(errBogus); got != telemetry.ClassUnknown {
		t.Fatalf("out-of-enum answer must be ignored, got %q", got)
	}
}

var errBogus = errors.New("bogus")
