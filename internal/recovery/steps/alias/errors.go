package alias

import (
	"errors"
	"fmt"
	"time"

	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry"
)

// Errors of the alias and validation steps; distinguish them with errors.Is.
var (
	// ErrHealthcheck: the healthcheck failed (the function answered with an error
	// or a non-2xx status, or the invocation itself failed). The step is FAILED.
	ErrHealthcheck = errors.New("alias: healthcheck failed")
	// ErrValidation: the validation decided "roll back": the error rate passed the
	// threshold, or CloudWatch could not be read in the middle of a deploy.
	ErrValidation = errors.New("alias: validation failed")
	// ErrBaselineUnavailable: CloudWatch could not be read before publishing, so
	// low and high traffic cannot be told apart. Nothing was changed.
	ErrBaselineUnavailable = errors.New("alias: cannot read the baseline traffic from CloudWatch")
	// ErrHealthcheckRequired: low traffic needs a healthcheck and the service has
	// none. Nothing was changed.
	ErrHealthcheckRequired = errors.New("alias: low-traffic rollout requires a healthcheck before publishing")
	// ErrSplitTraffic: the alias is already split between two versions; resolve
	// it before deploying.
	ErrSplitTraffic = errors.New("alias: alias has split traffic; resolve it before deploying")
	// ErrNotCleared: moving the alias to a version needs a PREFLIGHT step
	// CONFIRMED for that very version (the healthcheck passed) in the ledger.
	ErrNotCleared = errors.New("alias: no passed healthcheck in the ledger for this version")
	// ErrVersionMismatch: the target version does not exist or is not the desired one.
	ErrVersionMismatch = errors.New("alias: target version is not the desired one")
	// ErrAliasDrift: the alias points to a version that is neither the expected
	// origin nor the target: somebody else moved it.
	ErrAliasDrift = errors.New("alias: alias points to an unexpected version")
	// ErrInvalidMove: the Move or Params is malformed.
	ErrInvalidMove = errors.New("alias: invalid move")
)

// HealthcheckError is a failed healthcheck. It never carries the body of the
// function response (it may hold secrets): only the kind of failure.
type HealthcheckError struct {
	Function  string
	Qualifier string
	Reason    string // "function error Unhandled", "HTTP status 500", ...
	Cause     error  // the invocation error, when there was no response
	// Status is the HTTP status that failed the HTTP rule (RequireHTTPStatus); 0 when the failure is not that
	// rule (a function error, an invocation that failed, a response that is not an HTTP response).
	Status int
	// NotHTTP: the response was not an HTTP response (the other half of the HTTP rule).
	NotHTTP bool
	// StatusRule: the status rule failed (a payload with no statusCode reads as status 0, so Status alone cannot say it).
	StatusRule bool
	// LiveVersion is the version the alias keeps serving when the failure is a preflight (the new version never got traffic); set by
	// the executor, empty otherwise.
	LiveVersion string
	// Percent is the share of traffic the new version had when its healthcheck failed (a rollback); set by the executor.
	Percent int
}

// HTTPRule says that the answer was judged only by the HTTP rule (status or shape): the function ran and answered.
func (e *HealthcheckError) HTTPRule() bool { return e.StatusRule || e.Status != 0 || e.NotHTTP }

func (e *HealthcheckError) Error() string {
	s := fmt.Sprintf("%v: %s:%s: %s", ErrHealthcheck, e.Function, e.Qualifier, e.Reason)
	if e.Cause != nil {
		s += ": " + e.Cause.Error()
	}
	return s
}

// Unwrap exposes ErrHealthcheck and the cause.
func (e *HealthcheckError) Unwrap() []error {
	if e.Cause == nil {
		return []error{ErrHealthcheck}
	}
	return []error{ErrHealthcheck, e.Cause}
}

// ValidationKind says why a validation decided to roll back: what the outcome catalog reports.
type ValidationKind string

// Kinds of a ValidationError.
const (
	// ValidationErrors: the new version had errors (any, with low traffic; above the threshold, with traffic).
	ValidationErrors ValidationKind = "errors"
	// ValidationNoData: a function with traffic whose new version showed no invocation datapoint.
	ValidationNoData ValidationKind = "no_data"
	// ValidationCloudWatch: CloudWatch could not be read, and real traffic is not approved blind.
	ValidationCloudWatch ValidationKind = "cloudwatch"
	// ValidationInconclusive: datapoints arrived but fewer invocations than the minimum.
	ValidationInconclusive ValidationKind = "inconclusive"
)

// ValidationError is a "roll back" decision.
type ValidationError struct {
	Function string
	Version  string
	Reason   string
	Kind     ValidationKind
	Cause    error // CloudWatch error, when that is the reason
	// ErrorRate and Threshold are the measured error rate and the policy it exceeded (fractions), when the rate decided.
	ErrorRate, Threshold float64
	// LiveVersion is the version the alias serves again after the rollback and Percent the share of traffic the new version had
	// when it failed; set by the executor, empty/zero otherwise.
	LiveVersion string
	Percent     int
	// Waited is how long the final hold lasted when the rollback is for no data, and WaitKind what it was ("grace" or "bake").
	Waited   time.Duration
	WaitKind string
}

func (e *ValidationError) Error() string {
	s := fmt.Sprintf("%v: %s v%s: %s", ErrValidation, e.Function, e.Version, e.Reason)
	if e.Cause != nil {
		s += ": " + e.Cause.Error()
	}
	return s
}

// Unwrap exposes ErrValidation and the cause.
func (e *ValidationError) Unwrap() []error {
	if e.Cause == nil {
		return []error{ErrValidation}
	}
	return []error{ErrValidation, e.Cause}
}

func init() {
	// The class decides what the engine does with a failed call: a definite
	// rejection (validation, permission, not found) closes the step FAILED; an
	// unclassified error would leave it UNKNOWN. A healthcheck or a validation that
	// says "no" is a definite answer, never an ambiguous one.
	telemetry.RegisterClassifier(func(err error) (string, bool) {
		var hc *HealthcheckError
		if errors.As(err, &hc) && hc.Cause != nil {
			switch c := telemetry.ClassifyError(hc.Cause); c {
			case telemetry.ClassPermission, telemetry.ClassNotFound:
				return c, true
			}
			return telemetry.ClassValidation, true
		}
		for _, target := range []error{ErrBaselineUnavailable, ErrHealthcheck, ErrValidation, ErrHealthcheckRequired, ErrSplitTraffic, ErrNotCleared,
			ErrVersionMismatch, ErrAliasDrift, ErrInvalidMove} {
			if errors.Is(err, target) {
				return telemetry.ClassValidation, true
			}
		}
		return "", false
	})
}
