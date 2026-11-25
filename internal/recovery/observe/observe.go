package observe

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"sync"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/lambda"
	"github.com/aws/aws-sdk-go-v2/service/lambda/types"

	"github.com/Drafteame/draft-deploy/internal/recovery/awsapi"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
)

// maxParallel bounds how many functions are read at once.
const maxParallel = 4

// Keys of FunctionSnapshot.AsyncInvoke. A key is present only when AWS
// returned that field.
const (
	AsyncMaxRetryAttempts   = "maxRetryAttempts"
	AsyncMaxEventAgeSeconds = "maxEventAgeSeconds"
	AsyncOnSuccess          = "onSuccess" // destination ARN
	AsyncOnFailure          = "onFailure" // destination ARN
)

// ErrInvalidInput is returned for an empty alias, an empty key or name, or a
// duplicated key.
var ErrInvalidInput = errors.New("observe: invalid input")

// ErrPaginationLoop is returned when AWS repeats a pagination marker.
var ErrPaginationLoop = errors.New("observe: pagination marker repeated")

// Error is any failure that aborts an observation. Op is the AWS call.
type Error struct {
	Function string // AWS function name
	Op       string // AWS operation, for example "GetAlias"
	Err      error
}

func (e *Error) Error() string { return fmt.Sprintf("observe %s: %s: %v", e.Function, e.Op, e.Err) }
func (e *Error) Unwrap() error { return e.Err }

// Target is one function to observe: Key is the function key used in the
// manifest and in Snapshot.Functions, Name is the AWS function name.
type Target struct {
	Key  string
	Name string
}

// Observe reads every target from AWS and returns a Snapshot keyed by
// Target.Key. aliasName is the production alias (live). See the package doc for
// the failure model and consistency caveats.
func Observe(ctx context.Context, r awsapi.LambdaReader, aliasName string, targets []Target) (model.Snapshot, error) {
	if err := validate(aliasName, targets); err != nil {
		return model.Snapshot{}, err
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	results := make([]model.FunctionSnapshot, len(targets))
	var (
		wg       sync.WaitGroup
		mu       sync.Mutex
		firstErr error
		sem      = make(chan struct{}, maxParallel)
	)
	fail := func(err error) {
		mu.Lock()
		defer mu.Unlock()
		if firstErr == nil {
			firstErr = err
			cancel()
		}
	}
	// Dispatch in name order so the first error reported is stable for a given
	// failing function.
	order := make([]int, len(targets))
	for i := range order {
		order[i] = i
	}
	slices.SortFunc(order, func(a, b int) int { return cmp.Compare(targets[a].Name, targets[b].Name) })

dispatch:
	for _, i := range order {
		select {
		case sem <- struct{}{}:
		case <-ctx.Done():
			break dispatch
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			fs, err := observeFunction(ctx, r, aliasName, targets[i].Name)
			if err != nil {
				fail(err)
				return
			}
			results[i] = fs
		}()
	}
	wg.Wait()

	mu.Lock()
	defer mu.Unlock()
	if firstErr != nil {
		return model.Snapshot{}, firstErr
	}
	if err := ctx.Err(); err != nil {
		return model.Snapshot{}, err
	}
	snap := model.Snapshot{Functions: make(map[string]model.FunctionSnapshot, len(targets))}
	for i, t := range targets {
		snap.Functions[t.Key] = results[i]
	}
	return snap, nil
}

func validate(aliasName string, targets []Target) error {
	if aliasName == "" {
		return fmt.Errorf("%w: empty alias name", ErrInvalidInput)
	}
	seen := map[string]bool{}
	for _, t := range targets {
		if t.Key == "" || t.Name == "" {
			return fmt.Errorf("%w: target needs key and name (%+v)", ErrInvalidInput, t)
		}
		if seen[t.Key] {
			return fmt.Errorf("%w: duplicate key %q", ErrInvalidInput, t.Key)
		}
		seen[t.Key] = true
	}
	return nil
}

func isNotFound(err error) bool {
	var nf *types.ResourceNotFoundException
	return errors.As(err, &nf)
}

// call wraps an AWS error with function and operation, checking the context first.
func call[T any](ctx context.Context, name, op string, f func() (*T, error)) (*T, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	out, err := f()
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		return out, &Error{Function: name, Op: op, Err: err}
	}
	return out, nil
}

func observeFunction(ctx context.Context, r awsapi.LambdaReader, aliasName, name string) (model.FunctionSnapshot, error) {
	fs := model.FunctionSnapshot{Name: name}

	latest, err := call(ctx, name, "GetFunction", func() (*lambda.GetFunctionOutput, error) {
		return r.GetFunction(ctx, &lambda.GetFunctionInput{FunctionName: aws.String(name)})
	})
	if err != nil {
		if isNotFoundErr(err) {
			return fs, nil // absent: information for L2, not an error
		}
		return model.FunctionSnapshot{}, err
	}
	if latest.Configuration == nil {
		return model.FunctionSnapshot{}, &Error{Function: name, Op: "GetFunction", Err: errors.New("response has no configuration")}
	}
	fs.Exists = true
	fs.RevisionID = aws.ToString(latest.Configuration.RevisionId)
	fs.CodeSHA256 = aws.ToString(latest.Configuration.CodeSha256)
	arn := aws.ToString(latest.Configuration.FunctionArn)
	if arn == "" {
		arn = name
	}

	if fs.Versions, err = listVersions(ctx, r, name); err != nil {
		return model.FunctionSnapshot{}, err
	}
	if fs.ReservedConcurrency, err = reserved(ctx, r, name); err != nil {
		return model.FunctionSnapshot{}, err
	}
	if fs.Tags, err = tags(ctx, r, name, arn); err != nil {
		return model.FunctionSnapshot{}, err
	}

	qualifier := (*string)(nil)
	alias, err := call(ctx, name, "GetAlias", func() (*lambda.GetAliasOutput, error) {
		return r.GetAlias(ctx, &lambda.GetAliasInput{FunctionName: aws.String(name), Name: aws.String(aliasName)})
	})
	switch {
	case err == nil:
		fs.AliasName = aliasName
		fs.AliasRevID = aws.ToString(alias.RevisionId)
		fs.AliasRouting = routing(alias)
		qualifier = aws.String(aliasName)
		if fs.Published, err = published(ctx, r, name, aws.ToString(alias.FunctionVersion)); err != nil {
			return model.FunctionSnapshot{}, err
		}
		if fs.ProvisionedConcurrency, err = provisioned(ctx, r, name, aliasName); err != nil {
			return model.FunctionSnapshot{}, err
		}
	case isNotFoundErr(err):
		// No alias: Published and ProvisionedConcurrency stay empty.
	default:
		return model.FunctionSnapshot{}, err
	}
	if fs.AsyncInvoke, err = asyncInvoke(ctx, r, name, qualifier); err != nil {
		return model.FunctionSnapshot{}, err
	}
	return fs, nil
}

func isNotFoundErr(err error) bool {
	var oe *Error
	if errors.As(err, &oe) {
		return isNotFound(oe.Err)
	}
	return false
}

// routing returns version -> weight, the primary version taking what the
// additional versions leave, e.g. {"42":1} or {"42":0.9,"43":0.1}.
func routing(a *lambda.GetAliasOutput) map[string]float64 {
	out := map[string]float64{}
	rest := 1.0
	if a.RoutingConfig != nil {
		for v, w := range a.RoutingConfig.AdditionalVersionWeights {
			out[v] = w
			rest -= w
		}
	}
	out[aws.ToString(a.FunctionVersion)] = math.Round(rest*1e9) / 1e9
	return out
}

func listVersions(ctx context.Context, r awsapi.LambdaReader, name string) ([]string, error) {
	var versions []string
	seen := map[string]bool{}
	var marker *string
	for {
		out, err := call(ctx, name, "ListVersionsByFunction", func() (*lambda.ListVersionsByFunctionOutput, error) {
			return r.ListVersionsByFunction(ctx, &lambda.ListVersionsByFunctionInput{FunctionName: aws.String(name), Marker: marker})
		})
		if err != nil {
			return nil, err
		}
		for _, v := range out.Versions {
			if n := aws.ToString(v.Version); n != "" && n != "$LATEST" {
				versions = append(versions, n)
			}
		}
		next := aws.ToString(out.NextMarker)
		if next == "" {
			break
		}
		if seen[next] {
			return nil, &Error{Function: name, Op: "ListVersionsByFunction", Err: fmt.Errorf("%w: %q", ErrPaginationLoop, next)}
		}
		seen[next] = true
		marker = aws.String(next)
	}
	slices.SortFunc(versions, func(a, b string) int {
		an, aerr := strconv.Atoi(a)
		bn, berr := strconv.Atoi(b)
		if aerr != nil || berr != nil {
			return cmp.Compare(a, b)
		}
		return cmp.Compare(an, bn)
	})
	return slices.Compact(versions), nil
}

// reserved returns nil when there is no reservation, and a pointer to 0 for an
// explicit reservation of 0.
func reserved(ctx context.Context, r awsapi.LambdaReader, name string) (*int32, error) {
	out, err := call(ctx, name, "GetFunctionConcurrency", func() (*lambda.GetFunctionConcurrencyOutput, error) {
		return r.GetFunctionConcurrency(ctx, &lambda.GetFunctionConcurrencyInput{FunctionName: aws.String(name)})
	})
	if err != nil {
		return nil, err
	}
	return out.ReservedConcurrentExecutions, nil
}

func tags(ctx context.Context, r awsapi.LambdaReader, name, arn string) (map[string]string, error) {
	out, err := call(ctx, name, "ListTags", func() (*lambda.ListTagsOutput, error) {
		return r.ListTags(ctx, &lambda.ListTagsInput{Resource: aws.String(arn)})
	})
	if err != nil {
		return nil, err
	}
	if len(out.Tags) == 0 {
		return nil, nil
	}
	return out.Tags, nil
}

// published reads the immutable version the alias points at, so a concurrent
// alias move cannot mix two versions in one entry.
func published(ctx context.Context, r awsapi.LambdaReader, name, version string) (model.PublishedConfig, error) {
	out, err := call(ctx, name, "GetFunction", func() (*lambda.GetFunctionOutput, error) {
		return r.GetFunction(ctx, &lambda.GetFunctionInput{FunctionName: aws.String(name), Qualifier: aws.String(version)})
	})
	if err != nil {
		return model.PublishedConfig{}, err
	}
	c := out.Configuration
	if c == nil {
		return model.PublishedConfig{}, &Error{Function: name, Op: "GetFunction", Err: errors.New("response has no configuration")}
	}
	p := model.PublishedConfig{
		Runtime:    string(c.Runtime),
		Handler:    aws.ToString(c.Handler),
		MemoryMB:   aws.ToInt32(c.MemorySize),
		TimeoutSec: aws.ToInt32(c.Timeout),
		Role:       aws.ToString(c.Role),
	}
	for _, l := range c.Layers {
		p.Layers = append(p.Layers, aws.ToString(l.Arn))
	}
	if c.Environment != nil && len(c.Environment.Variables) > 0 {
		p.Env = c.Environment.Variables
	}
	if c.SnapStart != nil {
		p.SnapStart = string(c.SnapStart.ApplyOn)
	}
	return p, nil
}

// provisioned reads the alias config; no config means nil. Its status
// (IN_PROGRESS, READY, FAILED) is not representable in model.Snapshot.
func provisioned(ctx context.Context, r awsapi.LambdaReader, name, aliasName string) (*int32, error) {
	out, err := call(ctx, name, "GetProvisionedConcurrencyConfig", func() (*lambda.GetProvisionedConcurrencyConfigOutput, error) {
		return r.GetProvisionedConcurrencyConfig(ctx, &lambda.GetProvisionedConcurrencyConfigInput{FunctionName: aws.String(name), Qualifier: aws.String(aliasName)})
	})
	if err != nil {
		var oe *Error
		var none *types.ProvisionedConcurrencyConfigNotFoundException
		if errors.As(err, &oe) && errors.As(oe.Err, &none) {
			return nil, nil
		}
		return nil, err
	}
	return out.RequestedProvisionedConcurrentExecutions, nil
}

// asyncInvoke reads the event invoke config of the alias (or the function when
// there is no alias); not found means no config (nil).
func asyncInvoke(ctx context.Context, r awsapi.LambdaReader, name string, qualifier *string) (map[string]string, error) {
	out, err := call(ctx, name, "GetFunctionEventInvokeConfig", func() (*lambda.GetFunctionEventInvokeConfigOutput, error) {
		return r.GetFunctionEventInvokeConfig(ctx, &lambda.GetFunctionEventInvokeConfigInput{FunctionName: aws.String(name), Qualifier: qualifier})
	})
	if err != nil {
		if isNotFoundErr(err) {
			return nil, nil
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
