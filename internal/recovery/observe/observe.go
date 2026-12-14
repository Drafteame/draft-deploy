package observe

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"strconv"
	"sync"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/lambda"
	"github.com/aws/aws-sdk-go-v2/service/lambda/types"

	"github.com/Drafteame/draft-deploy/internal/recovery/awsapi"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry"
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

// ErrFunctionVanished is returned when a function that existed at the start of
// its observation is gone when a later read finds a missing alias or config.
var ErrFunctionVanished = errors.New("observe: function disappeared during observation")

// ErrAliasVersionNotListed is returned when the alias points to a version that
// ListVersionsByFunction does not list, even after one reread.
var ErrAliasVersionNotListed = errors.New("observe: alias version not in the version list")

// ErrEnvironmentUnreadable is returned when Lambda reports Environment.Error
// (for example no KMS permission to decrypt the variables). Reading the config
// as "no variables" would be a lie, so the observation fails; X3 maps it to its
// own ErrEnvironmentUnreadable.
var ErrEnvironmentUnreadable = errors.New("observe: function environment is unreadable")

// Error is any failure that aborts an observation. Op is the AWS call.
type Error struct {
	Function string // AWS function name
	Op       string // AWS operation, for example "GetAlias"
	Err      error
}

func (e *Error) Error() string {
	if e.Function == "" {
		return fmt.Sprintf("observe: %s: %v", e.Op, e.Err)
	}
	return fmt.Sprintf("observe %s: %s: %v", e.Function, e.Op, e.Err)
}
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
//
// Telemetry: Observe opens recovery.observe (observe.functions.count) under ctx
// and one recovery.observe.function per target under it (function.name and, for
// a function that exists, lambda.code_sha256, lambda.memory_mb and
// lambda.timeout_s as read from AWS).
func Observe(ctx context.Context, r awsapi.LambdaReader, aliasName string, targets []Target) (model.Snapshot, error) {
	return ObserveWith(ctx, r, aliasName, targets, maxParallel)
}

// ObserveWith is Observe reading at most workers functions at once (workers < 1 is the default of Observe, 4). Every
// function is read through r, so the limiter and the read cache of the deploy see each call whatever the number of
// workers.
type progressKey struct{}

// WithProgress makes ObserveWith call done once per function it has read (from the goroutine that read it), so a caller can
// tell a long observation of many functions from a stuck one.
func WithProgress(ctx context.Context, done func()) context.Context {
	return context.WithValue(ctx, progressKey{}, done)
}

func ObserveWith(ctx context.Context, r awsapi.LambdaReader, aliasName string, targets []Target, workers int) (_ model.Snapshot, err error) {
	if workers < 1 {
		workers = maxParallel
	}
	ctx, end := telemetry.Start(ctx, telemetry.SpanObserve, telemetry.ObservedFunctions(int64(len(targets))))
	defer telemetry.EndWith(end, &err)()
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
		sem      = make(chan struct{}, workers)
	)
	fail := func(err error) {
		mu.Lock()
		defer mu.Unlock()
		if firstErr == nil {
			firstErr = err
			cancel()
		}
	}
	// Dispatch in name order. Only a successful result is deterministic: with
	// parallel workers, the first error to arrive wins.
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
			fs, err := observeTraced(ctx, r, aliasName, targets[i].Name)
			if err != nil {
				fail(err)
				return
			}
			results[i] = fs
			if done, ok := ctx.Value(progressKey{}).(func()); ok {
				done()
			}
		}()
	}
	wg.Wait()

	mu.Lock()
	defer mu.Unlock()
	if firstErr != nil {
		return model.Snapshot{}, firstErr
	}
	if err := ctx.Err(); err != nil {
		return model.Snapshot{}, &Error{Op: "Observe", Err: err}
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
		return nil, &Error{Function: name, Op: op, Err: err}
	}
	out, err := f()
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, &Error{Function: name, Op: op, Err: ctxErr}
		}
		return out, &Error{Function: name, Op: op, Err: err}
	}
	return out, nil
}

// observeTraced runs observeFunction inside a recovery.observe.function span.
func observeTraced(ctx context.Context, r awsapi.LambdaReader, aliasName, name string) (fs model.FunctionSnapshot, err error) {
	ctx, end := telemetry.Start(ctx, telemetry.SpanObserveFunction, telemetry.FunctionName(name))
	defer telemetry.EndWith(end, &err)()
	fs, err = observeFunction(ctx, r, aliasName, name)
	if err == nil && fs.Exists {
		var attrs []telemetry.Attributer
		if fs.CodeSHA256 != "" {
			attrs = append(attrs, telemetry.LambdaCodeSHA256(fs.CodeSHA256))
		}
		if fs.Published.MemoryMB > 0 {
			attrs = append(attrs, telemetry.LambdaMemoryMB(int64(fs.Published.MemoryMB)))
		}
		if fs.Published.TimeoutSec > 0 {
			attrs = append(attrs, telemetry.LambdaTimeoutS(int64(fs.Published.TimeoutSec)))
		}
		telemetry.Annotate(ctx, attrs...)
	}
	return fs, err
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
	if fs.Latest, err = configFrom(name, latest.Configuration); err != nil {
		return model.FunctionSnapshot{}, err
	}
	fs.State = string(latest.Configuration.State)
	fs.LastUpdateStatus = string(latest.Configuration.LastUpdateStatus)
	// GetFunction (its own, larger quota bucket) already carries the tags and
	// the reserved concurrency: no ListTags / GetFunctionConcurrency (control
	// plane) per observation.
	fs.Tags = tagsOf(latest.Tags)
	fs.ReservedConcurrency = reservedOf(latest.Concurrency)

	// The alias is read first and its version must appear in the version list,
	// so a publish plus alias move between the two reads cannot leave them
	// inconsistent. One reread is allowed.
	var alias *lambda.GetAliasOutput
	for attempt := 0; ; attempt++ {
		if alias, err = readAlias(ctx, r, name, aliasName); err != nil {
			return model.FunctionSnapshot{}, err
		}
		if fs.Versions, fs.VersionCodeSHA256, err = listVersions(ctx, r, name); err != nil {
			return model.FunctionSnapshot{}, err
		}
		if alias == nil || listed(fs.Versions, aws.ToString(alias.FunctionVersion)) {
			break
		}
		if attempt == 1 {
			return model.FunctionSnapshot{}, &Error{Function: name, Op: "ListVersionsByFunction", Err: fmt.Errorf("%w: %q", ErrAliasVersionNotListed, aws.ToString(alias.FunctionVersion))}
		}
	}

	if alias == nil {
		// No alias: confirm the function still exists, so a deletion between
		// reads is an error and not "function without alias". Published,
		// provisioned and async stay empty (async config is only read on the alias).
		if err := stillExists(ctx, r, name); err != nil {
			return model.FunctionSnapshot{}, err
		}
	} else {
		fs.AliasName = aliasName
		fs.AliasRevID = aws.ToString(alias.RevisionId)
		fs.AliasRouting = routing(alias)
		if fs.Published, fs.PublishedCodeSHA256, err = published(ctx, r, name, aws.ToString(alias.FunctionVersion)); err != nil {
			return model.FunctionSnapshot{}, err
		}
		if err = provisioned(ctx, r, name, aliasName, &fs); err != nil {
			return model.FunctionSnapshot{}, err
		}
		if fs.AsyncInvoke, err = asyncInvoke(ctx, r, name, aliasName); err != nil {
			return model.FunctionSnapshot{}, err
		}
	}
	return fs, nil
}

// readAlias returns nil (no error) when the function has no such alias, after
// confirming that the function itself still exists.
func readAlias(ctx context.Context, r awsapi.LambdaReader, name, aliasName string) (*lambda.GetAliasOutput, error) {
	out, err := call(ctx, name, "GetAlias", func() (*lambda.GetAliasOutput, error) {
		return r.GetAlias(ctx, &lambda.GetAliasInput{FunctionName: aws.String(name), Name: aws.String(aliasName)})
	})
	if err == nil {
		return out, nil
	}
	if !isNotFoundErr(err) {
		return nil, err
	}
	if err := stillExists(ctx, r, name); err != nil {
		return nil, err
	}
	return nil, nil
}

// stillExists rereads the function after a NotFound on one of its parts: the
// NotFound may mean the function was deleted, not that the part is absent.
func stillExists(ctx context.Context, r awsapi.LambdaReader, name string) error {
	_, err := call(ctx, name, "GetFunction", func() (*lambda.GetFunctionOutput, error) {
		return r.GetFunction(ctx, &lambda.GetFunctionInput{FunctionName: aws.String(name)})
	})
	if err != nil && isNotFoundErr(err) {
		return &Error{Function: name, Op: "GetFunction", Err: ErrFunctionVanished}
	}
	return err
}

func listed(versions []string, v string) bool {
	return v == "$LATEST" || slices.Contains(versions, v)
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

func listVersions(ctx context.Context, r awsapi.LambdaReader, name string) ([]string, map[string]string, error) {
	var versions []string
	shas := map[string]string{}
	seen := map[string]bool{}
	var marker *string
	for {
		out, err := call(ctx, name, "ListVersionsByFunction", func() (*lambda.ListVersionsByFunctionOutput, error) {
			return r.ListVersionsByFunction(ctx, &lambda.ListVersionsByFunctionInput{FunctionName: aws.String(name), Marker: marker})
		})
		if err != nil {
			return nil, nil, err
		}
		for _, v := range out.Versions {
			if n := aws.ToString(v.Version); n != "" && n != "$LATEST" {
				versions = append(versions, n)
				if sha := aws.ToString(v.CodeSha256); sha != "" {
					shas[n] = sha
				}
			}
		}
		next := aws.ToString(out.NextMarker)
		if next == "" {
			break
		}
		if seen[next] {
			return nil, nil, &Error{Function: name, Op: "ListVersionsByFunction", Err: fmt.Errorf("%w: %q", ErrPaginationLoop, next)}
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
	if len(shas) == 0 {
		shas = nil
	}
	return slices.Compact(versions), shas, nil
}

// reservedOf returns nil when there is no reservation, and a pointer to 0 for an
// explicit reservation of 0 (GetFunction.Concurrency).
func reservedOf(c *types.Concurrency) *int32 {
	if c == nil {
		return nil
	}
	return c.ReservedConcurrentExecutions
}

// tagsOf returns nil for no tags (GetFunction.Tags).
func tagsOf(t map[string]string) map[string]string {
	if len(t) == 0 {
		return nil
	}
	return t
}

// published reads the immutable version the alias points at, so a concurrent
// alias move cannot mix two versions in one entry.
func published(ctx context.Context, r awsapi.LambdaReader, name, version string) (model.PublishedConfig, string, error) {
	out, err := call(ctx, name, "GetFunction", func() (*lambda.GetFunctionOutput, error) {
		return r.GetFunction(ctx, &lambda.GetFunctionInput{FunctionName: aws.String(name), Qualifier: aws.String(version)})
	})
	if err != nil {
		return model.PublishedConfig{}, "", err
	}
	c := out.Configuration
	if c == nil {
		return model.PublishedConfig{}, "", &Error{Function: name, Op: "GetFunction", Err: errors.New("response has no configuration")}
	}
	p, err := configFrom(name, c)
	return p, aws.ToString(c.CodeSha256), err
}

// configFrom maps one function configuration (a version or $LATEST) to the
// model. What AWS omits is normalized exactly as X3 assumes (steps/lambda
// desired.go, observe): ephemeral storage 512, tracing PassThrough, SnapStart
// None, logging format Text; no layers, VPC, KMS key, DLQ or EFS stay empty.
// Env keeps the VALUES in memory only (the type never serializes them).
func configFrom(name string, c *types.FunctionConfiguration) (model.PublishedConfig, error) {
	p := model.PublishedConfig{
		Runtime:            string(c.Runtime),
		Handler:            aws.ToString(c.Handler),
		MemoryMB:           aws.ToInt32(c.MemorySize),
		TimeoutSec:         aws.ToInt32(c.Timeout),
		Role:               aws.ToString(c.Role),
		RevisionID:         aws.ToString(c.RevisionId),
		KMSKeyArn:          aws.ToString(c.KMSKeyArn),
		EphemeralStorageMB: 512,
		Tracing:            "PassThrough",
		SnapStart:          "None",
		Logging:            &model.LoggingConfig{LogFormat: "Text"},
	}
	for _, l := range c.Layers {
		p.Layers = append(p.Layers, aws.ToString(l.Arn))
	}
	if e := c.Environment; e != nil {
		if e.Error != nil {
			code := aws.ToString(e.Error.ErrorCode)
			if code == "" {
				code = "unknown"
			}
			return model.PublishedConfig{}, &Error{Function: name, Op: "GetFunction", Err: fmt.Errorf("%w: %s", ErrEnvironmentUnreadable, code)}
		}
		if len(e.Variables) > 0 {
			p.Env = e.Variables
			p.EnvKeys = slices.Sorted(maps.Keys(e.Variables))
		}
	}
	if c.SnapStart != nil && c.SnapStart.ApplyOn != "" {
		p.SnapStart = string(c.SnapStart.ApplyOn)
	}
	for _, a := range c.Architectures {
		p.Architectures = append(p.Architectures, string(a))
	}
	if c.EphemeralStorage != nil && c.EphemeralStorage.Size != nil {
		p.EphemeralStorageMB = *c.EphemeralStorage.Size
	}
	if c.TracingConfig != nil && c.TracingConfig.Mode != "" {
		p.Tracing = string(c.TracingConfig.Mode)
	}
	if c.DeadLetterConfig != nil {
		p.DeadLetter = aws.ToString(c.DeadLetterConfig.TargetArn)
	}
	if v := c.VpcConfig; v != nil {
		p.VPCSubnetIDs = sortedCopy(v.SubnetIds)
		p.VPCSecurityGroupIDs = sortedCopy(v.SecurityGroupIds)
		p.VPCIPv6AllowedForDualStack = aws.ToBool(v.Ipv6AllowedForDualStack)
	}
	for _, f := range c.FileSystemConfigs {
		p.FileSystemConfigs = append(p.FileSystemConfigs, model.FileSystemConfig{ARN: aws.ToString(f.Arn), LocalMountPath: aws.ToString(f.LocalMountPath)})
	}
	slices.SortFunc(p.FileSystemConfigs, func(a, b model.FileSystemConfig) int {
		return cmp.Or(cmp.Compare(a.ARN, b.ARN), cmp.Compare(a.LocalMountPath, b.LocalMountPath))
	})
	if l := c.LoggingConfig; l != nil {
		p.Logging = &model.LoggingConfig{
			LogFormat:           string(l.LogFormat),
			LogGroup:            aws.ToString(l.LogGroup),
			ApplicationLogLevel: string(l.ApplicationLogLevel),
			SystemLogLevel:      string(l.SystemLogLevel),
		}
		if p.Logging.LogFormat == "" {
			p.Logging.LogFormat = "Text"
		}
	}
	return p, nil
}

// ObservedFields lists the version-level fields L1 observes, by their json
// names in model.PublishedConfig, plus codeSha256 (the code of the version).
// L3 uses it to tell whether a RevisionId change is explained by something
// observable: if the RevisionId changed and none of these fields changed, the
// change is unobservable (for example env values, which are never persisted)
// and the drift reason is "revision changed: unobservable change (env values?)".
// A test keeps it in sync with model.PublishedConfig. It returns a copy.
func ObservedFields() []string {
	return []string{
		"runtime", "handler", "memoryMb", "timeoutSec", "layers", "envKeys", "snapStart", "role",
		"architectures", "vpcSubnetIds", "vpcSecurityGroupIds", "vpcIpv6AllowedForDualStack",
		"ephemeralStorageMb", "tracing", "deadLetter", "kmsKeyArn", "fileSystemConfigs", "logging",
		"codeSha256",
	}
}

func sortedCopy(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	out := slices.Clone(in)
	slices.Sort(out)
	return out
}

// provisioned reads the alias config into fs; no config leaves the fields empty.
func provisioned(ctx context.Context, r awsapi.LambdaReader, name, aliasName string, fs *model.FunctionSnapshot) error {
	out, err := call(ctx, name, "GetProvisionedConcurrencyConfig", func() (*lambda.GetProvisionedConcurrencyConfigOutput, error) {
		return r.GetProvisionedConcurrencyConfig(ctx, &lambda.GetProvisionedConcurrencyConfigInput{FunctionName: aws.String(name), Qualifier: aws.String(aliasName)})
	})
	if err != nil {
		var oe *Error
		var none *types.ProvisionedConcurrencyConfigNotFoundException
		if errors.As(err, &oe) && errors.As(oe.Err, &none) {
			return nil
		}
		return err
	}
	fs.ProvisionedConcurrency = out.RequestedProvisionedConcurrentExecutions
	fs.ProvisionedStatus = string(out.Status)
	fs.ProvisionedReason = aws.ToString(out.StatusReason)
	return nil
}

// asyncInvoke reads the event invoke config of the alias only (draft-deploy
// writes it there; the $LATEST one is ignored). Not found means no config (nil),
// after confirming that the function still exists.
func asyncInvoke(ctx context.Context, r awsapi.LambdaReader, name, aliasName string) (map[string]string, error) {
	out, err := call(ctx, name, "GetFunctionEventInvokeConfig", func() (*lambda.GetFunctionEventInvokeConfigOutput, error) {
		return r.GetFunctionEventInvokeConfig(ctx, &lambda.GetFunctionEventInvokeConfigInput{FunctionName: aws.String(name), Qualifier: aws.String(aliasName)})
	})
	if err != nil {
		if isNotFoundErr(err) {
			return nil, stillExists(ctx, r, name)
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
