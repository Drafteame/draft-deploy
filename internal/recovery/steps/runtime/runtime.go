// Package runtime has the steps for the Lambda fields that live outside the
// published version (X4): reserved concurrency, provisioned concurrency,
// asynchronous invocation config and tags. SnapStart travels inside the version
// and belongs to X3.
//
// Each constructor returns an engine.Spec of kind UPDATE_UNPUBLISHED_FIELD with
// its Desired (canonical JSON), its Call and its Verify:
//
//   - Call applies the field. It is safe to repeat (the engine repeats it after
//     throttling or a busy function): every call states the full target value, and
//     removing something that is already gone is success.
//   - Verify reads AWS and says whether the field already has the requested
//     value. The engine uses it right after an ambiguous result, and resume (X2,
//     G1) can pass it to engine.Resolve.
//
// The same constructors serve the forward deploy and the rollback: a rollback
// step is the same step with the previous value as target (the baseline value;
// for reserved concurrency, ReservedRollbackTarget). The CALLER decides the
// direction and must set Spec.AfterFailed only on rollback steps (X1 review).
//
// # Where each field goes
//
//   - Reserved concurrency: the function (it has no qualifier).
//   - Provisioned concurrency: the ALIAS, never $LATEST. Lambda refuses $LATEST
//     and an unqualified function; the alias is the one that takes traffic.
//     The step waits until AWS reports READY. FAILED, or not READY inside
//     PollTimeout, closes the step FAILED (rolls back, SPEC), never UNKNOWN:
//     the request was accepted, so there is nothing to resolve.
//   - Asynchronous invocation: the alias (draft-deploy writes it there; observe
//     reads only that one).
//   - Tags: the function (unqualified function ARN).
//
// # AWS clients
//
// These calls mutate, so the Lambda client given to Steps should be built with
// an SDK retry limit of 1 (X1 review): the engine does the retrying and records
// it; a hidden retry inside the SDK could apply a change and then report a
// conflict or a throttle. Every Spec has a Verify so the engine can read AWS
// before closing a step after a "rejected" that might have been applied.
//
// # Lease
//
// The engine runs Lease.Guard right before Call. The polling reads of the
// provisioned wait do not mutate and take no guard; the context the engine gives
// is the one G1 cancels when the lease cannot be renewed.
package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/lambda"
	"github.com/aws/aws-sdk-go-v2/service/lambda/types"

	"github.com/Drafteame/draft-deploy/internal/recovery/awsapi"
	"github.com/Drafteame/draft-deploy/internal/recovery/engine"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry"
)

// Keys of the asynchronous invocation config. They are the keys observe (L1)
// writes in FunctionSnapshot.AsyncInvoke, so a baseline value can be passed to
// AsyncInvoke as it is.
const (
	AsyncMaxRetryAttempts   = "maxRetryAttempts"
	AsyncMaxEventAgeSeconds = "maxEventAgeSeconds"
	AsyncOnSuccess          = "onSuccess" // destination ARN
	AsyncOnFailure          = "onFailure" // destination ARN
)

// Defaults of Steps.PollInterval and Steps.PollTimeout.
const (
	DefaultPollInterval = 5 * time.Second
	DefaultPollTimeout  = 15 * time.Minute
)

var (
	// ErrInvalid: a constructor got input it refuses before anything is recorded.
	ErrInvalid = errors.New("runtime steps: invalid input")
	// ErrProvisionedFailed: AWS reported the provisioned concurrency FAILED.
	ErrProvisionedFailed = errors.New("runtime steps: provisioned concurrency failed")
	// ErrProvisionedTimeout: the provisioned concurrency was not READY in time.
	ErrProvisionedTimeout = errors.New("runtime steps: provisioned concurrency not ready in time")
)

func init() {
	// Both are definite answers of AWS about the requested change (a limit, a
	// capacity problem), not an ambiguous result: class validation, which the
	// engine closes FAILED, as the SPEC asks ("it rolls back on its own").
	telemetry.RegisterClassifier(func(err error) (string, bool) {
		if errors.Is(err, ErrProvisionedFailed) || errors.Is(err, ErrProvisionedTimeout) || errors.Is(err, ErrInvalid) {
			return telemetry.ClassValidation, true
		}
		return "", false
	})
}

// Steps builds the steps of the fields outside the version.
type Steps struct {
	Lambda awsapi.Lambda
	// Clock is the time of the provisioned wait (the same one the engine uses, so
	// tests never sleep). Default engine.RealClock.
	Clock engine.Clock
	// PollInterval and PollTimeout drive the wait for READY.
	PollInterval time.Duration // default DefaultPollInterval
	PollTimeout  time.Duration // default DefaultPollTimeout
}

func (s *Steps) clock() engine.Clock {
	if s.Clock != nil {
		return s.Clock
	}
	return engine.RealClock{}
}

func (s *Steps) interval() time.Duration {
	if s.PollInterval > 0 {
		return s.PollInterval
	}
	return DefaultPollInterval
}

func (s *Steps) timeout() time.Duration {
	if s.PollTimeout > 0 {
		return s.PollTimeout
	}
	return DefaultPollTimeout
}

func invalid(format string, a ...any) error {
	return fmt.Errorf("%w: %s", ErrInvalid, fmt.Sprintf(format, a...))
}

// canon is canonical JSON: encoding/json sorts map keys and the structs below
// declare their fields in alphabetical order; no insignificant whitespace.
func canon(v any) string {
	b, err := json.Marshal(v)
	if err != nil { // only strings, ints and maps of strings: cannot happen
		panic(fmt.Sprintf("runtime steps: canonical JSON: %v", err))
	}
	return string(b)
}

func spec(function, desired string, call func(context.Context) (string, error), verify engine.VerifyFunc) engine.Spec {
	return engine.Spec{
		Kind: model.StepUpdateUnpublishedField, Function: function, Desired: desired, Call: call, Verify: verify,
	}
}

// --- reserved concurrency ----------------------------------------------------

// ReservedRollbackTarget is the reserved concurrency a rollback sets: the higher
// of the previous and the deployed value (SPEC decision), so a rollback never
// leaves less capacity than before. nil means "no reservation" and counts as 0
// reserved executions: the explicit reservation of the other side wins, and with
// both nil there is nothing to do (nil). The caller skips the step when the
// result equals what AWS has.
func ReservedRollbackTarget(previous, deployed *int32) *int32 {
	switch {
	case previous == nil && deployed == nil:
		return nil
	case previous == nil:
		return aws.Int32(*deployed)
	case deployed == nil:
		return aws.Int32(*previous)
	}
	return aws.Int32(max(*previous, *deployed))
}

type reservedDesired struct {
	Field    string `json:"field"`
	Function string `json:"function"`
	Value    *int32 `json:"value"`
}

// ReservedConcurrency sets the reserved concurrency of a function; nil removes
// the reservation. 0 is a real value (it blocks all invocations), not "remove".
func (s *Steps) ReservedConcurrency(function string, value *int32) (engine.Spec, error) {
	if function == "" {
		return engine.Spec{}, invalid("function is required")
	}
	if value != nil && *value < 0 {
		return engine.Spec{}, invalid("reserved concurrency %d is negative", *value)
	}
	call := func(ctx context.Context) (string, error) {
		if value == nil {
			_, err := s.Lambda.DeleteFunctionConcurrency(ctx, &lambda.DeleteFunctionConcurrencyInput{FunctionName: aws.String(function)})
			return "", err
		}
		telemetry.Annotate(ctx, telemetry.LambdaReservedRequested(int64(*value)))
		_, err := s.Lambda.PutFunctionConcurrency(ctx, &lambda.PutFunctionConcurrencyInput{
			FunctionName: aws.String(function), ReservedConcurrentExecutions: value,
		})
		return "", err
	}
	verify := func(ctx context.Context) (bool, string, error) {
		out, err := s.Lambda.GetFunctionConcurrency(ctx, &lambda.GetFunctionConcurrencyInput{FunctionName: aws.String(function)})
		if err != nil {
			return false, "", err
		}
		return equalInt32(out.ReservedConcurrentExecutions, value), "", nil
	}
	return spec(function, canon(reservedDesired{"reserved_concurrency", function, value}), call, verify), nil
}

func equalInt32(a, b *int32) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

// --- provisioned concurrency -------------------------------------------------

type provisionedDesired struct {
	Alias    string `json:"alias"`
	Field    string `json:"field"`
	Function string `json:"function"`
	Value    *int32 `json:"value"`
}

type provisionedResult struct {
	Status string `json:"status"`
}

const provisionedReady = `{"status":"READY"}`

func checkAlias(alias string) error {
	if alias == "" || alias == "$LATEST" {
		return invalid("provisioned concurrency and the async config need an alias, got %q", alias)
	}
	return nil
}

// ProvisionedConcurrency sets the provisioned concurrency of an alias (never
// $LATEST) and waits until AWS reports it READY; nil removes it. A value is at
// least 1 (Lambda rejects 0: remove it instead).
func (s *Steps) ProvisionedConcurrency(function, alias string, value *int32) (engine.Spec, error) {
	if function == "" {
		return engine.Spec{}, invalid("function is required")
	}
	if err := checkAlias(alias); err != nil {
		return engine.Spec{}, err
	}
	if value != nil && *value < 1 {
		return engine.Spec{}, invalid("provisioned concurrency %d: use nil to remove it", *value)
	}
	call := func(ctx context.Context) (string, error) {
		if value == nil {
			_, err := s.Lambda.DeleteProvisionedConcurrencyConfig(ctx, &lambda.DeleteProvisionedConcurrencyConfigInput{
				FunctionName: aws.String(function), Qualifier: aws.String(alias),
			})
			var none *types.ProvisionedConcurrencyConfigNotFoundException
			if errors.As(err, &none) {
				return "", nil // already removed: the desired state
			}
			return "", err
		}
		telemetry.Annotate(ctx, telemetry.LambdaProvisionedRequested(int64(*value)))
		if _, err := s.Lambda.PutProvisionedConcurrencyConfig(ctx, &lambda.PutProvisionedConcurrencyConfigInput{
			FunctionName: aws.String(function), Qualifier: aws.String(alias), ProvisionedConcurrentExecutions: value,
		}); err != nil {
			return "", err
		}
		wctx, done := engine.StartWait(ctx)
		state, polls, err := s.awaitReady(wctx, function, alias, *value)
		done(polls, err)
		switch {
		case err != nil:
			return "", err
		case state.failed:
			return "", fmt.Errorf("%w: AWS status FAILED", ErrProvisionedFailed)
		case !state.ready:
			return "", ErrProvisionedTimeout
		}
		return provisionedReady, nil
	}
	verify := func(ctx context.Context) (bool, string, error) {
		if value == nil {
			_, err := s.Lambda.GetProvisionedConcurrencyConfig(ctx, &lambda.GetProvisionedConcurrencyConfigInput{
				FunctionName: aws.String(function), Qualifier: aws.String(alias),
			})
			var none *types.ProvisionedConcurrencyConfigNotFoundException
			if errors.As(err, &none) {
				return true, "", nil
			}
			return false, "", err // still there, or could not read
		}
		state, _, err := s.awaitReady(ctx, function, alias, *value)
		if err != nil {
			var none *types.ProvisionedConcurrencyConfigNotFoundException
			if errors.As(err, &none) {
				return false, "", nil
			}
			return false, "", err
		}
		if state.ready {
			return true, provisionedReady, nil
		}
		return false, "", nil // FAILED, not ready in time, or another value
	}
	return spec(function, canon(provisionedDesired{alias, "provisioned_concurrency", function, value}), call, verify), nil
}

type readyState struct{ ready, failed bool }

// awaitReady polls the provisioned config of the alias until it is READY with
// the wanted value, FAILED, or PollTimeout passes. A config with another value
// (a stale read right after the Put) keeps polling. A read error is returned
// as it is. polls counts the reads.
func (s *Steps) awaitReady(ctx context.Context, function, alias string, want int32) (readyState, int64, error) {
	clk := s.clock()
	deadline := clk.Now().Add(s.timeout())
	var polls int64
	for {
		out, err := s.Lambda.GetProvisionedConcurrencyConfig(ctx, &lambda.GetProvisionedConcurrencyConfigInput{
			FunctionName: aws.String(function), Qualifier: aws.String(alias),
		})
		polls++
		if err != nil {
			return readyState{}, polls, err
		}
		if aws.ToInt32(out.RequestedProvisionedConcurrentExecutions) == want {
			switch out.Status {
			case types.ProvisionedConcurrencyStatusEnumReady:
				return readyState{ready: true}, polls, nil
			case types.ProvisionedConcurrencyStatusEnumFailed:
				return readyState{failed: true}, polls, nil
			}
		}
		if !clk.Now().Before(deadline) {
			return readyState{}, polls, nil
		}
		if err := clk.Sleep(ctx, s.interval()); err != nil {
			return readyState{}, polls, err
		}
	}
}

// --- asynchronous invocation -------------------------------------------------

type asyncDesired struct {
	Alias    string            `json:"alias"`
	Config   map[string]string `json:"config"`
	Field    string            `json:"field"`
	Function string            `json:"function"`
}

// AsyncInvoke sets the asynchronous invocation config of an alias to exactly
// config (the keys are the Async* constants; a key that is absent is unset in
// AWS, because Put replaces the whole config); nil or empty removes it.
func (s *Steps) AsyncInvoke(function, alias string, config map[string]string) (engine.Spec, error) {
	if function == "" {
		return engine.Spec{}, invalid("function is required")
	}
	if err := checkAlias(alias); err != nil {
		return engine.Spec{}, err
	}
	want, in, err := asyncInput(function, alias, config)
	if err != nil {
		return engine.Spec{}, err
	}
	call := func(ctx context.Context) (string, error) {
		if len(want) == 0 {
			_, err := s.Lambda.DeleteFunctionEventInvokeConfig(ctx, &lambda.DeleteFunctionEventInvokeConfigInput{
				FunctionName: aws.String(function), Qualifier: aws.String(alias),
			})
			if isNotFound(err) {
				// Lambda uses the same error for "no config" and "no function".
				return "", s.stillExists(ctx, function, err)
			}
			return "", err
		}
		_, err := s.Lambda.PutFunctionEventInvokeConfig(ctx, in)
		return "", err
	}
	verify := func(ctx context.Context) (bool, string, error) {
		got, err := s.readAsync(ctx, function, alias)
		if err != nil {
			return false, "", err
		}
		return maps.Equal(got, want), "", nil
	}
	return spec(function, canon(asyncDesired{alias, normalized(want), "async_invoke", function}), call, verify), nil
}

// normalized makes an empty config marshal as {} (never null).
func normalized(m map[string]string) map[string]string {
	if m == nil {
		return map[string]string{}
	}
	return m
}

// asyncInput validates config and builds the Put input; want is the config in
// the form observe reads it back (numbers re-formatted).
func asyncInput(function, alias string, config map[string]string) (map[string]string, *lambda.PutFunctionEventInvokeConfigInput, error) {
	want := map[string]string{}
	in := &lambda.PutFunctionEventInvokeConfigInput{FunctionName: aws.String(function), Qualifier: aws.String(alias)}
	num := func(key, v string) (int32, error) {
		n, err := strconv.ParseInt(v, 10, 32)
		if err != nil || n < 0 {
			return 0, invalid("async %s %q is not a non-negative integer", key, v)
		}
		want[key] = strconv.FormatInt(n, 10)
		return int32(n), nil
	}
	for _, key := range sortedKeys(config) {
		v := config[key]
		switch key {
		case AsyncMaxRetryAttempts:
			n, err := num(key, v)
			if err != nil {
				return nil, nil, err
			}
			in.MaximumRetryAttempts = aws.Int32(n)
		case AsyncMaxEventAgeSeconds:
			n, err := num(key, v)
			if err != nil {
				return nil, nil, err
			}
			in.MaximumEventAgeInSeconds = aws.Int32(n)
		case AsyncOnSuccess, AsyncOnFailure:
			if v == "" {
				return nil, nil, invalid("async %s is empty (omit the key to leave it unset)", key)
			}
			want[key] = v
			d := v
			if in.DestinationConfig == nil {
				in.DestinationConfig = &types.DestinationConfig{}
			}
			if key == AsyncOnSuccess {
				in.DestinationConfig.OnSuccess = &types.OnSuccess{Destination: aws.String(d)}
			} else {
				in.DestinationConfig.OnFailure = &types.OnFailure{Destination: aws.String(d)}
			}
		default:
			return nil, nil, invalid("unknown async invoke key %q", key)
		}
	}
	return want, in, nil
}

func sortedKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

// readAsync reads the config of the alias in the keys of the Async* constants;
// "no config" is an empty map once the function is known to exist.
func (s *Steps) readAsync(ctx context.Context, function, alias string) (map[string]string, error) {
	out, err := s.Lambda.GetFunctionEventInvokeConfig(ctx, &lambda.GetFunctionEventInvokeConfigInput{
		FunctionName: aws.String(function), Qualifier: aws.String(alias),
	})
	if err != nil {
		if isNotFound(err) {
			return map[string]string{}, s.stillExists(ctx, function, err)
		}
		return nil, err
	}
	m := map[string]string{}
	if out.MaximumRetryAttempts != nil {
		m[AsyncMaxRetryAttempts] = strconv.Itoa(int(*out.MaximumRetryAttempts))
	}
	if out.MaximumEventAgeInSeconds != nil {
		m[AsyncMaxEventAgeSeconds] = strconv.Itoa(int(*out.MaximumEventAgeInSeconds))
	}
	if d := out.DestinationConfig; d != nil {
		if d.OnSuccess != nil && d.OnSuccess.Destination != nil {
			m[AsyncOnSuccess] = *d.OnSuccess.Destination
		}
		if d.OnFailure != nil && d.OnFailure.Destination != nil {
			m[AsyncOnFailure] = *d.OnFailure.Destination
		}
	}
	return m, nil
}

func isNotFound(err error) bool {
	var nf *types.ResourceNotFoundException
	return errors.As(err, &nf)
}

// stillExists turns a not-found into nil when the function exists (so only the
// config was missing); when the function is gone, or cannot be read, the
// original error stands for the first case and the read error for the second.
func (s *Steps) stillExists(ctx context.Context, function string, notFound error) error {
	if _, err := s.Lambda.GetFunction(ctx, &lambda.GetFunctionInput{FunctionName: aws.String(function)}); err != nil {
		if isNotFound(err) {
			return notFound
		}
		return err
	}
	return nil
}

// --- tags --------------------------------------------------------------------

type tagsDesired struct {
	Field    string            `json:"field"`
	Function string            `json:"function"`
	Remove   []string          `json:"remove"`
	Set      map[string]string `json:"set"`
}

// Tags sets the tags in set and removes the keys in remove on the function
// (resourceARN is the unqualified function ARN; Lambda tags the function, not a
// version or alias). Tags not mentioned are left alone. A key cannot be in both
// lists and cannot start with "aws:" (reserved by AWS).
func (s *Steps) Tags(resourceARN string, set map[string]string, remove []string) (engine.Spec, error) {
	if resourceARN == "" {
		return engine.Spec{}, invalid("resource ARN is required")
	}
	if len(set) == 0 && len(remove) == 0 {
		return engine.Spec{}, invalid("nothing to tag or untag")
	}
	for k := range set {
		if k == "" || strings.HasPrefix(k, "aws:") {
			return engine.Spec{}, invalid("tag key %q is empty or reserved", k)
		}
	}
	rm := slices.Clone(remove)
	slices.Sort(rm)
	rm = slices.Compact(rm)
	for _, k := range rm {
		if k == "" {
			return engine.Spec{}, invalid("an empty key cannot be removed")
		}
		if _, dup := set[k]; dup {
			return engine.Spec{}, invalid("tag key %q is in both set and remove", k)
		}
	}
	setCopy := make(map[string]string, len(set))
	for k, v := range set {
		setCopy[k] = v
	}
	call := func(ctx context.Context) (string, error) {
		if len(setCopy) > 0 {
			if _, err := s.Lambda.TagResource(ctx, &lambda.TagResourceInput{Resource: aws.String(resourceARN), Tags: setCopy}); err != nil {
				return "", err
			}
		}
		if len(rm) > 0 {
			if _, err := s.Lambda.UntagResource(ctx, &lambda.UntagResourceInput{Resource: aws.String(resourceARN), TagKeys: rm}); err != nil {
				return "", err
			}
		}
		return "", nil
	}
	verify := func(ctx context.Context) (bool, string, error) {
		out, err := s.Lambda.ListTags(ctx, &lambda.ListTagsInput{Resource: aws.String(resourceARN)})
		if err != nil {
			return false, "", err
		}
		for k, v := range setCopy {
			if got, ok := out.Tags[k]; !ok || got != v {
				return false, "", nil
			}
		}
		for _, k := range rm {
			if _, ok := out.Tags[k]; ok {
				return false, "", nil
			}
		}
		return true, "", nil
	}
	// Function is the name in the ARN (telemetry and the ledger), the last part.
	name := resourceARN[strings.LastIndex(resourceARN, ":")+1:]
	return spec(name, canon(tagsDesired{"tags", name, nonNil(rm), setCopy}), call, verify), nil
}

func nonNil(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}
