package iam_test

import (
	"context"
	"encoding/json"
	"github.com/aws/smithy-go"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/Drafteame/draft-deploy/internal/config"
	"github.com/Drafteame/draft-deploy/internal/recovery/engine"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/steps/iam"
	"github.com/Drafteame/draft-deploy/internal/recovery/store"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry"
	"github.com/Drafteame/draft-deploy/internal/recovery/testkit/fakes"
	fakeddb "github.com/Drafteame/draft-deploy/internal/recovery/testkit/fault"
	"github.com/Drafteame/draft-deploy/internal/resources"
)

const (
	table = "recovery-test"
	opID  = "op-1"
	// secretARN is a sentinel that policies carry: it must reach AWS and nothing else.
	secretARN = "arn:aws:s3:::sentinel-bucket-7f3a9c1e/*"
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
	iam   *fakeIAM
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
	e.iam = &fakeIAM{log: e.log, roles: map[string]*resources.Role{}}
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

func (e *env) steps(en iam.Runner) *iam.Steps {
	e.t.Helper()
	s, err := iam.New(iam.Config{Engine: en, IAM: e.iam, Guard: e.lease.Guard})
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

// fakeIAM is an in-memory IAM with the failure switches the tests need.
type fakeIAM struct {
	mu    sync.Mutex
	log   *eventLog
	roles map[string]*resources.Role
	// failOn makes the named call fail once with the error.
	failOn map[string]error
	// hideRole makes that many GetRole calls answer "not found" although the role
	// exists (IAM eventual consistency).
	hideRole int
	// failAfter[name] = n lets n calls of name pass and then fails the next one
	// with failOn[name] (a process that dies in the middle of a multi-call step).
	failAfter map[string]int
	calls     map[string]int
	// throttleFirst[name] = n makes the first n calls of name answer IAM's throttling error.
	throttleFirst map[string]int
}

func (f *fakeIAM) hit(name string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.calls == nil {
		f.calls = map[string]int{}
	}
	f.calls[name]++
	f.log.add(name)
	if f.calls[name] <= f.throttleFirst[name] {
		return &smithy.GenericAPIError{Code: "Throttling", Message: "Rate exceeded", Fault: smithy.FaultClient}
	}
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

func (f *fakeIAM) count(name string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls[name]
}

func (f *fakeIAM) seed(name string, trust []string, managedBy string, policies map[string]map[string]any) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.roles[name] = &resources.Role{Name: name, ARN: "arn:aws:iam::123456789012:role/" + name, ManagedBy: managedBy, Trust: trust, Policies: policies}
}

func (f *fakeIAM) role(name string) (resources.Role, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	r, ok := f.roles[name]
	if !ok {
		return resources.Role{}, false
	}
	cp := *r
	cp.Policies = map[string]map[string]any{}
	for k, v := range r.Policies {
		cp.Policies[k] = v
	}
	return cp, true
}

func (f *fakeIAM) GetRole(_ context.Context, name string) (resources.Role, error) {
	if err := f.hit("GetRole"); err != nil {
		return resources.Role{}, err
	}
	f.mu.Lock()
	hide := f.hideRole > 0
	if hide {
		f.hideRole--
	}
	f.mu.Unlock()
	if r, ok := f.role(name); ok && !hide {
		return r, nil
	}
	return resources.Role{}, resources.ErrNotFound
}

func (f *fakeIAM) CreateRole(_ context.Context, name string, trust []string, managedBy string, _ map[string]string) (resources.Role, error) {
	if err := f.hit("CreateRole"); err != nil {
		return resources.Role{}, err
	}
	if _, ok := f.role(name); ok {
		return resources.Role{}, &smithy.GenericAPIError{Code: "EntityAlreadyExists"}
	}
	f.seed(name, trust, managedBy, map[string]map[string]any{})
	r, _ := f.role(name)
	return r, nil
}

func (f *fakeIAM) UpdateTrust(_ context.Context, name string, trust []string) error {
	if err := f.hit("UpdateTrust"); err != nil {
		return err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.roles[name].Trust = trust
	return nil
}

func (f *fakeIAM) PutPolicy(_ context.Context, role, name string, doc map[string]any) error {
	if err := f.hit("PutPolicy"); err != nil {
		return err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.roles[role].Policies[name] = doc
	return nil
}

func (f *fakeIAM) AttachManagedPolicy(_ context.Context, role, arn string) error {
	if err := f.hit("AttachManagedPolicy"); err != nil {
		return err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.roles[role].ManagedPolicies = append(f.roles[role].ManagedPolicies, arn)
	return nil
}

func (f *fakeIAM) DetachManagedPolicy(_ context.Context, role, arn string) error {
	if err := f.hit("DetachManagedPolicy"); err != nil {
		return err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.roles[role].ManagedPolicies = slices.DeleteFunc(f.roles[role].ManagedPolicies, func(a string) bool { return a == arn })
	return nil
}

func (f *fakeIAM) WaitRole(context.Context, string) error { return nil }

// policy builds {"Statement":[{"Effect":"Allow","Action":[...],"Resource":res}]}.
func policy(res string, actions ...string) map[string]any {
	acts := make([]any, len(actions))
	for i, a := range actions {
		acts[i] = a
	}
	return map[string]any{"Version": "2012-10-17", "Statement": []any{map[string]any{"Effect": "Allow", "Action": acts, "Resource": res}}}
}

func input(policies map[string]map[string]any) iam.EnsureInput {
	pc := map[string]config.PolicyConfig{}
	for n, d := range policies {
		pc[n] = config.PolicyConfig{Document: d}
	}
	return iam.EnsureInput{
		Service: "svc", Stage: "dev", Role: config.ResourceSpec{ManagedBy: config.ManagedBy, Name: "role"},
		Trust: []string{"lambda.amazonaws.com"}, Policies: pc,
	}
}

const roleName = "svc-dev-role"

func canon(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}
