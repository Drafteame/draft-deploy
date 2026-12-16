package run

// T1h (DEV-856) support for the chaos tests of Annex A section 8 (CH-08.x): one in-memory
// AWS "world" that plays, at the level of the clients the Kit takes, the IAM role, the HTTP API
// with its stage, and the triggers (event source mappings, EventBridge rules, the permissions
// of the alias). The harness of the run package only has panicking stubs for these clients, so
// no deploy could reach ENSURE_IAM, RECONCILE_HTTP_API or SYNC_TRIGGERS end to end.
//
// The world can kill the process (a panic that only the test recovers) right after a chosen
// mutating call has LANDED in AWS, and it can refuse a call from then on (a role without a
// permission). Everything else is the straight behavior of the services.

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/eventbridge"
	ebtypes "github.com/aws/aws-sdk-go-v2/service/eventbridge/types"
	"github.com/aws/aws-sdk-go-v2/service/lambda"
	lambdatypes "github.com/aws/aws-sdk-go-v2/service/lambda/types"
	"github.com/aws/smithy-go"

	"github.com/Drafteame/draft-deploy/internal/config"
	apiv2 "github.com/Drafteame/draft-deploy/internal/httpapi"
	"github.com/Drafteame/draft-deploy/internal/recovery/steps/triggers"
	"github.com/Drafteame/draft-deploy/internal/resources"
)

const (
	chiAPIID    = "api-1"
	chiQueue    = "arn:aws:sqs:us-east-1:123456789012:orders"
	chiRoleName = "svc-dev-role"
	chiPrevious = "d-0" // the deployment the stage serves before the deploy
)

// chiMutating are the calls of the world that change AWS.
var chiMutating = map[string]bool{
	"CreateRole": true, "UpdateTrust": true, "PutPolicy": true,
	"AddAPIGatewayPermission": true, "UpdateStageAutoDeploy": true, "ReimportAPI": true, "CreateDeployment": true, "PromoteStage": true,
	"CreateEventSourceMapping": true, "UpdateEventSourceMapping": true, "DeleteEventSourceMapping": true,
	"PutRule": true, "PutTargets": true, "RemoveTargets": true, "DeleteRule": true, "AddPermission": true, "RemovePermission": true,
}

// chiDied is what kills the process: it is panicked by the world and recovered only by the test.
type chiDied struct{ op string }

// chiRefusal is a permission the role lacks: from the n+1th call of op on, AWS refuses it.
type chiRefusal struct {
	after int
	err   error
}

type chiWorld struct {
	mu    sync.Mutex
	calls map[string]int
	log   []string
	// dieAfter: the process dies right after the nth (1-based) landed call of this operation.
	dieOp string
	dieN  int
	deny  map[string]*chiRefusal
	// refused counts the calls AWS refused, by operation (a refused call changed nothing).
	refused map[string]int

	// IAM.
	roles map[string]*resources.Role
	// HTTP API (one API, its $default stage).
	active      string
	autoDeploy  bool
	deployments int
	definition  string
	aliasPolicy []map[string]any
	promoted    []string
	// Triggers.
	next       int
	mapFn      map[string]string // mapping uuid -> function name
	mappings   map[string]*lambdatypes.EventSourceMappingConfiguration
	mapTags    map[string]map[string]string // mapping uuid -> tags
	rules      map[string]*eventbridge.DescribeRuleOutput
	targets    map[string][]ebtypes.Target
	statements map[string]string // Sid -> rule ARN, the policy of the alias
	revision   int
}

func newChiWorld() *chiWorld {
	return &chiWorld{
		calls: map[string]int{}, refused: map[string]int{}, deny: map[string]*chiRefusal{}, roles: map[string]*resources.Role{},
		active: chiPrevious, autoDeploy: true,
		mapFn: map[string]string{}, mappings: map[string]*lambdatypes.EventSourceMappingConfiguration{}, rules: map[string]*eventbridge.DescribeRuleOutput{},
		targets: map[string][]ebtypes.Target{}, statements: map[string]string{},
	}
}

// killAfter arms the death of the process right after the nth landed call of op.
func (w *chiWorld) killAfter(op string, n int) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.dieOp, w.dieN = op, n
}

// refuse makes AWS refuse op from the (after+1)th call on with err.
func (w *chiWorld) refuse(op string, after int, err error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.deny[op] = &chiRefusal{after: after, err: err}
}

func (w *chiWorld) allow(op string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	delete(w.deny, op)
}

func (w *chiWorld) count(op string) int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.calls[op]
}

// mutations is how many calls changed AWS so far.
func (w *chiWorld) mutations() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	n := 0
	for op, c := range w.calls {
		if chiMutating[op] {
			n += c
		}
	}
	return n
}

// refusals is how many times AWS refused op.
func (w *chiWorld) refusals(op string) int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.refused[op]
}

func (w *chiWorld) has(op string) bool { return w.count(op) > 0 }

// do runs one call of the world. A read just answers. A mutation is refused when the role lacks
// the permission and otherwise it is applied; if the process was armed to die after it, it dies
// once the change landed (the answer never reaches the caller).
func (w *chiWorld) do(op string, apply func()) error {
	w.mu.Lock()
	if !chiMutating[op] {
		w.calls[op]++
		w.mu.Unlock()
		apply()
		return nil
	}
	w.calls[op]++
	w.log = append(w.log, op)
	if r := w.deny[op]; r != nil && w.calls[op] > r.after {
		w.calls[op]-- // a refused call changed nothing
		w.refused[op]++
		w.log = w.log[:len(w.log)-1]
		w.mu.Unlock()
		return r.err
	}
	w.mu.Unlock()
	apply()
	w.mu.Lock()
	die := w.dieOp == op && w.dieN > 0
	if die {
		w.dieN--
		die = w.dieN == 0
	}
	w.mu.Unlock()
	if die {
		panic(chiDied{op: op})
	}
	return nil
}

func chiDenied(op string) error {
	return &smithy.OperationError{ServiceID: "AWS", OperationName: op,
		Err: &smithy.GenericAPIError{Code: "AccessDeniedException", Message: "chaos: the role cannot " + op, Fault: smithy.FaultClient}}
}

// --- IAM ---------------------------------------------------------------------------------

func (w *chiWorld) seedRole(trust []string, policies map[string]map[string]any) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.roles[chiRoleName] = &resources.Role{Name: chiRoleName, ARN: "arn:aws:iam::123456789012:role/" + chiRoleName, ManagedBy: config.ManagedBy, Trust: trust, Policies: policies}
}

func (w *chiWorld) roleCopy(name string) (resources.Role, bool) {
	r, ok := w.roles[name]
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

func (w *chiWorld) GetRole(_ context.Context, name string) (resources.Role, error) {
	var r resources.Role
	var ok bool
	_ = w.do("GetRole", func() { w.mu.Lock(); r, ok = w.roleCopy(name); w.mu.Unlock() })
	if !ok {
		return resources.Role{}, resources.ErrNotFound
	}
	return r, nil
}

func (w *chiWorld) CreateRole(_ context.Context, name string, trust []string, managedBy string, _ map[string]string) (resources.Role, error) {
	if err := w.do("CreateRole", func() {
		w.mu.Lock()
		w.roles[name] = &resources.Role{Name: name, ARN: "arn:aws:iam::123456789012:role/" + name, ManagedBy: managedBy, Trust: trust, Policies: map[string]map[string]any{}}
		w.mu.Unlock()
	}); err != nil {
		return resources.Role{}, err
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	r, _ := w.roleCopy(name)
	return r, nil
}

func (w *chiWorld) UpdateTrust(_ context.Context, name string, trust []string) error {
	return w.do("UpdateTrust", func() { w.mu.Lock(); w.roles[name].Trust = trust; w.mu.Unlock() })
}

func (w *chiWorld) PutPolicy(_ context.Context, role, name string, doc map[string]any) error {
	return w.do("PutPolicy", func() { w.mu.Lock(); w.roles[role].Policies[name] = doc; w.mu.Unlock() })
}

func (w *chiWorld) AttachManagedPolicy(_ context.Context, role, arn string) error {
	return w.do("AttachManagedPolicy", func() {
		w.mu.Lock()
		w.roles[role].ManagedPolicies = append(w.roles[role].ManagedPolicies, arn)
		w.mu.Unlock()
	})
}

func (w *chiWorld) DetachManagedPolicy(_ context.Context, role, arn string) error {
	return w.do("DetachManagedPolicy", func() {
		w.mu.Lock()
		w.roles[role].ManagedPolicies = slices.DeleteFunc(w.roles[role].ManagedPolicies, func(a string) bool { return a == arn })
		w.mu.Unlock()
	})
}

func (w *chiWorld) WaitRole(context.Context, string) error { return nil }

// --- HTTP API ----------------------------------------------------------------------------

func (w *chiWorld) ListAPIs(context.Context, string) (apiv2.APIPage, error) {
	_ = w.do("ListAPIs", func() {})
	return apiv2.APIPage{Items: []apiv2.API{{ID: chiAPIID, Name: "dev-svc", ManagedBy: config.ManagedBy}}}, nil
}

func (w *chiWorld) GetStage(context.Context, string, string) (apiv2.Observed, error) {
	var o apiv2.Observed
	_ = w.do("GetStage", func() {
		w.mu.Lock()
		o = apiv2.Observed{APIID: chiAPIID, Stage: "$default", AutoDeploy: w.autoDeploy, ActiveDeployment: w.active}
		w.mu.Unlock()
	})
	return o, nil
}

// FIDELITY LIMIT of ListRoutes, GetIntegration and ReimportAPI: ListRoutes and GetIntegration answer with an
// empty page and ReimportAPI only records the document it was given; the world has no routes, so "the route
// of the new function is missing until the re-run" (CH-08.1) is NOT observed as a route. It is measured only
// through ServesNew (the stage does not serve the new deployment yet) and the recorded definition. A bug that
// reads the routes of the API wrong would not show here.
func (w *chiWorld) ListRoutes(context.Context, string, string) (apiv2.RoutePage, error) {
	_ = w.do("ListRoutes", func() {})
	return apiv2.RoutePage{}, nil
}

func (w *chiWorld) GetIntegration(context.Context, string, string) (apiv2.ObservedIntegration, error) {
	_ = w.do("GetIntegration", func() {})
	return apiv2.ObservedIntegration{}, nil
}

func (w *chiWorld) UpdateStageAutoDeploy(_ context.Context, _, _ string, on bool, _ string) error {
	return w.do("UpdateStageAutoDeploy", func() { w.mu.Lock(); w.autoDeploy = on; w.mu.Unlock() })
}

func (w *chiWorld) ReimportAPI(_ context.Context, _ string, doc []byte) ([]string, error) {
	err := w.do("ReimportAPI", func() { w.mu.Lock(); w.definition = string(doc); w.mu.Unlock() })
	return nil, err
}

func (w *chiWorld) CreateDeployment(context.Context, string, string) (string, error) {
	var id string
	err := w.do("CreateDeployment", func() {
		w.mu.Lock()
		w.deployments++
		id = fmt.Sprintf("d-%d", w.deployments)
		w.mu.Unlock()
	})
	return id, err
}

func (w *chiWorld) PromoteStage(_ context.Context, _, _, deployment string) error {
	return w.do("PromoteStage", func() {
		w.mu.Lock()
		w.active = deployment
		w.promoted = append(w.promoted, deployment)
		w.mu.Unlock()
	})
}

func (w *chiWorld) GetAliasPolicy(context.Context, string, string) ([]byte, error) {
	var b []byte
	_ = w.do("GetAliasPolicy", func() {
		w.mu.Lock()
		b, _ = json.Marshal(map[string]any{"Statement": w.aliasPolicy})
		w.mu.Unlock()
	})
	return b, nil
}

func (w *chiWorld) AddAPIGatewayPermission(_ context.Context, fn, alias, api, sid string) error {
	return w.do("AddAPIGatewayPermission", func() {
		w.mu.Lock()
		w.aliasPolicy = append(w.aliasPolicy, map[string]any{
			"Sid": sid, "Effect": "Allow", "Principal": map[string]any{"Service": "apigateway.amazonaws.com"}, "Action": "lambda:InvokeFunction",
			"Resource":  "arn:aws:lambda:" + rRegion + ":" + rAccount + ":function:" + fn + ":" + alias,
			"Condition": map[string]any{"ArnLike": map[string]any{"AWS:SourceArn": "arn:aws:execute-api:" + rRegion + ":" + rAccount + ":" + api + "/*/*"}},
		})
		w.mu.Unlock()
	})
}

func (w *chiWorld) servedDeployment() string { w.mu.Lock(); defer w.mu.Unlock(); return w.active }

// --- triggers: Lambda (mappings, policy), EventBridge, permissions -------------------------------

func chiBase(name string) string { n, _, _ := strings.Cut(name, ":"); return n }

func (w *chiWorld) ListEventSourceMappings(_ context.Context, in *lambda.ListEventSourceMappingsInput, _ ...func(*lambda.Options)) (*lambda.ListEventSourceMappingsOutput, error) {
	out := &lambda.ListEventSourceMappingsOutput{}
	_ = w.do("ListEventSourceMappings", func() {
		w.mu.Lock()
		defer w.mu.Unlock()
		for _, id := range slices.Sorted(mapsKeys(w.mappings)) {
			m := w.mappings[id]
			if in.EventSourceArn != nil && aws.ToString(in.EventSourceArn) != aws.ToString(m.EventSourceArn) {
				continue
			}
			if in.FunctionName != nil && chiBase(aws.ToString(in.FunctionName)) != w.mapFn[id] {
				continue
			}
			out.EventSourceMappings = append(out.EventSourceMappings, *m)
		}
	})
	return out, nil
}

func mapsKeys[V any](m map[string]V) func(func(string) bool) {
	return func(yield func(string) bool) {
		for k := range m {
			if !yield(k) {
				return
			}
		}
	}
}

func (w *chiWorld) CreateEventSourceMapping(_ context.Context, in *lambda.CreateEventSourceMappingInput, _ ...func(*lambda.Options)) (*lambda.CreateEventSourceMappingOutput, error) {
	err := w.do("CreateEventSourceMapping", func() {
		w.mu.Lock()
		defer w.mu.Unlock()
		w.next++
		id := fmt.Sprintf("uuid-%d", w.next)
		fn, q, _ := strings.Cut(aws.ToString(in.FunctionName), ":")
		w.mapFn[id] = fn
		w.mappings[id] = &lambdatypes.EventSourceMappingConfiguration{
			UUID: aws.String(id), EventSourceArn: in.EventSourceArn, BatchSize: in.BatchSize,
			MaximumBatchingWindowInSeconds: in.MaximumBatchingWindowInSeconds, FunctionResponseTypes: in.FunctionResponseTypes, ScalingConfig: in.ScalingConfig,
			FunctionArn:           aws.String("arn:aws:lambda:" + rRegion + ":" + rAccount + ":function:" + fn + ":" + q),
			EventSourceMappingArn: aws.String("arn:aws:lambda:" + rRegion + ":" + rAccount + ":event-source-mapping:" + id),
		}
		if len(in.Tags) > 0 {
			if w.mapTags == nil {
				w.mapTags = map[string]map[string]string{}
			}
			w.mapTags[id] = in.Tags
		}
	})
	return &lambda.CreateEventSourceMappingOutput{}, err
}

func (w *chiWorld) UpdateEventSourceMapping(_ context.Context, in *lambda.UpdateEventSourceMappingInput, _ ...func(*lambda.Options)) (*lambda.UpdateEventSourceMappingOutput, error) {
	err := w.do("UpdateEventSourceMapping", func() {
		w.mu.Lock()
		defer w.mu.Unlock()
		m := w.mappings[aws.ToString(in.UUID)]
		m.BatchSize, m.MaximumBatchingWindowInSeconds = in.BatchSize, in.MaximumBatchingWindowInSeconds
		if in.FunctionResponseTypes != nil {
			m.FunctionResponseTypes = in.FunctionResponseTypes
		}
		if in.ScalingConfig != nil {
			m.ScalingConfig = in.ScalingConfig
		}
	})
	return &lambda.UpdateEventSourceMappingOutput{}, err
}

func (w *chiWorld) DeleteEventSourceMapping(_ context.Context, in *lambda.DeleteEventSourceMappingInput, _ ...func(*lambda.Options)) (*lambda.DeleteEventSourceMappingOutput, error) {
	err := w.do("DeleteEventSourceMapping", func() { w.mu.Lock(); delete(w.mappings, aws.ToString(in.UUID)); w.mu.Unlock() })
	return &lambda.DeleteEventSourceMappingOutput{}, err
}

func (w *chiWorld) ListTags(_ context.Context, in *lambda.ListTagsInput, _ ...func(*lambda.Options)) (*lambda.ListTagsOutput, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	id := aws.ToString(in.Resource)
	id = id[strings.LastIndex(id, ":")+1:]
	return &lambda.ListTagsOutput{Tags: w.mapTags[id]}, nil
}

// tagMapping sets the owner tag of a mapping that exists already.
func (w *chiWorld) tagMapping(id string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.mapTags == nil {
		w.mapTags = map[string]map[string]string{}
	}
	w.mapTags[id] = map[string]string{"draft-deploy:owner": "draft-deploy"}
}

func (w *chiWorld) GetPolicy(_ context.Context, _ *lambda.GetPolicyInput, _ ...func(*lambda.Options)) (*lambda.GetPolicyOutput, error) {
	var out *lambda.GetPolicyOutput
	var missing bool
	_ = w.do("GetPolicy", func() {
		w.mu.Lock()
		defer w.mu.Unlock()
		if len(w.statements) == 0 {
			missing = true
			return
		}
		var st []map[string]any
		for _, sid := range slices.Sorted(mapsKeys(w.statements)) {
			st = append(st, map[string]any{"Sid": sid, "Condition": map[string]any{"ArnLike": map[string]any{"AWS:SourceArn": w.statements[sid]}}})
		}
		b, _ := json.Marshal(map[string]any{"Statement": st})
		out = &lambda.GetPolicyOutput{Policy: aws.String(string(b)), RevisionId: aws.String(fmt.Sprintf("pol-%d", w.revision))}
	})
	if missing {
		return nil, &lambdatypes.ResourceNotFoundException{Message: aws.String("no policy")}
	}
	return out, nil
}

func (w *chiWorld) AddPermission(_ context.Context, in *lambda.AddPermissionInput, _ ...func(*lambda.Options)) (*lambda.AddPermissionOutput, error) {
	var conflict bool
	err := w.do("AddPermission", func() {
		w.mu.Lock()
		defer w.mu.Unlock()
		if _, ok := w.statements[aws.ToString(in.StatementId)]; ok {
			conflict = true
			return
		}
		w.statements[aws.ToString(in.StatementId)] = aws.ToString(in.SourceArn)
		w.revision++
	})
	if err == nil && conflict {
		err = &lambdatypes.ResourceConflictException{Message: aws.String("exists")}
	}
	return &lambda.AddPermissionOutput{}, err
}

func (w *chiWorld) RemovePermission(_ context.Context, in *lambda.RemovePermissionInput, _ ...func(*lambda.Options)) (*lambda.RemovePermissionOutput, error) {
	err := w.do("RemovePermission", func() {
		w.mu.Lock()
		delete(w.statements, aws.ToString(in.StatementId))
		w.revision++
		w.mu.Unlock()
	})
	return &lambda.RemovePermissionOutput{}, err
}

func (w *chiWorld) PutRule(_ context.Context, in *eventbridge.PutRuleInput, _ ...func(*eventbridge.Options)) (*eventbridge.PutRuleOutput, error) {
	name := aws.ToString(in.Name)
	err := w.do("PutRule", func() {
		w.mu.Lock()
		w.rules[name] = &eventbridge.DescribeRuleOutput{Name: in.Name, State: in.State, EventPattern: in.EventPattern, ScheduleExpression: in.ScheduleExpression}
		w.mu.Unlock()
	})
	return &eventbridge.PutRuleOutput{RuleArn: aws.String("arn:aws:events:" + rRegion + ":" + rAccount + ":rule/" + name)}, err
}

func (w *chiWorld) DescribeRule(_ context.Context, in *eventbridge.DescribeRuleInput, _ ...func(*eventbridge.Options)) (*eventbridge.DescribeRuleOutput, error) {
	var r *eventbridge.DescribeRuleOutput
	_ = w.do("DescribeRule", func() { w.mu.Lock(); r = w.rules[aws.ToString(in.Name)]; w.mu.Unlock() })
	if r == nil {
		return nil, &ebtypes.ResourceNotFoundException{Message: aws.String("no rule")}
	}
	return r, nil
}

func (w *chiWorld) PutTargets(_ context.Context, in *eventbridge.PutTargetsInput, _ ...func(*eventbridge.Options)) (*eventbridge.PutTargetsOutput, error) {
	err := w.do("PutTargets", func() { w.mu.Lock(); w.targets[aws.ToString(in.Rule)] = in.Targets; w.mu.Unlock() })
	return &eventbridge.PutTargetsOutput{}, err
}

func (w *chiWorld) ListTargetsByRule(_ context.Context, in *eventbridge.ListTargetsByRuleInput, _ ...func(*eventbridge.Options)) (*eventbridge.ListTargetsByRuleOutput, error) {
	var t []ebtypes.Target
	var ok bool
	_ = w.do("ListTargetsByRule", func() {
		w.mu.Lock()
		_, ok = w.rules[aws.ToString(in.Rule)]
		t = w.targets[aws.ToString(in.Rule)]
		w.mu.Unlock()
	})
	if !ok {
		return nil, &ebtypes.ResourceNotFoundException{Message: aws.String("no rule")}
	}
	return &eventbridge.ListTargetsByRuleOutput{Targets: t}, nil
}

func (w *chiWorld) RemoveTargets(_ context.Context, in *eventbridge.RemoveTargetsInput, _ ...func(*eventbridge.Options)) (*eventbridge.RemoveTargetsOutput, error) {
	err := w.do("RemoveTargets", func() { w.mu.Lock(); delete(w.targets, aws.ToString(in.Rule)); w.mu.Unlock() })
	return &eventbridge.RemoveTargetsOutput{}, err
}

func (w *chiWorld) DeleteRule(_ context.Context, in *eventbridge.DeleteRuleInput, _ ...func(*eventbridge.Options)) (*eventbridge.DeleteRuleOutput, error) {
	err := w.do("DeleteRule", func() { w.mu.Lock(); delete(w.rules, aws.ToString(in.Name)); w.mu.Unlock() })
	return &eventbridge.DeleteRuleOutput{}, err
}

var (
	_ resources.IAM           = (*chiWorld)(nil)
	_ apiv2.APIGatewayV2      = (*chiWorld)(nil)
	_ apiv2.LambdaPermissions = (*chiWorld)(nil)
	_ triggers.LambdaAPI      = (*chiWorld)(nil)
	_ triggers.EventBridgeAPI = (*chiWorld)(nil)
	_ triggers.PermissionAPI  = (*chiWorld)(nil)
	_ resources.RoleReadiness = (*chiWorld)(nil)
)

// chiSnapshot is what the three services hold, without the ids AWS invents (deployment and
// mapping ids differ between a run that was cut and one that was not).
type chiSnapshot struct {
	Role        map[string]string // policy name -> document, and "trust"
	ServesNew   bool              // the stage serves a deployment other than the previous one
	Definition  string
	Permissions []string // statement ids of the invoke permission of the API
	Mappings    []string // event source ARN and batch size
	Rules       []string
	Targets     []string
	Statements  []string
}

func (w *chiWorld) snapshot() chiSnapshot {
	w.mu.Lock()
	defer w.mu.Unlock()
	s := chiSnapshot{Role: map[string]string{}, ServesNew: w.active != chiPrevious, Definition: w.definition}
	if r, ok := w.roles[chiRoleName]; ok {
		for n, d := range r.Policies {
			b, _ := json.Marshal(d)
			s.Role[n] = string(b)
		}
		s.Role["trust"] = strings.Join(r.Trust, ",")
	}
	for _, st := range w.aliasPolicy {
		s.Permissions = append(s.Permissions, fmt.Sprint(st["Sid"]))
	}
	for _, m := range w.mappings {
		s.Mappings = append(s.Mappings, fmt.Sprintf("%s/%d", aws.ToString(m.EventSourceArn), aws.ToInt32(m.BatchSize)))
	}
	for n := range w.rules {
		s.Rules = append(s.Rules, n)
	}
	for n, t := range w.targets {
		for _, x := range t {
			s.Targets = append(s.Targets, n+"->"+aws.ToString(x.Arn))
		}
	}
	for sid, arn := range w.statements {
		s.Statements = append(s.Statements, sid+"@"+arn)
	}
	slices.Sort(s.Permissions)
	slices.Sort(s.Mappings)
	slices.Sort(s.Rules)
	slices.Sort(s.Targets)
	slices.Sort(s.Statements)
	return s
}

func (s chiSnapshot) String() string { b, _ := json.Marshal(s); return string(b) }

// chiMapping is an existing event source mapping of the queue, delivering to function:live.
func chiMapping(id, fn string, batch int32) *lambdatypes.EventSourceMappingConfiguration {
	return &lambdatypes.EventSourceMappingConfiguration{
		UUID: aws.String(id), EventSourceArn: aws.String(chiQueue), BatchSize: aws.Int32(batch),
		FunctionArn:           aws.String("arn:aws:lambda:" + rRegion + ":" + rAccount + ":function:" + fn + ":live"),
		EventSourceMappingArn: aws.String("arn:aws:lambda:" + rRegion + ":" + rAccount + ":event-source-mapping:" + id),
	}
}
