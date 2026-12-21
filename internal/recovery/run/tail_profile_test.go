package run

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"runtime"
	"sort"
	"strings"
	"sync"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/lambda"
	lambdatypes "github.com/aws/aws-sdk-go-v2/service/lambda/types"

	apiv2 "github.com/Drafteame/draft-deploy/internal/httpapi"
	"github.com/Drafteame/draft-deploy/internal/recovery/awsapi"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/ratelimit"
	httpapisteps "github.com/Drafteame/draft-deploy/internal/recovery/steps/httpapi"
)

// The tail profile: a deploy shaped like the real dev smoke (4 functions, direct, code and memory changes, tags on one function,
// one HTTP API with a route per function, one SQS trigger, versions to prune), run with the real executor against the fake
// Lambda. Every call that reaches AWS (after the read cache) is attributed to the code that made it, so the budget of control
// plane calls per function is pinned per call site and not only in total.

// siteRec counts the calls that reach the (fake) AWS by operation and call site.
type siteRec struct {
	mu    sync.Mutex
	sites map[string]map[string]int // op -> site -> n
	peak  int
	now   int
	hook  func(op string) // called around every call (tests of the parallel parts)
}

func newSiteRec() *siteRec { return &siteRec{sites: map[string]map[string]int{}} }

// note records one call of op, attributed to the first frames of the production code that led to it.
func (r *siteRec) note(op string) {
	pcs := make([]uintptr, 32)
	n := runtime.Callers(3, pcs)
	frames := runtime.CallersFrames(pcs[:n])
	var chain []string
	for {
		f, more := frames.Next()
		name := f.Function
		if i := strings.Index(name, "draft-deploy/internal/"); i >= 0 && !strings.Contains(name, "_test") &&
			!strings.Contains(name, "/readcache.") && !strings.Contains(name, "/ratelimit.") && !strings.Contains(name, ".forEach") &&
			!strings.Contains(name, "engine.(*Engine)") && !strings.Contains(name, "recovery/engine.") {
			chain = append(chain, strings.TrimPrefix(name[i:], "draft-deploy/internal/"))
			if len(chain) == 3 {
				break
			}
		}
		if !more {
			break
		}
	}
	site := strings.Join(chain, " < ")
	r.mu.Lock()
	if r.sites[op] == nil {
		r.sites[op] = map[string]int{}
	}
	r.sites[op][site]++
	r.mu.Unlock()
}

func (r *siteRec) count(op string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := 0
	for _, c := range r.sites[op] {
		n += c
	}
	return n
}

func (r *siteRec) totals() map[string]int {
	out := map[string]int{}
	r.mu.Lock()
	defer r.mu.Unlock()
	for op, m := range r.sites {
		for _, c := range m {
			out[op] += c
		}
	}
	return out
}

func (r *siteRec) report() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	var ops []string
	for op := range r.sites {
		ops = append(ops, op)
	}
	sort.Strings(ops)
	var b strings.Builder
	for _, op := range ops {
		var sites []string
		for s := range r.sites[op] {
			sites = append(sites, s)
		}
		sort.Strings(sites)
		for _, s := range sites {
			fmt.Fprintf(&b, "%-30s %2d  %s\n", op, r.sites[op][s], s)
		}
	}
	return b.String()
}

// recLam is the Lambda client of the profile: every call is noted, then answered by the fake (or by the small in-memory
// stand-ins of the calls the fake does not have: ListAliases, the event source mappings and the permissions of a trigger).
type recLam struct {
	awsapi.Lambda
	rec *siteRec
	mu  *sync.Mutex
	esm *[]lambdatypes.EventSourceMappingConfiguration
	// aliasOf lists the aliases of a function (the fake has no ListAliases).
	aliasOf func(ctx context.Context, name string) ([]lambdatypes.AliasConfiguration, error)
	// pol is the fake that holds the resource policies (the fake Lambda).
	pol interface {
		GetPolicy(ctx context.Context, in *lambda.GetPolicyInput, o ...func(*lambda.Options)) (*lambda.GetPolicyOutput, error)
		AddPermission(ctx context.Context, in *lambda.AddPermissionInput, o ...func(*lambda.Options)) (*lambda.AddPermissionOutput, error)
		RemovePermission(ctx context.Context, in *lambda.RemovePermissionInput, o ...func(*lambda.Options)) (*lambda.RemovePermissionOutput, error)
	}
}

func (l *recLam) GetFunction(ctx context.Context, in *lambda.GetFunctionInput, o ...func(*lambda.Options)) (*lambda.GetFunctionOutput, error) {
	l.rec.note("GetFunction")
	return l.Lambda.GetFunction(ctx, in, o...)
}

func (l *recLam) GetAlias(ctx context.Context, in *lambda.GetAliasInput, o ...func(*lambda.Options)) (*lambda.GetAliasOutput, error) {
	l.rec.note("GetAlias")
	return l.Lambda.GetAlias(ctx, in, o...)
}

func (l *recLam) ListVersionsByFunction(ctx context.Context, in *lambda.ListVersionsByFunctionInput, o ...func(*lambda.Options)) (*lambda.ListVersionsByFunctionOutput, error) {
	l.rec.note("ListVersionsByFunction")
	return l.Lambda.ListVersionsByFunction(ctx, in, o...)
}

func (l *recLam) GetFunctionConcurrency(ctx context.Context, in *lambda.GetFunctionConcurrencyInput, o ...func(*lambda.Options)) (*lambda.GetFunctionConcurrencyOutput, error) {
	l.rec.note("GetFunctionConcurrency")
	return l.Lambda.GetFunctionConcurrency(ctx, in, o...)
}

func (l *recLam) GetProvisionedConcurrencyConfig(ctx context.Context, in *lambda.GetProvisionedConcurrencyConfigInput, o ...func(*lambda.Options)) (*lambda.GetProvisionedConcurrencyConfigOutput, error) {
	l.rec.note("GetProvisionedConcurrencyConfig")
	return l.Lambda.GetProvisionedConcurrencyConfig(ctx, in, o...)
}

func (l *recLam) GetFunctionEventInvokeConfig(ctx context.Context, in *lambda.GetFunctionEventInvokeConfigInput, o ...func(*lambda.Options)) (*lambda.GetFunctionEventInvokeConfigOutput, error) {
	l.rec.note("GetFunctionEventInvokeConfig")
	return l.Lambda.GetFunctionEventInvokeConfig(ctx, in, o...)
}

func (l *recLam) ListTags(ctx context.Context, in *lambda.ListTagsInput, o ...func(*lambda.Options)) (*lambda.ListTagsOutput, error) {
	l.rec.note("ListTags")
	return l.Lambda.ListTags(ctx, in, o...)
}

func (l *recLam) UpdateFunctionCode(ctx context.Context, in *lambda.UpdateFunctionCodeInput, o ...func(*lambda.Options)) (*lambda.UpdateFunctionCodeOutput, error) {
	l.rec.note("UpdateFunctionCode")
	return l.Lambda.UpdateFunctionCode(ctx, in, o...)
}

func (l *recLam) UpdateFunctionConfiguration(ctx context.Context, in *lambda.UpdateFunctionConfigurationInput, o ...func(*lambda.Options)) (*lambda.UpdateFunctionConfigurationOutput, error) {
	l.rec.note("UpdateFunctionConfiguration")
	return l.Lambda.UpdateFunctionConfiguration(ctx, in, o...)
}

func (l *recLam) PublishVersion(ctx context.Context, in *lambda.PublishVersionInput, o ...func(*lambda.Options)) (*lambda.PublishVersionOutput, error) {
	l.rec.note("PublishVersion")
	return l.Lambda.PublishVersion(ctx, in, o...)
}

func (l *recLam) UpdateAlias(ctx context.Context, in *lambda.UpdateAliasInput, o ...func(*lambda.Options)) (*lambda.UpdateAliasOutput, error) {
	l.rec.note("UpdateAlias")
	return l.Lambda.UpdateAlias(ctx, in, o...)
}

func (l *recLam) CreateAlias(ctx context.Context, in *lambda.CreateAliasInput, o ...func(*lambda.Options)) (*lambda.CreateAliasOutput, error) {
	l.rec.note("CreateAlias")
	return l.Lambda.CreateAlias(ctx, in, o...)
}

func (l *recLam) DeleteFunction(ctx context.Context, in *lambda.DeleteFunctionInput, o ...func(*lambda.Options)) (*lambda.DeleteFunctionOutput, error) {
	l.rec.note("DeleteFunction")
	if l.rec.hook != nil {
		l.rec.hook("DeleteFunction")
	}
	return l.Lambda.DeleteFunction(ctx, in, o...)
}

func (l *recLam) TagResource(ctx context.Context, in *lambda.TagResourceInput, o ...func(*lambda.Options)) (*lambda.TagResourceOutput, error) {
	l.rec.note("TagResource")
	return l.Lambda.TagResource(ctx, in, o...)
}

func (l *recLam) UntagResource(ctx context.Context, in *lambda.UntagResourceInput, o ...func(*lambda.Options)) (*lambda.UntagResourceOutput, error) {
	l.rec.note("UntagResource")
	return l.Lambda.UntagResource(ctx, in, o...)
}

func (l *recLam) ListAliases(ctx context.Context, in *lambda.ListAliasesInput, o ...func(*lambda.Options)) (*lambda.ListAliasesOutput, error) {
	l.rec.note("ListAliases")
	items, err := l.aliasOf(ctx, aws.ToString(in.FunctionName))
	return &lambda.ListAliasesOutput{Aliases: items}, err
}

func (l *recLam) ListEventSourceMappings(_ context.Context, in *lambda.ListEventSourceMappingsInput, _ ...func(*lambda.Options)) (*lambda.ListEventSourceMappingsOutput, error) {
	l.rec.note("ListEventSourceMappings")
	l.mu.Lock()
	defer l.mu.Unlock()
	var out []lambdatypes.EventSourceMappingConfiguration
	for _, m := range *l.esm {
		if in.EventSourceArn != nil && aws.ToString(m.EventSourceArn) != aws.ToString(in.EventSourceArn) {
			continue
		}
		if !strings.HasPrefix(aws.ToString(in.FunctionName), strings.SplitN(aws.ToString(m.FunctionArn), ":", 8)[6]) {
			continue
		}
		out = append(out, m)
	}
	return &lambda.ListEventSourceMappingsOutput{EventSourceMappings: out}, nil
}

func (l *recLam) CreateEventSourceMapping(_ context.Context, in *lambda.CreateEventSourceMappingInput, _ ...func(*lambda.Options)) (*lambda.CreateEventSourceMappingOutput, error) {
	l.rec.note("CreateEventSourceMapping")
	l.mu.Lock()
	defer l.mu.Unlock()
	m := lambdatypes.EventSourceMappingConfiguration{UUID: aws.String(fmt.Sprintf("u-%d", len(*l.esm))), EventSourceArn: in.EventSourceArn,
		FunctionArn: aws.String("arn:aws:lambda:" + rRegion + ":" + rAccount + ":function:" + aws.ToString(in.FunctionName)), BatchSize: in.BatchSize}
	*l.esm = append(*l.esm, m)
	return &lambda.CreateEventSourceMappingOutput{UUID: m.UUID}, nil
}

func (l *recLam) UpdateEventSourceMapping(_ context.Context, in *lambda.UpdateEventSourceMappingInput, _ ...func(*lambda.Options)) (*lambda.UpdateEventSourceMappingOutput, error) {
	l.rec.note("UpdateEventSourceMapping")
	return &lambda.UpdateEventSourceMappingOutput{UUID: in.UUID}, nil
}

func (l *recLam) DeleteEventSourceMapping(_ context.Context, in *lambda.DeleteEventSourceMappingInput, _ ...func(*lambda.Options)) (*lambda.DeleteEventSourceMappingOutput, error) {
	l.rec.note("DeleteEventSourceMapping")
	return &lambda.DeleteEventSourceMappingOutput{UUID: in.UUID}, nil
}

func (l *recLam) GetPolicy(ctx context.Context, in *lambda.GetPolicyInput, o ...func(*lambda.Options)) (*lambda.GetPolicyOutput, error) {
	l.rec.note("GetPolicy")
	return l.pol.GetPolicy(ctx, in, o...)
}

func (l *recLam) AddPermission(ctx context.Context, in *lambda.AddPermissionInput, o ...func(*lambda.Options)) (*lambda.AddPermissionOutput, error) {
	l.rec.note("AddPermission")
	return l.pol.AddPermission(ctx, in, o...)
}

func (l *recLam) RemovePermission(ctx context.Context, in *lambda.RemovePermissionInput, o ...func(*lambda.Options)) (*lambda.RemovePermissionOutput, error) {
	l.rec.note("RemovePermission")
	return l.pol.RemovePermission(ctx, in, o...)
}

// apiPerms is the Lambda permission client of the HTTP API (production: its own Lambda client, outside the limiter).
type apiPerms struct{ l *recLam }

func (p apiPerms) GetAliasPolicy(ctx context.Context, fn, alias string) ([]byte, error) {
	out, err := p.l.GetPolicy(ctx, &lambda.GetPolicyInput{FunctionName: aws.String(fn), Qualifier: aws.String(alias)})
	var nf *lambdatypes.ResourceNotFoundException
	if errors.As(err, &nf) {
		return []byte(`{"Statement":[]}`), nil
	}
	if err != nil {
		return nil, err
	}
	return []byte(aws.ToString(out.Policy)), nil
}

func (p apiPerms) AddAPIGatewayPermission(ctx context.Context, fn, alias, api, sid string) error {
	_, err := p.l.AddPermission(ctx, &lambda.AddPermissionInput{
		FunctionName: aws.String(fn), Qualifier: aws.String(alias), StatementId: aws.String(sid), Action: aws.String("lambda:InvokeFunction"),
		Principal: aws.String("apigateway.amazonaws.com"), SourceArn: aws.String("arn:aws:execute-api:" + rRegion + ":" + rAccount + ":" + api + "/*/*"),
	})
	return err
}

// memGW is a minimal HTTP API (one API with its $default stage).
type memGW struct {
	mu     sync.Mutex
	active string
	n      int
}

const tailAPIID = "api1"

func (g *memGW) ListAPIs(context.Context, string) (apiv2.APIPage, error) {
	return apiv2.APIPage{Items: []apiv2.API{{ID: tailAPIID, Name: "svc-dev", ManagedBy: "draft-deploy"}}}, nil
}

func (g *memGW) GetStage(context.Context, string, string) (apiv2.Observed, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	return apiv2.Observed{Stage: "$default", AutoDeploy: false, ActiveDeployment: g.active}, nil
}
func (g *memGW) ListRoutes(context.Context, string, string) (apiv2.RoutePage, error) {
	return apiv2.RoutePage{}, nil
}

func (g *memGW) GetIntegration(context.Context, string, string) (apiv2.ObservedIntegration, error) {
	return apiv2.ObservedIntegration{}, nil
}
func (g *memGW) UpdateStageAutoDeploy(context.Context, string, string, bool, string) error {
	return nil
}
func (g *memGW) ReimportAPI(context.Context, string, []byte) ([]string, error) { return nil, nil }
func (g *memGW) CreateDeployment(context.Context, string, string) (string, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.n++
	return fmt.Sprintf("d-%d", g.n), nil
}

func (g *memGW) PromoteStage(_ context.Context, _, _, dep string) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.active = dep
	return nil
}

// tailEnv is the scenario: 4 functions a..d (the real smoke), a package that changes the code and the memory of each, tags on
// a, an SQS trigger on a, an HTTP API with a route per function, and extra versions on a, b and c for the prune to delete.
type tailEnv struct {
	*env
	rec   *siteRec
	lam   *recLam
	gw    *memGW
	deps  Deps
	input Input
}

var tailKeys = []string{"a", "b", "c", "d"}

func newTailEnv(t *testing.T, mutate func(*Input)) *tailEnv { return newTailEnvLimited(t, mutate, nil) }

// newTailEnvLimited is newTailEnv with every Lambda call of the steps AND of the observation going through lim.
func newTailEnvLimited(t *testing.T, mutate func(*Input), lim *ratelimit.Limiter) *tailEnv {
	t.Helper()
	e := newEnv(t)
	for _, k := range tailKeys {
		e.serverlessFn(k, "code-"+k)
	}
	e.seedService()
	for _, k := range []string{"a", "b", "c"} {
		publishN(t, e, k, 3)
	}
	rec := newSiteRec()
	esm := []lambdatypes.EventSourceMappingConfiguration{}
	mu := &sync.Mutex{}
	te := &tailEnv{env: e, rec: rec, gw: &memGW{active: "d-0"}}
	arn := "arn:aws:sqs:" + rRegion + ":" + rAccount + ":q1"
	esm = append(esm, lambdatypes.EventSourceMappingConfiguration{UUID: aws.String("u-0"), EventSourceArn: aws.String(arn),
		FunctionArn: aws.String("arn:aws:lambda:" + rRegion + ":" + rAccount + ":function:" + e.names["a"] + ":live"), BatchSize: aws.Int32(5)})
	d := profileDepsWrapped(e, func(inner awsapi.Lambda) awsapi.Lambda {
		te.lam = &recLam{Lambda: inner, rec: rec, mu: mu, esm: &esm, pol: e.lam, aliasOf: func(ctx context.Context, name string) ([]lambdatypes.AliasConfiguration, error) {
			out, err := e.lam.GetAlias(ctx, &lambda.GetAliasInput{FunctionName: aws.String(name), Name: aws.String("live")})
			if err != nil {
				return nil, err
			}
			return []lambdatypes.AliasConfiguration{{Name: aws.String("live"), FunctionVersion: out.FunctionVersion}}, nil
		}}
		if lim != nil {
			return ratelimit.WrapLambda(lim, te.lam)
		}
		return te.lam
	})
	d.Clients.Aliases = te.lam
	d.Clients.Lifecycle = te.lam
	d.Clients.Triggers = te.lam
	d.Clients.Permissions = te.lam
	d.Clients.APIPerms = apiPerms{te.lam}
	d.Clients.API = te.gw
	te.deps = d

	var fns []pkgFn
	for _, k := range tailKeys {
		cfg := baseConfig()
		cfg["memorySize"] = set(256)
		if k == "a" {
			cfg["tags"] = set(map[string]string{"team": "x"})
			cfg["events"] = set([]map[string]any{{"sqs": map[string]any{"arn": arn, "batchSize": 10}}})
		}
		fns = append(fns, pkgFn{key: k, code: "code2-" + k, config: cfg})
	}
	in := e.execInput(e.uploadPkg(i64(1), fns...), "x1")
	in.KeepVersions = 2
	in.Rollout.Steps = []int{100}
	var routes []apiv2.Route
	for _, k := range tailKeys {
		routes = append(routes, apiv2.Route{Key: "GET /" + k, Method: "GET", Path: "/" + k, FunctionName: e.names[k],
			FunctionARN: "arn:aws:lambda:" + rRegion + ":" + rAccount + ":function:" + e.names[k] + ":live"})
	}
	in.HTTPAPI = &httpapisteps.ReconcileInput{Desired: apiv2.Desired{APIID: tailAPIID, Name: "svc-dev", AccountID: rAccount, Region: rRegion,
		Stage: "$default", Owned: true, Routes: routes, OpenAPI: []byte(`{"openapi":"3.0.1"}`), Hash: "h1"}, Revision: "rev"}
	if mutate != nil {
		mutate(&in)
	}
	te.input = in
	return te
}

// run executes the scenario and returns the result.
func (te *tailEnv) run(t *testing.T) *Result {
	t.Helper()
	s, err := Run(t.Context(), te.deps, te.input)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	t.Cleanup(func() { s.Finish(nil) })
	res, err := s.Execute()
	if err != nil || res.Status != model.OpSucceeded {
		t.Fatalf("deploy: %v %+v", err, res)
	}
	return res
}

// controlCalls sums the control plane calls (what the limiter's control bucket counts).
func controlCalls(totals map[string]int) (control, getFunction, getPolicy int) {
	for op, c := range totals {
		switch ratelimit.ClassOf(op) {
		case ratelimit.ClassControl:
			control += c
		case ratelimit.ClassGetFunction:
			getFunction += c
		case ratelimit.ClassGetPolicy:
			getPolicy += c
		}
	}
	return
}

// maxControlCallsPerFunctionFirstDeploy is the documented budget of the FIRST deploy of a service (permissions of the HTTP API,
// tags, trigger mappings, versions to prune): 63 calls for 4 functions = 15.75 per function (62 = 15.5 accepted by the owner, plus the read of the unqualified function that only the first deploy after the onboarding makes, DEV-1390). The budget of
// a steady-state deploy stays maxControlCallsPerFunction (14, the 5-stage progressive plan; 12.6 was the parity figure with main; pinned by TestRateLimitProfile on the code-only
// profile, 12.5 in the tail scenario without the AddPermission of the HTTP API). The two rules that would cut more (the move
// reading the plan's alias, patching the cached version list at publish) change decisions and were declined.
const maxControlCallsPerFunctionFirstDeploy = 15.75

// tailProfile is what the scenario makes, per operation: 63 control plane calls (15.75 per function, 28 of them the writes of the
// deploy), 57 GetFunction and 4 GetPolicy. Every read in it is justified (see docs/recovery/RATE-LIMIT.md, "The tail"): the
// plan's and the final observation of each function (GetAlias x2, the plan's ListVersionsByFunction, PC and async), the alias
// read of the move (RevisionId and drift), the versions and aliases the prune decides its deletes with, the mappings the trigger
// step updates and removes, the policy the HTTP API checks. A change that moves a number here is a decision: update this table
// and the docs together.
var tailProfile = map[string]int{
	"AddPermission": 4, "DeleteFunction": 6, "GetAlias": 12, "GetFunction": 57, "GetFunctionEventInvokeConfig": 4, "GetPolicy": 4,
	"GetProvisionedConcurrencyConfig": 4, "ListAliases": 3, "ListEventSourceMappings": 3, "ListTags": 1, "ListVersionsByFunction": 8,
	"PublishVersion": 4, "TagResource": 1, "UpdateAlias": 4, "UpdateEventSourceMapping": 1, "UpdateFunctionCode": 4, "UpdateFunctionConfiguration": 4,
}

// TestTailProfile runs the scenario of the real smoke and pins the calls per operation, whatever the pool. It also logs the
// attribution of every call to its call site (go test -v -run TestTailProfile).
func TestTailProfile(t *testing.T) {
	for _, concurrency := range []int{1, 4} {
		t.Run(fmt.Sprintf("concurrency %d", concurrency), func(t *testing.T) {
			te := newTailEnv(t, func(in *Input) { in.Concurrency = concurrency })
			te.run(t)
			totals := te.rec.totals()
			control, gf, gp := controlCalls(totals)
			t.Logf("calls per site:\n%s", te.rec.report())
			t.Logf("control plane %d (%.2f per function), GetFunction %d, GetPolicy %d", control, float64(control)/4, gf, gp)
			if per := float64(control) / 4; per > maxControlCallsPerFunctionFirstDeploy {
				t.Errorf("%.2f control plane calls per function in the first deploy, the documented budget is %.1f", per, maxControlCallsPerFunctionFirstDeploy)
			}
			if !maps.Equal(totals, tailProfile) {
				t.Errorf("calls per operation %v, want %v", totals, tailProfile)
			}
		})
	}
}
