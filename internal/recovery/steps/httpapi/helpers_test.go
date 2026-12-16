package httpapi_test

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/aws/smithy-go"

	"github.com/Drafteame/draft-deploy/internal/config"
	apiv2 "github.com/Drafteame/draft-deploy/internal/httpapi"
	"github.com/Drafteame/draft-deploy/internal/recovery/engine"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/steps/httpapi"
	"github.com/Drafteame/draft-deploy/internal/recovery/store"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry"
	"github.com/Drafteame/draft-deploy/internal/recovery/testkit/fakes"
	fakeddb "github.com/Drafteame/draft-deploy/internal/recovery/testkit/fault"
)

const (
	table = "recovery-test"
	opID  = "op-1"
	// secret is a sentinel (a domain, a path): it must reach AWS and nothing else.
	secret  = "sentinel-7f3a9c1e.example.com"
	apiID   = "api-1"
	account = "123456789012"
	region  = "us-east-1"
)

var pk = model.PartitionKey("123456789012", "us-east-1", "svc", "dev")

func init() { telemetry.RegisterLostResponse(fakes.ErrResponseLost) }

type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) Sleep(ctx context.Context, d time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
	return nil
}

// eventLog is one shared order for guards and AWS calls.
type eventLog struct {
	mu sync.Mutex
	ev []string
}

func (l *eventLog) add(s string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.ev = append(l.ev, s)
}

func (l *eventLog) get() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.ev...)
}

// recLease logs the guard; the engine and the step both call it.
type recLease struct {
	*store.Lease
	log *eventLog
}

func (l *recLease) Guard() error {
	l.log.add("guard")
	return l.Lease.Guard()
}

type env struct {
	t     *testing.T
	clock *fakeClock
	store *store.Store
	lease *recLease
	log   *eventLog
	gw    *fakeGW
	perms *fakePerms
}

func newEnv(t *testing.T) *env {
	t.Helper()
	e := &env{t: t, clock: &fakeClock{now: time.Date(2026, 1, 1, 10, 0, 0, 0, time.UTC)}, log: &eventLog{}}
	ddb := fakeddb.NewDynamoDB(table)
	ddb.Now = e.clock.Now
	s, err := store.New(ddb, table, store.WithClock(e.clock.Now))
	if err != nil {
		t.Fatal(err)
	}
	e.store = s
	if err := s.Do(t.Context(), store.Create(model.State{
		Key: model.Key{PK: pk, SK: model.SKState}, Availability: model.AvailabilityAvailable, Generation: 12, LeaseEpoch: 3,
	})); err != nil {
		t.Fatal(err)
	}
	owner, err := store.NewOwner(4801, 1, "exec-a")
	if err != nil {
		t.Fatal(err)
	}
	l, err := s.Acquire(t.Context(), pk, owner, 12, opID)
	if err != nil {
		t.Fatal(err)
	}
	e.lease = &recLease{Lease: l, log: e.log}
	e.gw = newFakeGW(e.log)
	e.perms = &fakePerms{log: e.log}
	return e
}

func (e *env) engine() *engine.Engine {
	e.t.Helper()
	en, err := engine.New(e.t.Context(), engine.Config{
		PK: pk, OpID: opID, ExecutionID: "exec-a", Lease: e.lease, Steps: e.store, Clock: e.clock,
		Retry: engine.Policy{Rand: func() float64 { return 0 }},
	})
	if err != nil {
		e.t.Fatal(err)
	}
	return en
}

func (e *env) steps(en httpapi.Runner) *httpapi.Steps {
	e.t.Helper()
	s, err := httpapi.New(httpapi.Config{Engine: en, API: e.gw, Permissions: e.perms, Ledger: e.store, PK: pk, OpID: opID, Guard: e.lease.Guard})
	if err != nil {
		e.t.Fatal(err)
	}
	return s
}

func (e *env) ledger() []model.Step {
	e.t.Helper()
	rows, err := e.store.ListSteps(e.t.Context(), pk, opID)
	if err != nil {
		e.t.Fatal(err)
	}
	return rows
}

// fakeGW is an in-memory HTTP API (one API, its $default stage, a domain).
type fakeGW struct {
	mu        sync.Mutex
	log       *eventLog
	failOn    map[string]error
	failAfter map[string]int
	calls     map[string]int

	apis         []apiv2.API
	active       string
	autoDeploy   bool
	deployments  int
	definition   string
	promotedTo   []string
	mappings     []apiv2.ObservedMapping
	domainExists bool
}

func newFakeGW(log *eventLog) *fakeGW {
	return &fakeGW{
		log: log, apis: []apiv2.API{{ID: apiID, Name: "dev-svc", ManagedBy: config.ManagedBy}},
		active: "d-0", autoDeploy: true, domainExists: true, calls: map[string]int{},
	}
}

func (f *fakeGW) hit(name string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls[name]++
	f.log.add(name)
	if n := f.failAfter[name]; n > 0 {
		f.failAfter[name]--
		return nil
	}
	if err := f.failOn[name]; err != nil {
		delete(f.failOn, name)
		return err
	}
	return nil
}

func (f *fakeGW) count(name string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls[name]
}

func (f *fakeGW) activeDeployment() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.active
}

func (f *fakeGW) ListAPIs(context.Context, string) (apiv2.APIPage, error) {
	if err := f.hit("ListAPIs"); err != nil {
		return apiv2.APIPage{}, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	return apiv2.APIPage{Items: append([]apiv2.API(nil), f.apis...)}, nil
}

func (f *fakeGW) GetStage(context.Context, string, string) (apiv2.Observed, error) {
	if err := f.hit("GetStage"); err != nil {
		return apiv2.Observed{}, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	return apiv2.Observed{Stage: "$default", AutoDeploy: f.autoDeploy, ActiveDeployment: f.active}, nil
}

func (f *fakeGW) ListRoutes(context.Context, string, string) (apiv2.RoutePage, error) {
	return apiv2.RoutePage{}, f.hit("ListRoutes")
}

func (f *fakeGW) GetIntegration(context.Context, string, string) (apiv2.ObservedIntegration, error) {
	return apiv2.ObservedIntegration{}, f.hit("GetIntegration")
}

// UpdateStageAutoDeploy refuses, as API Gateway answered for a stage created by Serverless (AutoDeploy on,
// serving a deployment), a call that turns AutoDeploy off without the deployment the stage serves.
func (f *fakeGW) UpdateStageAutoDeploy(_ context.Context, _, _ string, on bool, deploymentID string) error {
	if err := f.hit("UpdateStageAutoDeploy"); err != nil {
		return err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if !on && f.autoDeploy && f.active != "" && deploymentID != f.active {
		return &smithy.GenericAPIError{Code: "BadRequestException", Message: "stage serves deployment " + f.active + ", UpdateStage sent " + deploymentID}
	}
	f.autoDeploy = on
	return nil
}

func (f *fakeGW) ReimportAPI(_ context.Context, _ string, doc []byte) ([]string, error) {
	if err := f.hit("ReimportAPI"); err != nil {
		return nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.definition = string(doc)
	return nil, nil
}

func (f *fakeGW) CreateDeployment(context.Context, string, string) (string, error) {
	if err := f.hit("CreateDeployment"); err != nil {
		return "", err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.deployments++
	return fmt.Sprintf("d-%d", f.deployments), nil
}

func (f *fakeGW) PromoteStage(_ context.Context, _, _, deployment string) error {
	if err := f.hit("PromoteStage"); err != nil {
		return err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.active = deployment
	f.promotedTo = append(f.promotedTo, deployment)
	return nil
}

func (f *fakeGW) GetDomain(context.Context, string) error {
	return f.hit("GetDomain")
}

func (f *fakeGW) ListAPIMappings(context.Context, string, string) (apiv2.MappingPage, error) {
	if err := f.hit("ListAPIMappings"); err != nil {
		return apiv2.MappingPage{}, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	return apiv2.MappingPage{Items: append([]apiv2.ObservedMapping(nil), f.mappings...)}, nil
}

func (f *fakeGW) CreateAPIMapping(_ context.Context, m apiv2.MappingSpec) (string, error) {
	if err := f.hit("CreateAPIMapping"); err != nil {
		return "", err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.mappings = append(f.mappings, apiv2.ObservedMapping{ID: "m-1", DomainName: m.DomainName, Key: m.Key, APIID: m.APIID, Stage: m.Stage})
	return "m-1", nil
}

// fakePerms is the Lambda resource policy of the aliases.
type fakePerms struct {
	mu         sync.Mutex
	log        *eventLog
	statements []map[string]any
	failOn     map[string]error
}

func (p *fakePerms) GetAliasPolicy(context.Context, string, string) ([]byte, error) {
	p.log.add("GetAliasPolicy")
	p.mu.Lock()
	defer p.mu.Unlock()
	return json.Marshal(map[string]any{"Statement": p.statements})
}

func (p *fakePerms) AddAPIGatewayPermission(_ context.Context, fn, alias, api, sid string) error {
	p.log.add("AddAPIGatewayPermission")
	p.mu.Lock()
	defer p.mu.Unlock()
	if err := p.failOn["AddAPIGatewayPermission"]; err != nil {
		delete(p.failOn, "AddAPIGatewayPermission")
		return err
	}
	p.statements = append(p.statements, map[string]any{
		"Sid": sid, "Effect": "Allow", "Principal": map[string]any{"Service": "apigateway.amazonaws.com"},
		"Action": "lambda:InvokeFunction", "Resource": "arn:aws:lambda:" + region + ":" + account + ":function:" + fn + ":" + alias,
		"Condition": map[string]any{"ArnLike": map[string]any{"AWS:SourceArn": "arn:aws:execute-api:" + region + ":" + account + ":" + api + "/*/*"}},
	})
	return nil
}

func (p *fakePerms) count() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.statements)
}

// desired is a compiled HTTP API with one route; withMapping adds a domain mapping.
func desired(withMapping bool) apiv2.Desired {
	d := apiv2.Desired{
		APIID: apiID, Name: "dev-svc", AccountID: account, Region: region, Stage: "$default", Owned: true,
		Routes:  []apiv2.Route{{Key: "GET /users", Method: "GET", Path: "/users", FunctionName: "svc-dev-users", FunctionARN: "arn:aws:lambda:" + region + ":" + account + ":function:svc-dev-users:live"}},
		OpenAPI: []byte(`{"openapi":"3.0.1"}`), Hash: "hash-1",
	}
	if withMapping {
		d.Mapping = &apiv2.MappingSpec{DomainName: secret, Key: "users", Stage: "$default"}
	}
	return d
}

func newInput(withMapping bool) httpapi.ReconcileInput {
	return httpapi.ReconcileInput{Desired: desired(withMapping), Revision: "rev-abc"}
}

func apiv2Mapping(d apiv2.Desired) apiv2.ObservedMapping {
	return apiv2.ObservedMapping{ID: "m-1", DomainName: d.Mapping.DomainName, Key: d.Mapping.Key, APIID: d.APIID, Stage: d.Mapping.Stage}
}

func httpapiRestore(in httpapi.ReconcileInput) httpapi.RestoreInput {
	return httpapi.RestoreInput{Desired: in.Desired, DeploymentOp: opID}
}

func (f *fakeGW) CreateAPI(_ context.Context, name string) (apiv2.API, error) {
	if err := f.hit("CreateAPI"); err != nil {
		return apiv2.API{}, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	a := apiv2.API{ID: apiID, Name: name, ManagedBy: config.ManagedBy}
	f.apis = append(f.apis, a)
	return a, nil
}

func (f *fakeGW) EnsureAPIStage(context.Context, string, string) error {
	return f.hit("EnsureAPIStage")
}
