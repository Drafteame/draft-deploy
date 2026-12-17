package triggers_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/eventbridge"
	ebtypes "github.com/aws/aws-sdk-go-v2/service/eventbridge/types"
	"github.com/aws/aws-sdk-go-v2/service/lambda"
	lambdatypes "github.com/aws/aws-sdk-go-v2/service/lambda/types"

	"github.com/Drafteame/draft-deploy/internal/recovery/engine"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/steps/triggers"
	"github.com/Drafteame/draft-deploy/internal/recovery/store"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry"
	"github.com/Drafteame/draft-deploy/internal/recovery/testkit/fakes"
	fakeddb "github.com/Drafteame/draft-deploy/internal/recovery/testkit/fault"
)

const (
	table = "recovery-test"
	opID  = "op-1"
	// secret is a sentinel (a schedule payload): it must reach AWS and nothing else.
	secret   = "sentinel-7f3a9c1e"
	fn       = "svc-dev-users"
	aliasARN = "arn:aws:lambda:us-east-1:123456789012:function:svc-dev-users:live"
	queue    = "arn:aws:sqs:us-east-1:123456789012:q1"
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
	aws   *fakeAWS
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
	e.aws = newFakeAWS(e.log)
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

func (e *env) steps(en triggers.Runner) *triggers.Steps {
	e.t.Helper()
	s, err := triggers.New(triggers.Config{Engine: en, Lambda: e.aws, EventBridge: e.aws, Permissions: permsFake{e.aws}, Ledger: e.store, PK: pk, OpID: opID, Guard: e.lease.Guard})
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

// fakeAWS is Lambda (mappings, policy) and EventBridge (rules, targets) in memory.
type fakeAWS struct {
	mu         sync.Mutex
	log        *eventLog
	failOn     map[string]error
	failAlways map[string]error // fails every call of the name
	failAfter  map[string]int
	calls      map[string]int
	// attempts[name] is the RetryMaxAttempts the last call of name was sent with.
	attempts map[string]int

	mappings     map[string]*lambdatypes.EventSourceMappingConfiguration // by uuid
	mappingTags  map[string]map[string]string                            // by mapping ARN
	rules        map[string]*eventbridge.DescribeRuleOutput
	targets      map[string][]ebtypes.Target
	statements   map[string]string // sid -> rule ARN, of the qualified resource "live"
	quals        map[string]map[string]string
	revs         map[string]int
	getPolicyFor []string
	removedPerms []*lambda.RemovePermissionInput
	// raw are statements written by someone else (Serverless): sid -> statement, per qualifier.
	raw        map[string]map[string]map[string]any
	next       int
	created    []*lambda.CreateEventSourceMappingInput
	updated    []*lambda.UpdateEventSourceMappingInput
	puts       []*eventbridge.PutRuleInput
	putTargets []*eventbridge.PutTargetsInput
	removed    []*eventbridge.RemoveTargetsInput
	added      []*lambda.AddPermissionInput
}

func newFakeAWS(log *eventLog) *fakeAWS {
	return &fakeAWS{log: log, calls: map[string]int{}, attempts: map[string]int{}, mappings: map[string]*lambdatypes.EventSourceMappingConfiguration{}, mappingTags: map[string]map[string]string{},
		rules: map[string]*eventbridge.DescribeRuleOutput{}, targets: map[string][]ebtypes.Target{}, statements: map[string]string{}}
}

func (f *fakeAWS) hit(name string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls[name]++
	f.log.add(name)
	if err := f.failAlways[name]; err != nil {
		return err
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

func (f *fakeAWS) count(name string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls[name]
}

func mappingARN(id string) string {
	return "arn:aws:lambda:us-east-1:123456789012:event-source-mapping:" + id
}

// seedMapping adds a mapping somebody else (or an earlier Serverless deploy) created: it carries no owner tag.
func (f *fakeAWS) seedMapping(arn string, batch int32) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.next++
	id := fmt.Sprintf("uuid-%d", f.next)
	f.mappings[id] = &lambdatypes.EventSourceMappingConfiguration{UUID: aws.String(id), EventSourceArn: aws.String(arn), BatchSize: aws.Int32(batch), EventSourceMappingArn: aws.String(mappingARN(id))}
}

// seedMappingOn adds a mapping attached to function (an unqualified name or ARN, as Serverless created it).
func (f *fakeAWS) seedMappingOn(function, arn string, batch int32) {
	f.seedMapping(arn, batch)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.mappings[fmt.Sprintf("uuid-%d", f.next)].FunctionArn = aws.String(function)
}

// seedOwnedMapping adds a mapping with the owner tag draft-deploy puts on the ones it creates.
func (f *fakeAWS) seedOwnedMapping(arn string, batch int32) {
	f.seedMapping(arn, batch)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.mappingTags[mappingARN(fmt.Sprintf("uuid-%d", f.next))] = map[string]string{triggers.OwnerTagKey: triggers.OwnerTagValue}
}

func (f *fakeAWS) seedRule(name string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	arn := "arn:aws:events:us-east-1:123456789012:rule/" + name
	f.rules[name] = &eventbridge.DescribeRuleOutput{Name: aws.String(name), Arn: aws.String(arn), State: ebtypes.RuleStateEnabled, ScheduleExpression: aws.String("rate(1 hour)")}
	f.targets[name] = []ebtypes.Target{{Id: aws.String(name + "-target"), Arn: aws.String(aliasARN)}}
	f.stmts("live")["eb-"+name] = arn
	f.revs["live"]++
}

func (f *fakeAWS) mappingArns() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, m := range f.mappings {
		out = append(out, aws.ToString(m.EventSourceArn))
	}
	slices.Sort(out)
	return out
}

func (f *fakeAWS) ruleNames() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for n := range f.rules {
		out = append(out, n)
	}
	slices.Sort(out)
	return out
}

func (f *fakeAWS) ListEventSourceMappings(_ context.Context, in *lambda.ListEventSourceMappingsInput, opts ...func(*lambda.Options)) (*lambda.ListEventSourceMappingsOutput, error) {
	f.setAttempts("ListEventSourceMappings", lambdaAttempts(opts))
	if err := f.hit("ListEventSourceMappings"); err != nil {
		return nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	out := &lambda.ListEventSourceMappingsOutput{}
	for _, m := range f.mappings {
		if in.FunctionName != nil && m.FunctionArn != nil && *m.FunctionArn != aws.ToString(in.FunctionName) {
			continue // attached to another function or alias
		}
		if in.EventSourceArn == nil || *in.EventSourceArn == aws.ToString(m.EventSourceArn) {
			out.EventSourceMappings = append(out.EventSourceMappings, *m)
		}
	}
	return out, nil
}

func (f *fakeAWS) CreateEventSourceMapping(_ context.Context, in *lambda.CreateEventSourceMappingInput, opts ...func(*lambda.Options)) (*lambda.CreateEventSourceMappingOutput, error) {
	f.setAttempts("CreateEventSourceMapping", lambdaAttempts(opts))
	if err := f.hit("CreateEventSourceMapping"); err != nil {
		return nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.next++
	id := fmt.Sprintf("uuid-%d", f.next)
	f.mappings[id] = &lambdatypes.EventSourceMappingConfiguration{UUID: aws.String(id), EventSourceArn: in.EventSourceArn, BatchSize: in.BatchSize, FunctionArn: in.FunctionName,
		MaximumBatchingWindowInSeconds: in.MaximumBatchingWindowInSeconds, FunctionResponseTypes: in.FunctionResponseTypes, ScalingConfig: in.ScalingConfig,
		StartingPosition: in.StartingPosition, EventSourceMappingArn: aws.String(mappingARN(id))}
	if in.Tags != nil {
		f.mappingTags[mappingARN(id)] = maps.Clone(in.Tags)
	}
	f.created = append(f.created, in)
	return &lambda.CreateEventSourceMappingOutput{UUID: aws.String(id)}, nil
}

func (f *fakeAWS) ListTags(_ context.Context, in *lambda.ListTagsInput, opts ...func(*lambda.Options)) (*lambda.ListTagsOutput, error) {
	f.setAttempts("ListTags", lambdaAttempts(opts))
	if err := f.hit("ListTags"); err != nil {
		return nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	return &lambda.ListTagsOutput{Tags: maps.Clone(f.mappingTags[aws.ToString(in.Resource)])}, nil
}

func (f *fakeAWS) UpdateEventSourceMapping(_ context.Context, in *lambda.UpdateEventSourceMappingInput, opts ...func(*lambda.Options)) (*lambda.UpdateEventSourceMappingOutput, error) {
	f.setAttempts("UpdateEventSourceMapping", lambdaAttempts(opts))
	if err := f.hit("UpdateEventSourceMapping"); err != nil {
		return nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	m := f.mappings[aws.ToString(in.UUID)]
	// As Lambda: a field that is not sent is left as it is.
	if in.BatchSize != nil {
		m.BatchSize = in.BatchSize
	}
	if in.MaximumBatchingWindowInSeconds != nil {
		m.MaximumBatchingWindowInSeconds = in.MaximumBatchingWindowInSeconds
	}
	if in.Enabled != nil {
		m.State = aws.String(map[bool]string{true: "Enabled", false: "Disabled"}[*in.Enabled])
	}
	if in.FunctionResponseTypes != nil {
		m.FunctionResponseTypes = in.FunctionResponseTypes
	}
	if in.ScalingConfig != nil {
		m.ScalingConfig = in.ScalingConfig
	}
	if in.FunctionName != nil {
		m.FunctionArn = in.FunctionName
	}
	f.updated = append(f.updated, in)
	return &lambda.UpdateEventSourceMappingOutput{}, nil
}

func (f *fakeAWS) DeleteEventSourceMapping(_ context.Context, in *lambda.DeleteEventSourceMappingInput, opts ...func(*lambda.Options)) (*lambda.DeleteEventSourceMappingOutput, error) {
	f.setAttempts("DeleteEventSourceMapping", lambdaAttempts(opts))
	if err := f.hit("DeleteEventSourceMapping"); err != nil {
		return nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.mappings, aws.ToString(in.UUID))
	return &lambda.DeleteEventSourceMappingOutput{}, nil
}

// stmts is the policy of one qualified resource ("live" is f.statements).
func (f *fakeAWS) stmts(q string) map[string]string {
	if f.quals == nil {
		f.quals = map[string]map[string]string{"live": f.statements}
		f.revs = map[string]int{}
	}
	if f.quals[q] == nil {
		f.quals[q] = map[string]string{}
	}
	return f.quals[q]
}

func (f *fakeAWS) policyRevision(q string) string { return fmt.Sprintf("pol-%s-%d", q, f.revs[q]) }

func (f *fakeAWS) GetPolicy(_ context.Context, in *lambda.GetPolicyInput, _ ...func(*lambda.Options)) (*lambda.GetPolicyOutput, error) {
	if err := f.hit("GetPolicy"); err != nil {
		return nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	q := aws.ToString(in.Qualifier)
	f.getPolicyFor = append(f.getPolicyFor, q)
	st := f.stmts(q)
	if len(st) == 0 && len(f.raw[q]) == 0 {
		return nil, &lambdatypes.ResourceNotFoundException{Message: aws.String("no policy")}
	}
	var out []map[string]any
	for sid, arn := range st {
		out = append(out, map[string]any{"Sid": sid, "Effect": "Allow", "Principal": map[string]any{"Service": "events.amazonaws.com"}, "Action": "lambda:InvokeFunction",
			"Resource": aliasARN, "Condition": map[string]any{"ArnLike": map[string]any{"AWS:SourceArn": arn}}})
	}
	for _, stmt := range f.raw[q] {
		out = append(out, stmt)
	}
	b, _ := json.Marshal(map[string]any{"Statement": out})
	return &lambda.GetPolicyOutput{Policy: aws.String(string(b)), RevisionId: aws.String(f.policyRevision(q))}, nil
}

// checkRevision is Lambda's 412: the RevisionId must be the one of the policy of
// that qualified resource.
func (f *fakeAWS) checkRevision(q string, rev *string) error {
	if q != "" && rev != nil && *rev != f.policyRevision(q) { // unqualified: X7's $LATEST revision, accepted
		return &lambdatypes.PreconditionFailedException{Message: aws.String("revision")}
	}
	return nil
}

func (f *fakeAWS) AddPermission(_ context.Context, in *lambda.AddPermissionInput, opts ...func(*lambda.Options)) (*lambda.AddPermissionOutput, error) {
	f.setAttempts("AddPermission", lambdaAttempts(opts))
	if err := f.hit("AddPermission"); err != nil {
		return nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	q := aws.ToString(in.Qualifier)
	st := f.stmts(q)
	if err := f.checkRevision(q, in.RevisionId); err != nil {
		return nil, err
	}
	if _, ok := st[aws.ToString(in.StatementId)]; ok {
		return nil, &lambdatypes.ResourceConflictException{Message: aws.String("exists")}
	}
	st[aws.ToString(in.StatementId)] = aws.ToString(in.SourceArn)
	f.revs[q]++
	f.added = append(f.added, in)
	return &lambda.AddPermissionOutput{}, nil
}

func (f *fakeAWS) RemovePermission(_ context.Context, in *lambda.RemovePermissionInput, opts ...func(*lambda.Options)) (*lambda.RemovePermissionOutput, error) {
	f.setAttempts("RemovePermission", lambdaAttempts(opts))
	if err := f.hit("RemovePermission"); err != nil {
		return nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	q := aws.ToString(in.Qualifier)
	st := f.stmts(q)
	if err := f.checkRevision(q, in.RevisionId); err != nil {
		return nil, err
	}
	if _, ok := st[aws.ToString(in.StatementId)]; !ok {
		return nil, &lambdatypes.ResourceNotFoundException{Message: aws.String("no statement")}
	}
	delete(st, aws.ToString(in.StatementId))
	f.revs[q]++
	f.removedPerms = append(f.removedPerms, in)
	return &lambda.RemovePermissionOutput{}, nil
}

func (f *fakeAWS) PutRule(_ context.Context, in *eventbridge.PutRuleInput, opts ...func(*eventbridge.Options)) (*eventbridge.PutRuleOutput, error) {
	f.setAttempts("PutRule", ebAttempts(opts))
	if err := f.hit("PutRule"); err != nil {
		return nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	name := aws.ToString(in.Name)
	f.puts = append(f.puts, in)
	arn := "arn:aws:events:us-east-1:123456789012:rule/" + name
	f.rules[name] = &eventbridge.DescribeRuleOutput{Name: in.Name, Arn: aws.String(arn), State: in.State, EventPattern: in.EventPattern, ScheduleExpression: in.ScheduleExpression}
	return &eventbridge.PutRuleOutput{RuleArn: aws.String(arn)}, nil
}

func (f *fakeAWS) DescribeRule(_ context.Context, in *eventbridge.DescribeRuleInput, opts ...func(*eventbridge.Options)) (*eventbridge.DescribeRuleOutput, error) {
	f.setAttempts("DescribeRule", ebAttempts(opts))
	if err := f.hit("DescribeRule"); err != nil {
		return nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	r, ok := f.rules[aws.ToString(in.Name)]
	if !ok {
		return nil, &ebtypes.ResourceNotFoundException{Message: aws.String("no rule")}
	}
	return r, nil
}

func (f *fakeAWS) PutTargets(_ context.Context, in *eventbridge.PutTargetsInput, opts ...func(*eventbridge.Options)) (*eventbridge.PutTargetsOutput, error) {
	f.setAttempts("PutTargets", ebAttempts(opts))
	if err := f.hit("PutTargets"); err != nil {
		return nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.putTargets = append(f.putTargets, in)
	rule := aws.ToString(in.Rule)
	for _, t := range in.Targets {
		replaced := false
		for i := range f.targets[rule] {
			if aws.ToString(f.targets[rule][i].Id) == aws.ToString(t.Id) {
				f.targets[rule][i], replaced = t, true
			}
		}
		if !replaced {
			f.targets[rule] = append(f.targets[rule], t)
		}
	}
	return &eventbridge.PutTargetsOutput{}, nil
}

func (f *fakeAWS) ListTargetsByRule(_ context.Context, in *eventbridge.ListTargetsByRuleInput, opts ...func(*eventbridge.Options)) (*eventbridge.ListTargetsByRuleOutput, error) {
	f.setAttempts("ListTargetsByRule", ebAttempts(opts))
	if err := f.hit("ListTargetsByRule"); err != nil {
		return nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.rules[aws.ToString(in.Rule)]; !ok {
		return nil, notFoundRule()
	}
	return &eventbridge.ListTargetsByRuleOutput{Targets: f.targets[aws.ToString(in.Rule)]}, nil
}

func (f *fakeAWS) RemoveTargets(_ context.Context, in *eventbridge.RemoveTargetsInput, opts ...func(*eventbridge.Options)) (*eventbridge.RemoveTargetsOutput, error) {
	f.setAttempts("RemoveTargets", ebAttempts(opts))
	if err := f.hit("RemoveTargets"); err != nil {
		return nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.rules[aws.ToString(in.Rule)]; !ok {
		return nil, notFoundRule()
	}
	f.removed = append(f.removed, in)
	var keep []ebtypes.Target
	for _, t := range f.targets[aws.ToString(in.Rule)] {
		if !slices.Contains(in.Ids, aws.ToString(t.Id)) {
			keep = append(keep, t)
		}
	}
	f.targets[aws.ToString(in.Rule)] = keep
	return &eventbridge.RemoveTargetsOutput{}, nil
}

func (f *fakeAWS) DeleteRule(_ context.Context, in *eventbridge.DeleteRuleInput, opts ...func(*eventbridge.Options)) (*eventbridge.DeleteRuleOutput, error) {
	f.setAttempts("DeleteRule", ebAttempts(opts))
	if err := f.hit("DeleteRule"); err != nil {
		return nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.rules, aws.ToString(in.Name))
	return &eventbridge.DeleteRuleOutput{}, nil
}

func events() []map[string]any {
	return []map[string]any{
		{"sqs": map[string]any{"arn": queue, "batchSize": 5}},
		{"schedule": map[string]any{"name": "nightly", "rate": "rate(1 day)", "input": map[string]any{"token": secret}}},
		{"eventBridge": map[string]any{"name": "orders", "pattern": map[string]any{"source": []any{"orders"}}}},
	}
}

func syncInput() triggers.SyncInput {
	return triggers.SyncInput{Function: fn, Alias: "live", AliasARN: aliasARN, Events: events()}
}

// confirmed writes a CONFIRMED step of kind into the ledger by running it.
func (e *env) validate(en *engine.Engine, result string) {
	e.t.Helper()
	_, err := en.Run(e.t.Context(), engine.Spec{Kind: model.StepValidateService, Function: fn, Desired: "{}",
		Call: func(context.Context) (string, error) { return result, nil }})
	if err != nil {
		e.t.Fatal(err)
	}
}

func (f *fakeAWS) setAttempts(name string, n int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.attempts[name] = n
}

func (f *fakeAWS) sentWith(name string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.attempts[name]
}

func lambdaAttempts(opts []func(*lambda.Options)) int {
	var o lambda.Options
	for _, fn := range opts {
		fn(&o)
	}
	return o.RetryMaxAttempts
}

func ebAttempts(opts []func(*eventbridge.Options)) int {
	var o eventbridge.Options
	for _, fn := range opts {
		fn(&o)
	}
	return o.RetryMaxAttempts
}

// permsFake is the Permissions of the steps over the fake (the real adapter has its own test).
type permsFake struct{ f *fakeAWS }

func (p permsFake) AddPermission(ctx context.Context, in *lambda.AddPermissionInput) error {
	_, err := p.f.AddPermission(ctx, in, func(o *lambda.Options) { o.RetryMaxAttempts = 1 })
	return err
}

func (p permsFake) RemovePermission(ctx context.Context, in *lambda.RemovePermissionInput) error {
	_, err := p.f.RemovePermission(ctx, in, func(o *lambda.Options) { o.RetryMaxAttempts = 1 })
	var nf *lambdatypes.ResourceNotFoundException
	if errors.As(err, &nf) {
		return fmt.Errorf("%w: %v", triggers.ErrStatementGone, err)
	}
	return err
}

func notFoundRule() error { return &ebtypes.ResourceNotFoundException{Message: aws.String("no rule")} }
