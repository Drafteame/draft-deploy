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
// The engine runs Lease.Guard right before Call, so every Call makes AT MOST ONE
// mutation (rule 5); a tag change is therefore two steps (TagsSet, TagsRemove).
// The one exception is ProvisionedConcurrency: it waits for a config that is
// IN_PROGRESS before its Put or Delete (the alias was just moved) and resends a Put
// refused with "Alias with weights" (3 attempts, as the legacy deployer), so it
// calls Steps.Guard (engine.GuardCall) right before the mutation that follows a wait
// and before each resend.
// The reads of the provisioned wait and of Verify do not mutate and take no guard
// (rule 5 is about mutations). They do take time: the provisioned wait, and its
// Verify, poll until PollTimeout (default 15 min) with the lease held, and the
// engine's Guard needs at least 30 s left when the step starts. G1 must keep
// renewing the lease during these waits and cancel the context when it cannot;
// the polling honors that context.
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
	// Guard is Lease.Guard (engine.GuardCall) for the mutations of ProvisionedConcurrency that
	// come after a wait or a resend: the engine's own Guard ran before Call, possibly minutes
	// earlier. nil: no extra guard (tests). A refusal is returned from Call as it is.
	Guard func() error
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

// ReservedRollbackTarget is the reserved concurrency a rollback sets (SPEC: "a
// rollback never leaves less capacity than before"). nil means NO LIMIT (no
// reservation: the function shares the account pool), the most capacity there
// is. So if either side is nil the target is nil (no reservation), and never 0
// or a cap that did not exist or that the deploy lifted. With two numbers the
// higher wins (20 -> 100 stays 100; 100 -> 20 goes back to 100). The caller skips
// the step when the result equals what AWS has.
func ReservedRollbackTarget(previous, deployed *int32) *int32 {
	if previous == nil || deployed == nil {
		return nil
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
		// GetFunction (its own quota bucket) carries the reservation; no Concurrency block means none.
		out, err := s.Lambda.GetFunction(ctx, &lambda.GetFunctionInput{FunctionName: aws.String(function)})
		if err != nil {
			return false, "", err
		}
		var got *int32
		if out.Concurrency != nil {
			got = out.Concurrency.ReservedConcurrentExecutions
		}
		return equalInt32(got, value), "", nil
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
// least 1 (Lambda rejects 0: remove it instead). BEFORE the Put or the Delete it
// reads the config of the alias and, when it exists and is IN_PROGRESS (Lambda
// re-provisions it when the alias moves), waits until it is not (PollTimeout, then
// ErrProvisionedTimeout, the same failure as awaitReady). AWS REJECTS a Put during
// IN_PROGRESS with 400 InvalidParameterValueException (measured, parity scenario
// provisioned_concurrency_put_during_in_progress), so the wait is necessary, and the
// legacy deployer does it (applyProvisionedConcurrency). The wait cannot close the race
// (the alias move can start right after the read), so a Put or Delete refused with a
// validation error is never final without reading the config again: see afterRefusal.
// The legacy deployer does not wait before a Delete; here it does, because a Delete
// during IN_PROGRESS is NOT measured.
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
		// A config that is IN_PROGRESS (right after the alias moved, Lambda re-provisions it
		// for the new version) refuses a Put with a 400: wait for it before the mutation, as
		// the legacy deployer does (applyProvisionedConcurrency).
		waited, err := s.awaitIdle(ctx, function, alias, false)
		if err != nil {
			return "", err
		}
		if waited {
			if err := s.guard(); err != nil {
				return "", err
			}
		}
		if value == nil {
			for attempt := 1; ; attempt++ {
				_, err := s.Lambda.DeleteProvisionedConcurrencyConfig(ctx, &lambda.DeleteProvisionedConcurrencyConfigInput{
					FunctionName: aws.String(function), Qualifier: aws.String(alias),
				})
				var none *types.ProvisionedConcurrencyConfigNotFoundException
				if errors.As(err, &none) {
					return "", nil // already removed: the desired state
				}
				if err == nil {
					return "", nil
				}
				// Unmeasured for a Delete (only the Put is): the same rule, in case AWS answers it the same way.
				if retry, rerr := s.afterRefusal(ctx, function, alias, err, attempt, false); !retry {
					return "", rerr
				}
			}
		}
		telemetry.Annotate(ctx, telemetry.LambdaProvisionedRequested(int64(*value)))
		for attempt := 1; ; attempt++ {
			_, err := s.Lambda.PutProvisionedConcurrencyConfig(ctx, &lambda.PutProvisionedConcurrencyConfigInput{
				FunctionName: aws.String(function), Qualifier: aws.String(alias), ProvisionedConcurrentExecutions: value,
			})
			if err == nil {
				break
			}
			if retry, rerr := s.afterRefusal(ctx, function, alias, err, attempt, true); !retry {
				return "", rerr
			}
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

// maxPutAttempts is how many times the Put is sent when AWS answers "Alias with weights"
// (the legacy deployer's provisionedPutMaxAttempt).
const maxPutAttempts = 3

func (s *Steps) guard() error {
	if s.Guard == nil {
		return nil
	}
	return s.Guard()
}

// afterRefusal decides what the step does with an error of the Put (or Delete) of the
// provisioned concurrency: retry says whether to send it again (the wait and the Guard
// already happened); when it is false, err is what the step returns.
//
// A 400 InvalidParameterValueException is what AWS answers to a Put while the alias's
// config is IN_PROGRESS (measured, T0 parity run), but it is also what a real validation
// error looks like, and the wait before the Put cannot close the race (the alias move
// can start between that read and the Put). So an error of class validation is never taken as
// definitive without reading the config again: when it EXISTS and is IN_PROGRESS the step
// waits for it to settle (awaitIdle, PollTimeout) and resends; in any other state (READY,
// FAILED, absent) the error is real and is returned as it is. After maxPutAttempts
// attempts with the config still IN_PROGRESS it is ErrProvisionedTimeout. A refusal with
// "Alias with weights" (Put only) is resent after the wait with the weights check, as the
// legacy deployer does. The Guard runs before EVERY resend. If the re-read itself fails,
// that error is returned: the state is unknown, not rejected. Not measured for a Delete.
func (s *Steps) afterRefusal(ctx context.Context, function, alias string, err error, attempt int, isPut bool) (retry bool, out error) {
	weights := isPut && weightedAliasConflict(err)
	if !weights {
		if telemetry.ClassifyError(err) != telemetry.ClassValidation {
			return false, err
		}
		busy, rerr := s.provisioningBusy(ctx, function, alias, false)
		switch {
		case rerr != nil:
			return false, rerr
		case !busy:
			return false, err
		case attempt >= maxPutAttempts:
			return false, ErrProvisionedTimeout
		}
	} else if attempt >= maxPutAttempts {
		return false, err
	}
	if _, werr := s.awaitIdle(ctx, function, alias, weights); werr != nil {
		return false, werr
	}
	if gerr := s.guard(); gerr != nil {
		return false, gerr
	}
	return true, nil
}

// weightedAliasConflict is the 400 Lambda answers to a change of the provisioned
// concurrency of an alias that routes to two versions (the legacy isWeightedAliasConflict).
func weightedAliasConflict(err error) bool {
	var bad *types.InvalidParameterValueException
	return errors.As(err, &bad) && strings.Contains(bad.ErrorMessage(), "Alias with weights")
}

// awaitIdle reads the provisioned config of the alias and, when it EXISTS and is
// IN_PROGRESS (and, with weights, also while the alias routes to two versions), polls
// until it is not, or PollTimeout passes (ErrProvisionedTimeout, as awaitReady). A missing
// config, or one that is READY or FAILED, is not waited for: that makes one read and no
// sleep. waited says whether it had to wait.
func (s *Steps) awaitIdle(ctx context.Context, function, alias string, weights bool) (waited bool, err error) {
	clk := s.clock()
	deadline := clk.Now().Add(s.timeout())
	var polls int64
	var done func(int64, error)
	defer func() {
		if done != nil {
			done(polls, err)
		}
	}()
	for {
		busy, err := s.provisioningBusy(ctx, function, alias, weights)
		polls++
		if err != nil || !busy {
			return waited, err
		}
		if !waited {
			waited = true
			ctx, done = engine.StartWait(ctx)
		}
		if !clk.Now().Before(deadline) {
			return waited, ErrProvisionedTimeout
		}
		if err := clk.Sleep(ctx, s.interval()); err != nil {
			return waited, err
		}
	}
}

// provisioningBusy says whether the config of the alias exists and is IN_PROGRESS, or (with
// weights) the alias routes to two versions.
func (s *Steps) provisioningBusy(ctx context.Context, function, alias string, weights bool) (bool, error) {
	out, err := s.Lambda.GetProvisionedConcurrencyConfig(ctx, &lambda.GetProvisionedConcurrencyConfigInput{
		FunctionName: aws.String(function), Qualifier: aws.String(alias),
	})
	var none *types.ProvisionedConcurrencyConfigNotFoundException
	switch {
	case errors.As(err, &none):
		return false, nil
	case err != nil:
		return false, err
	case out.Status == types.ProvisionedConcurrencyStatusEnumInProgress:
		return true, nil
	case !weights:
		return false, nil
	}
	al, err := s.Lambda.GetAlias(ctx, &lambda.GetAliasInput{FunctionName: aws.String(function), Name: aws.String(alias)})
	if err != nil {
		return false, err
	}
	return al.RoutingConfig != nil && len(al.RoutingConfig.AdditionalVersionWeights) > 0, nil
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

type tagsSetDesired struct {
	Field    string            `json:"field"`
	Function string            `json:"function"`
	Set      map[string]string `json:"set"`
}

type tagsRemoveDesired struct {
	Field    string   `json:"field"`
	Function string   `json:"function"`
	Remove   []string `json:"remove"`
}

// A tag change is TWO steps, never one: the engine runs Lease.Guard only right
// before Call, so a Call with two mutations would send the second one unguarded
// (rule 5). TagsSet and TagsRemove each make one mutation; the caller (G1, R4)
// runs them as separate steps, set first. TagSteps builds both from one change
// and is where a key in both lists is rejected.

func resourceName(arn string) string { return arn[strings.LastIndex(arn, ":")+1:] }

func checkTagKey(k string) error {
	if k == "" || strings.HasPrefix(k, "aws:") {
		return invalid("tag key %q is empty or reserved", k)
	}
	return nil
}

// TagSteps builds the steps of one tag change, in the order to run them: TagsSet
// when set is not empty, then TagsRemove when remove is not empty. It rejects a
// change with nothing to do and a key that is in both lists.
func (s *Steps) TagSteps(resourceARN string, set map[string]string, remove []string) ([]engine.Spec, error) {
	if len(set) == 0 && len(remove) == 0 {
		return nil, invalid("nothing to tag or untag")
	}
	for _, k := range remove {
		if _, dup := set[k]; dup {
			return nil, invalid("tag key %q is in both set and remove", k)
		}
	}
	var out []engine.Spec
	if len(set) > 0 {
		sp, err := s.TagsSet(resourceARN, set)
		if err != nil {
			return nil, err
		}
		out = append(out, sp)
	}
	if len(remove) > 0 {
		sp, err := s.TagsRemove(resourceARN, remove)
		if err != nil {
			return nil, err
		}
		out = append(out, sp)
	}
	return out, nil
}

// TagsSet adds or changes tags on the function (resourceARN is the unqualified
// function ARN; Lambda tags the function, not a version or alias). Tags not
// mentioned are left alone. Keys cannot be empty or start with "aws:".
func (s *Steps) TagsSet(resourceARN string, set map[string]string) (engine.Spec, error) {
	if resourceARN == "" {
		return engine.Spec{}, invalid("resource ARN is required")
	}
	if len(set) == 0 {
		return engine.Spec{}, invalid("no tags to set")
	}
	for k := range set {
		if err := checkTagKey(k); err != nil {
			return engine.Spec{}, err
		}
	}
	setCopy := maps.Clone(set)
	call := func(ctx context.Context) (string, error) {
		_, err := s.Lambda.TagResource(ctx, &lambda.TagResourceInput{Resource: aws.String(resourceARN), Tags: setCopy})
		return "", err
	}
	verify := func(ctx context.Context) (bool, string, error) {
		// GetFunction (its own quota bucket) carries the tags; the ARN is the function's.
		out, err := s.Lambda.GetFunction(ctx, &lambda.GetFunctionInput{FunctionName: aws.String(resourceARN)})
		if err != nil {
			return false, "", err
		}
		for k, v := range setCopy {
			if got, ok := out.Tags[k]; !ok || got != v {
				return false, "", nil
			}
		}
		return true, "", nil
	}
	name := resourceName(resourceARN)
	return spec(name, canon(tagsSetDesired{"tags_set", name, setCopy}), call, verify), nil
}

// TagsRemove removes tags from the function. Removing a key that is not there is
// not an error. Keys cannot be empty.
func (s *Steps) TagsRemove(resourceARN string, remove []string) (engine.Spec, error) {
	if resourceARN == "" {
		return engine.Spec{}, invalid("resource ARN is required")
	}
	rm := slices.Clone(remove)
	slices.Sort(rm)
	rm = slices.Compact(rm)
	if len(rm) == 0 {
		return engine.Spec{}, invalid("no tags to remove")
	}
	for _, k := range rm {
		if k == "" {
			return engine.Spec{}, invalid("an empty key cannot be removed")
		}
	}
	call := func(ctx context.Context) (string, error) {
		_, err := s.Lambda.UntagResource(ctx, &lambda.UntagResourceInput{Resource: aws.String(resourceARN), TagKeys: rm})
		return "", err
	}
	verify := func(ctx context.Context) (bool, string, error) {
		// GetFunction (its own quota bucket) carries the tags; the ARN is the function's.
		out, err := s.Lambda.GetFunction(ctx, &lambda.GetFunctionInput{FunctionName: aws.String(resourceARN)})
		if err != nil {
			return false, "", err
		}
		for _, k := range rm {
			if _, ok := out.Tags[k]; ok {
				return false, "", nil
			}
		}
		return true, "", nil
	}
	name := resourceName(resourceARN)
	return spec(name, canon(tagsRemoveDesired{"tags_remove", name, rm}), call, verify), nil
}
