package telemetry

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"runtime"
	"strings"
	"sync"
	"unicode/utf8"

	ddbtypes "github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"github.com/aws/smithy-go"
	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"
)

// Limits of what SetError writes. error.message is the only place where an
// error text (which can carry data) may go, so it is bounded.
const (
	MaxErrorMessageBytes = 1024
	MaxErrorStackBytes   = 4096
	stackCaptureBytes    = 8 * 1024
)

func sprint(v any) string { return fmt.Sprint(v) }

// truncate cuts s to at most max bytes without splitting a rune, marking the cut.
func truncate(s string, limit int) string {
	const mark = "…[truncated]"
	if len(s) <= limit {
		return s
	}
	cut := limit - len(mark)
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + mark
}

// SetError marks span as failed following the Datadog convention of the api
// repo (oteltracer.SetError): status Error and the attributes error.message,
// error.type (the Go type, %T) and error.stack, plus error.class. It never
// uses span.RecordError: Datadog does not show the exception event in the
// Errors tab and it would duplicate the stack.
//
// Differences, on purpose: the message and the stack are truncated; the status
// description is the error class, not the message, so the error text lives only
// in error.message; the first error of a span wins (a later one does not
// replace the message, type or stack). A canceled context is recorded like any
// other error on the deploy span (status Error, error.class=canceled, message and
// stack): a deploy cut by SIGTERM or a runner timeout in the middle of a step IS a
// failure to look at (the operation blocks), so it shows in Datadog's Errors tab.
// The exception is a run stopped from outside at a clean cut (nothing half done,
// operation open, reservation released): its caller ends the deploy span with no
// error (run.Session.Finish) and deploy.outcome=interrupted is the signal, so a
// tidy cancel does not pollute the failure rate or the alerts. For the same reason
// no span BELOW the deploy span is marked by a cancellation alone (the step, the
// stage or the phase that was cut): the deploy span decides. The deploy
// result is G1's deploy.outcome, set separately.
//
// The error text is the only value that may carry data of AWS: never copy it
// to another attribute.
func SetError(span trace.Span, err error) {
	if err == nil || span == nil || !span.IsRecording() {
		return
	}
	defer func() { _ = recover() }()
	if ro, ok := span.(sdktrace.ReadOnlySpan); ok && ro.Status().Code == codes.Error {
		return
	}
	class := ClassifyError(err)
	if ro, ok := span.(sdktrace.ReadOnlySpan); ok && class == ClassCanceled && ro.Name() != SpanRun.String() {
		// A step, a phase or a stage cut by a cancellation is not marked: whether the stop was a failure is the verdict of the run
		// (the deploy span), which a clean interrupt ends without error and a dirty cut, a rollback or a failure end with one.
		return
	}
	kv := collect([]Attributer{
		rawStr(AttrErrorMessage, truncate(err.Error(), MaxErrorMessageBytes)),
		str(AttrErrorType, fmt.Sprintf("%T", err)),
		ErrorClass(class),
	})
	span.SetAttributes(append(kv, rawStr(AttrErrorStack, truncate(captureStack(), MaxErrorStackBytes)).kv)...)
	span.SetStatus(codes.Error, class)
}

func captureStack() string {
	buf := make([]byte, stackCaptureBytes)
	return string(buf[:runtime.Stack(buf, false)])
}

// Classifiers added by other packages (the store registers its sentinels).
var (
	regMu         sync.RWMutex
	classifiers   []func(error) (string, bool)
	lostSentinels []error
)

// RegisterClassifier adds a classifier consulted before the built-in rules.
// It exists so a package that telemetry cannot import (the store, its sentinel
// errors) teaches the classification without an import cycle: register in an
// init function, with errors.Is on the package's own sentinels. A result
// outside the closed enum is ignored. Safe for concurrent use.
func RegisterClassifier(f func(error) (class string, ok bool)) {
	regMu.Lock()
	defer regMu.Unlock()
	classifiers = append(classifiers, f)
}

// RegisterLostResponse registers sentinel errors (matched with errors.Is) that
// mean "the request may or may not have been applied": class lost_response.
func RegisterLostResponse(sentinels ...error) {
	regMu.Lock()
	defer regMu.Unlock()
	lostSentinels = append(lostSentinels, sentinels...)
}

var codeClass = map[string]string{}

func init() {
	add := func(class string, codes ...string) {
		for _, c := range codes {
			codeClass[c] = class
		}
	}
	add(ClassThrottle, "ThrottlingException", "Throttling", "ThrottledException", "TooManyRequestsException",
		"ProvisionedThroughputExceededException", "RequestLimitExceeded", "SlowDown", "RequestThrottled",
		"RequestThrottledException", "ThrottlingError", "EC2ThrottledException")
	add(ClassTimeout, "RequestTimeout", "RequestTimeoutException", "RequestTimedOut", "TimeoutError")
	add(ClassServer5xx, "InternalServerError", "InternalFailure", "InternalError", "ServiceUnavailable",
		"ServiceUnavailableException", "ServiceException", "ServerError")
	add(ClassConditionalFailed, "ConditionalCheckFailedException")
	add(ClassValidation, "ValidationException", "ValidationError", "InvalidParameterValueException",
		"InvalidParameterException", "InvalidParameterCombinationException", "InvalidRequestContentException",
		"InvalidArgument", "MalformedPolicyDocument", "MissingParameter")
	add(ClassPermission, "AccessDenied", "AccessDeniedException", "UnauthorizedException", "UnauthorizedOperation",
		"ExpiredToken", "ExpiredTokenException", "UnrecognizedClientException", "InvalidClientTokenId",
		"InvalidAccessKeyId", "SignatureDoesNotMatch", "NotAuthorized", "AuthFailure", "Forbidden")
	add(ClassNotFound, "ResourceNotFoundException", "NoSuchKey", "NotFound", "NoSuchBucket", "NoSuchVersion",
		"NoSuchEntity")
	add(ClassConflict, "ResourceConflictException", "PreconditionFailedException", "PreconditionFailed",
		"IdempotentParameterMismatch", "IdempotentParameterMismatchException", "TransactionInProgressException", "TransactionConflictException", "TransactionConflict",
		"ResourceInUseException", "ConcurrentModification", "OperationAborted")
}

type httpStatuser interface{ HTTPStatusCode() int }

// ClassifyError maps an error to the closed enum of error.class. Known AWS
// errors (by API error code, by HTTP status, or by DynamoDB transaction
// cancellation reasons) get their class; everything else is "unknown". It
// returns "" for a nil error.
//
// Order: context cancellation; classifiers registered by other packages and
// lost-response sentinels; DynamoDB transaction reasons; API error code; HTTP
// status; timeouts; unknown.
func ClassifyError(err error) string {
	if err == nil {
		return ""
	}
	if errors.Is(err, context.Canceled) {
		return ClassCanceled
	}
	var cancel *smithy.CanceledError
	if errors.As(err, &cancel) {
		return ClassCanceled
	}
	if c, ok := classifyRegistered(err); ok {
		return c
	}
	if c, ok := classifyTransaction(err); ok {
		return c
	}
	var api smithy.APIError
	if errors.As(err, &api) {
		if c, ok := codeClass[api.ErrorCode()]; ok {
			return c
		}
		if strings.HasPrefix(api.ErrorCode(), "AccessDenied") {
			return ClassPermission
		}
	}
	var hs httpStatuser
	if errors.As(err, &hs) {
		if c, ok := classifyStatus(hs.HTTPStatusCode()); ok {
			return c
		}
	}
	var ne net.Error
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, os.ErrDeadlineExceeded) || (errors.As(err, &ne) && ne.Timeout()) {
		return ClassTimeout
	}
	return ClassUnknown
}

func classifyRegistered(err error) (string, bool) {
	regMu.RLock()
	fs, lost := classifiers, lostSentinels
	regMu.RUnlock()
	for _, s := range lost {
		if errors.Is(err, s) {
			return ClassLostResponse, true
		}
	}
	for _, f := range fs {
		if c, ok := f(err); ok && IsClass(c) {
			return c, true
		}
	}
	return "", false
}

func classifyStatus(code int) (string, bool) {
	switch {
	case code >= 500:
		return ClassServer5xx, true
	case code == 429:
		return ClassThrottle, true
	case code == 408:
		return ClassTimeout, true
	case code == 401 || code == 403:
		return ClassPermission, true
	case code == 404:
		return ClassNotFound, true
	case code == 409 || code == 412:
		return ClassConflict, true
	case code == 400:
		return ClassValidation, true
	}
	return "", false
}

// classifyTransaction reads the cancellation reasons of a DynamoDB
// transaction: a failed condition wins, then conflict, then throttling.
func classifyTransaction(err error) (string, bool) {
	var tc *ddbtypes.TransactionCanceledException
	if !errors.As(err, &tc) {
		return "", false
	}
	var cond, conflict, throttle, validation bool
	for _, r := range tc.CancellationReasons {
		switch deref(r.Code) {
		case "ConditionalCheckFailed":
			cond = true
		case "TransactionConflict":
			conflict = true
		case "ThrottlingError", "ProvisionedThroughputExceeded":
			throttle = true
		case "ValidationError":
			validation = true
		}
	}
	switch {
	case cond:
		return ClassConditionalFailed, true
	case conflict:
		return ClassConflict, true
	case throttle:
		return ClassThrottle, true
	case validation:
		return ClassValidation, true
	}
	return ClassUnknown, true
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}
