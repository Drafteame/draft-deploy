// Package readcache removes repeated Lambda control plane reads inside ONE
// deploy of ONE process (the account quota of 15 req/s is shared by every
// parallel deploy, so every read counts).
//
// It caches three reads and nothing else:
//
//   - ListVersionsByFunction: the observation, the publish step and the prune
//     all list the versions of a function. The entry of a function is dropped
//     when something can change the set of published versions (PublishVersion,
//     DeleteFunction, CreateFunction, UpdateFunctionCode with Publish).
//     $LATEST appears in the list too and its entry is NOT kept fresh by
//     UpdateFunctionCode/UpdateFunctionConfiguration: every caller ignores it
//     (observe and steps/lambda drop it, prune only keeps the numbers).
//   - GetFunctionEventInvokeConfig (async invoke), result or "not found": dropped
//     by Put/DeleteFunctionEventInvokeConfig, DeleteFunction and CreateFunction.
//   - GetProvisionedConcurrencyConfig, ONLY the "no config" answer: a config that
//     exists changes by itself (IN_PROGRESS to READY, an alias move re-provisions
//     it), so it is always read again. Dropped by Put/DeleteProvisionedConcurrencyConfig,
//     DeleteFunction and CreateFunction.
//
// Not cached, on purpose: GetFunction (its own, larger quota; settle polls and the
// final observation must see AWS), GetAlias (the alias is what the deploy moves and
// what the RevisionId guard needs fresh) and GetPolicy (its RevisionId guards
// AddPermission and moves with many other operations).
//
// A write drops the entries of its function before AND after it is sent, and
// whatever its outcome (a lost response may have applied). A read that started
// before a write and ends after it is not stored. The cache lives as long as the
// deploy that made it: a new Cache per run.
package readcache

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"sync"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/lambda"
	"github.com/aws/aws-sdk-go-v2/service/lambda/types"

	"github.com/Drafteame/draft-deploy/internal/recovery/awsapi"
)

// Cache is shared by every client of one deploy.
type Cache struct {
	mu sync.Mutex
	fn map[string]*entry
	// hits and misses count the cached reads, for tests and telemetry.
	hits, misses map[string]int
}

type entry struct {
	gen      uint64 // bumped by every invalidation
	versions map[string]*lambda.ListVersionsByFunctionOutput
	async    map[string]asyncAnswer
	noPC     map[string]error
}

type asyncAnswer struct {
	out *lambda.GetFunctionEventInvokeConfigOutput
	err error
}

// New returns an empty cache.
func New() *Cache {
	return &Cache{fn: map[string]*entry{}, hits: map[string]int{}, misses: map[string]int{}}
}

// Hits is how many times an op ("ListVersionsByFunction", ...) was served from the cache.
func (c *Cache) Hits(op string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.hits[op]
}

// Misses is how many times an op went to AWS through the cache.
func (c *Cache) Misses(op string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.misses[op]
}

// base is the function name of a name, ARN or "name:qualifier".
func base(name string) string {
	if strings.HasPrefix(name, "arn:") {
		if p := strings.Split(name, ":"); len(p) >= 7 {
			return p[6]
		}
	}
	if i := strings.IndexByte(name, ':'); i > 0 && !strings.HasPrefix(name, "arn:") {
		return name[:i]
	}
	return name
}

func (c *Cache) entryLocked(fn string) *entry {
	e := c.fn[fn]
	if e == nil {
		e = &entry{versions: map[string]*lambda.ListVersionsByFunctionOutput{}, async: map[string]asyncAnswer{}, noPC: map[string]error{}}
		c.fn[fn] = e
	}
	return e
}

type kind int

const (
	kVersions kind = 1 << iota
	kAsync
	kPC
	kAll = kVersions | kAsync | kPC
)

func (c *Cache) drop(name string, k kind) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e := c.entryLocked(base(name))
	e.gen++
	if k&kVersions != 0 {
		clear(e.versions)
	}
	if k&kAsync != 0 {
		clear(e.async)
	}
	if k&kPC != 0 {
		clear(e.noPC)
	}
}

func marker(m *string) string { return aws.ToString(m) }

// ReadLambda returns a LambdaReader whose three cached reads go through c. Reads
// are not retried here: inner owns that.
func (c *Cache) ReadLambda(inner awsapi.LambdaReader) awsapi.LambdaReader {
	return &reader{LambdaReader: inner, c: c}
}

// Lambda returns an awsapi.Lambda: the cached reads of ReadLambda and writes that
// drop what they change.
func (c *Cache) Lambda(inner awsapi.Lambda) awsapi.Lambda {
	return &writer{reader: reader{LambdaReader: inner, c: c}, w: inner}
}

type reader struct {
	awsapi.LambdaReader
	c *Cache
}

func (r *reader) ListVersionsByFunction(ctx context.Context, in *lambda.ListVersionsByFunctionInput, o ...func(*lambda.Options)) (*lambda.ListVersionsByFunctionOutput, error) {
	const op = "ListVersionsByFunction"
	fn := base(aws.ToString(in.FunctionName))
	key := marker(in.Marker) + "|" + itoa(in.MaxItems)
	r.c.mu.Lock()
	e := r.c.entryLocked(fn)
	if out, ok := e.versions[key]; ok {
		r.c.hits[op]++
		r.c.mu.Unlock()
		return out, nil
	}
	gen := e.gen
	r.c.misses[op]++
	r.c.mu.Unlock()
	out, err := r.LambdaReader.ListVersionsByFunction(ctx, in, o...)
	if err == nil {
		r.c.mu.Lock()
		if e := r.c.entryLocked(fn); e.gen == gen {
			e.versions[key] = out
		}
		r.c.mu.Unlock()
	}
	return out, err
}

func (r *reader) GetFunctionEventInvokeConfig(ctx context.Context, in *lambda.GetFunctionEventInvokeConfigInput, o ...func(*lambda.Options)) (*lambda.GetFunctionEventInvokeConfigOutput, error) {
	const op = "GetFunctionEventInvokeConfig"
	fn := base(aws.ToString(in.FunctionName))
	key := aws.ToString(in.Qualifier)
	r.c.mu.Lock()
	e := r.c.entryLocked(fn)
	if a, ok := e.async[key]; ok {
		r.c.hits[op]++
		r.c.mu.Unlock()
		return a.out, a.err
	}
	gen := e.gen
	r.c.misses[op]++
	r.c.mu.Unlock()
	out, err := r.LambdaReader.GetFunctionEventInvokeConfig(ctx, in, o...)
	var nf *types.ResourceNotFoundException
	if err == nil || errors.As(err, &nf) {
		r.c.mu.Lock()
		if e := r.c.entryLocked(fn); e.gen == gen {
			e.async[key] = asyncAnswer{out: out, err: err}
		}
		r.c.mu.Unlock()
	}
	return out, err
}

func (r *reader) GetProvisionedConcurrencyConfig(ctx context.Context, in *lambda.GetProvisionedConcurrencyConfigInput, o ...func(*lambda.Options)) (*lambda.GetProvisionedConcurrencyConfigOutput, error) {
	const op = "GetProvisionedConcurrencyConfig"
	fn := base(aws.ToString(in.FunctionName))
	key := aws.ToString(in.Qualifier)
	r.c.mu.Lock()
	e := r.c.entryLocked(fn)
	if err, ok := e.noPC[key]; ok {
		r.c.hits[op]++
		r.c.mu.Unlock()
		return nil, err
	}
	gen := e.gen
	r.c.misses[op]++
	r.c.mu.Unlock()
	out, err := r.LambdaReader.GetProvisionedConcurrencyConfig(ctx, in, o...)
	var none *types.ProvisionedConcurrencyConfigNotFoundException
	if errors.As(err, &none) {
		r.c.mu.Lock()
		if e := r.c.entryLocked(fn); e.gen == gen {
			e.noPC[key] = err
		}
		r.c.mu.Unlock()
	}
	return out, err
}

func itoa(p *int32) string {
	if p == nil {
		return ""
	}
	return strconv.Itoa(int(*p))
}

type writer struct {
	reader
	w awsapi.LambdaWriter
}

// around drops what the write of fn changes before it is sent and after it ends,
// whatever the outcome.
func around[T any](c *Cache, name string, k kind, f func() (*T, error)) (*T, error) {
	c.drop(name, k)
	out, err := f()
	c.drop(name, k)
	return out, err
}

func (w *writer) CreateFunction(ctx context.Context, in *lambda.CreateFunctionInput, o ...func(*lambda.Options)) (*lambda.CreateFunctionOutput, error) {
	return around(w.c, aws.ToString(in.FunctionName), kAll, func() (*lambda.CreateFunctionOutput, error) { return w.w.CreateFunction(ctx, in, o...) })
}

func (w *writer) DeleteFunction(ctx context.Context, in *lambda.DeleteFunctionInput, o ...func(*lambda.Options)) (*lambda.DeleteFunctionOutput, error) {
	name, ver := aws.ToString(in.FunctionName), aws.ToString(in.Qualifier)
	if ver == "" {
		return around(w.c, name, kAll, func() (*lambda.DeleteFunctionOutput, error) { return w.w.DeleteFunction(ctx, in, o...) })
	}
	// One version deleted: the version lists LOSE that entry (patched, not dropped: the prune deletes
	// several and the close lists again otherwise); a failed call may have applied, so it drops them.
	w.c.mu.Lock()
	w.c.entryLocked(base(name)).gen++ // a list read in flight is not stored
	w.c.mu.Unlock()
	out, err := w.w.DeleteFunction(ctx, in, o...)
	if err != nil {
		w.c.drop(name, kVersions)
		return out, err
	}
	w.c.mu.Lock()
	e := w.c.entryLocked(base(name))
	e.gen++
	for k, l := range e.versions {
		cp := *l
		cp.Versions = nil
		for _, v := range l.Versions {
			if aws.ToString(v.Version) != ver {
				cp.Versions = append(cp.Versions, v)
			}
		}
		e.versions[k] = &cp
	}
	w.c.mu.Unlock()
	return out, nil
}

func (w *writer) UpdateFunctionCode(ctx context.Context, in *lambda.UpdateFunctionCodeInput, o ...func(*lambda.Options)) (*lambda.UpdateFunctionCodeOutput, error) {
	k := kind(0)
	if in.Publish {
		k = kVersions
	}
	return around(w.c, aws.ToString(in.FunctionName), k, func() (*lambda.UpdateFunctionCodeOutput, error) { return w.w.UpdateFunctionCode(ctx, in, o...) })
}

func (w *writer) PublishVersion(ctx context.Context, in *lambda.PublishVersionInput, o ...func(*lambda.Options)) (*lambda.PublishVersionOutput, error) {
	return around(w.c, aws.ToString(in.FunctionName), kVersions, func() (*lambda.PublishVersionOutput, error) { return w.w.PublishVersion(ctx, in, o...) })
}

func (w *writer) PutProvisionedConcurrencyConfig(ctx context.Context, in *lambda.PutProvisionedConcurrencyConfigInput, o ...func(*lambda.Options)) (*lambda.PutProvisionedConcurrencyConfigOutput, error) {
	return around(w.c, aws.ToString(in.FunctionName), kPC, func() (*lambda.PutProvisionedConcurrencyConfigOutput, error) {
		return w.w.PutProvisionedConcurrencyConfig(ctx, in, o...)
	})
}

func (w *writer) DeleteProvisionedConcurrencyConfig(ctx context.Context, in *lambda.DeleteProvisionedConcurrencyConfigInput, o ...func(*lambda.Options)) (*lambda.DeleteProvisionedConcurrencyConfigOutput, error) {
	return around(w.c, aws.ToString(in.FunctionName), kPC, func() (*lambda.DeleteProvisionedConcurrencyConfigOutput, error) {
		return w.w.DeleteProvisionedConcurrencyConfig(ctx, in, o...)
	})
}

func (w *writer) PutFunctionEventInvokeConfig(ctx context.Context, in *lambda.PutFunctionEventInvokeConfigInput, o ...func(*lambda.Options)) (*lambda.PutFunctionEventInvokeConfigOutput, error) {
	return around(w.c, aws.ToString(in.FunctionName), kAsync, func() (*lambda.PutFunctionEventInvokeConfigOutput, error) {
		return w.w.PutFunctionEventInvokeConfig(ctx, in, o...)
	})
}

func (w *writer) DeleteFunctionEventInvokeConfig(ctx context.Context, in *lambda.DeleteFunctionEventInvokeConfigInput, o ...func(*lambda.Options)) (*lambda.DeleteFunctionEventInvokeConfigOutput, error) {
	return around(w.c, aws.ToString(in.FunctionName), kAsync, func() (*lambda.DeleteFunctionEventInvokeConfigOutput, error) {
		return w.w.DeleteFunctionEventInvokeConfig(ctx, in, o...)
	})
}

// The writes below change nothing the cache holds.

func (w *writer) UpdateFunctionConfiguration(ctx context.Context, in *lambda.UpdateFunctionConfigurationInput, o ...func(*lambda.Options)) (*lambda.UpdateFunctionConfigurationOutput, error) {
	return w.w.UpdateFunctionConfiguration(ctx, in, o...)
}

func (w *writer) CreateAlias(ctx context.Context, in *lambda.CreateAliasInput, o ...func(*lambda.Options)) (*lambda.CreateAliasOutput, error) {
	return w.w.CreateAlias(ctx, in, o...)
}

func (w *writer) UpdateAlias(ctx context.Context, in *lambda.UpdateAliasInput, o ...func(*lambda.Options)) (*lambda.UpdateAliasOutput, error) {
	return w.w.UpdateAlias(ctx, in, o...)
}

func (w *writer) PutFunctionConcurrency(ctx context.Context, in *lambda.PutFunctionConcurrencyInput, o ...func(*lambda.Options)) (*lambda.PutFunctionConcurrencyOutput, error) {
	return w.w.PutFunctionConcurrency(ctx, in, o...)
}

func (w *writer) DeleteFunctionConcurrency(ctx context.Context, in *lambda.DeleteFunctionConcurrencyInput, o ...func(*lambda.Options)) (*lambda.DeleteFunctionConcurrencyOutput, error) {
	return w.w.DeleteFunctionConcurrency(ctx, in, o...)
}

func (w *writer) TagResource(ctx context.Context, in *lambda.TagResourceInput, o ...func(*lambda.Options)) (*lambda.TagResourceOutput, error) {
	return w.w.TagResource(ctx, in, o...)
}

func (w *writer) UntagResource(ctx context.Context, in *lambda.UntagResourceInput, o ...func(*lambda.Options)) (*lambda.UntagResourceOutput, error) {
	return w.w.UntagResource(ctx, in, o...)
}
