// Package triggers holds the SYNC_TRIGGERS step (X8): it records, as engine
// steps, what internal/deployer/events.go (syncEvents) does today. That code is a
// method of *deployer.Deployer on concrete SDK clients and cannot be called
// without modifying it, so this package ports it faithfully on narrow interfaces
// (contract request: export it and delete this copy).
//
// # Two modes, both SYNC_TRIGGERS
//
//   - Sync (mode "apply"): creates or updates the event source mappings (SQS,
//     Kinesis), the EventBridge and schedule rules, their targets (the alias ARN)
//     and the invoke permission. No mapping or rule is deleted; the only thing it
//     removes is a redundant target of the same function on a rule it manages (see
//     "Adoption"). Unknown event types are skipped, as today.
//   - RemoveStale (mode "remove_stale"): deletes the mappings and the
//     EventBridge rules the package no longer declares (today's
//     removeStaleEventSourceMappings and removeStaleEventBridgeRules). Deleting a
//     mapping loses its checkpoint, so it is irreversible and gets the gate of X5
//     (DELETE_FUNCTION): before anything is written the ledger is read and the
//     step is refused (ErrValidationPending, ErrLedgerNotClean) unless every
//     step so far is CONFIRMED, VALIDATE_SERVICE is CONFIRMED with
//     {"healthcheck":"passed"} and nothing but deletes, takeovers or other
//     SYNC_TRIGGERS follows it. G1 must therefore run RemoveStale after the
//     validation and after the function deletes. A FAILED earlier remove_stale
//     step (verify found it not applied) does not dirty the ledger: it is
//     repeatable and only deletes what is not declared. Behavior difference from
//     today: the stale cleanup moves after the validation of the service.
//
// # Adoption of a rule that Serverless created
//
// An eventBridge or schedule event may carry "ruleName", the FULL rule name used
// instead of "<function>-eb-<name>" / "<function>-schedule-<name>". The rule is then
// updated in place (PutRule). Its target: an existing target that already points
// at the alias keeps its id (Serverless has its own); only when there is none is
// "<rule>-target" created; other targets of the same function (the unqualified
// function, a second alias target) are removed after the alias target is put, so
// the rule never delivers twice. Its permission: when the policy of the alias
// already has a statement for events.amazonaws.com with the rule ARN as source,
// whatever its Sid, nothing is added. RemoveStale only deletes rules whose "eb-"
// statement names a rule draft-deploy builds ("<function>-eb-..." or
// "<function>-schedule-..."); an adopted rule is never deleted, even when the
// config stops declaring it. "ruleName" is part of the events digest, so changing
// it changes the step.
//
// A function with no events does nothing unless the step asks for RemoveAll: then
// RemoveStale deletes the event source mappings that carry the draft-deploy owner
// tag and the rules draft-deploy built, and nothing else (adopted or external
// mappings and rules stay). Without RemoveAll, stale EventBridge rules are only
// removed when the package declares at least one rule.
//
// # The gate, and how it differs from X5's
//
// The gate parses the ledger as X5's DELETE_FUNCTION does (top-level "healthcheck"
// of the VALIDATE_SERVICE result equal to "passed"; a nested value does not count).
// Deliberate divergence: X5 refuses any FAILED row; here a FAILED SYNC_TRIGGERS
// row of mode remove_stale is tolerated (and SYNC_TRIGGERS may follow the
// validation), because that step is repeatable and only deletes what is not
// declared, and without it the one case verify can produce (cut before the
// delete) would leave the stale trigger forever.
//
// # Differences from internal/deployer/events.go (deliberate)
//
//   - Order: the port applies by type (SQS, Kinesis, EventBridge, schedule); the
//     original follows the order of the list (and a map's order inside an event).
//   - ListEventSourceMappings is paginated here; the original reads the first page
//     only, so the port can see (and delete in RemoveStale) mappings the original
//     never saw.
//   - Events are parsed before anything is applied: an invalid event writes
//     nothing (the original had already applied the earlier ones).
//   - Stale removal is a separate step after the validation (see above), the
//     original did it inline.
//   - Deletes treat "not found" as already done, so a cut half way is resumable.
//
// # Repeatable, verified, guarded
//
// Both modes are idempotent. A cut leaves the step INTENT; Resolve with
// VerifySync / VerifyRemoveStale reads AWS (mappings and the fields sent, rules,
// targets, policy): applied is CONFIRMED, otherwise FAILED and the caller re-runs
// with Retry. Every mutating call runs the lease guard immediately before it (the
// step reads between writes) and is sent with RetryMaxAttempts=1; the engine owns
// the retries. A guard that fails inside Call leaves the step UNKNOWN, not INTENT
// (the engine only recognizes its own guard error); resume resolves it. A repeated
// AddPermission that finds the statement already there (ResourceConflict) is
// success. The ledger has digests of the event configuration, never a pattern, a
// schedule input or an ARN; AWS error text is replaced by operation and code.
//
// # Known limits of the port
//
//   - Removing a field from an event (functionResponseType, maximumConcurrency, the
//     batching window) is neither applied nor verified: UpdateEventSourceMapping with
//     a nil field does not clear it, same as the original.
//   - Unknown event types are refused with ErrInvalidInput BEFORE anything is
//     mutated (deliberate divergence: the original skips them, and with only unknown
//     types it would then delete every mapping of the function as "stale"). "httpApi"
//     is skipped (its routes belong to RECONCILE_HTTP_API). A package with no
//     trigger this step manages does nothing, no step and no deletions, like a
//     function with no events today.
//   - ResourceConflict on AddPermission is success only after reading the policy and
//     finding the statement; otherwise it is the error (Lambda also uses it for
//     "update in progress").
//
// # Permissions carry a RevisionId
//
// Config.Permissions is required: NewRevisionPermissions wraps X7's
// lambda.Revisions (Observe before each call, guard, single attempt), used only
// inside Spec.Call. VerifySync reads the policy and never retries a 412 blindly.

package triggers

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/eventbridge"
	ebtypes "github.com/aws/aws-sdk-go-v2/service/eventbridge/types"
	"github.com/aws/aws-sdk-go-v2/service/lambda"
	lambdatypes "github.com/aws/aws-sdk-go-v2/service/lambda/types"
	"github.com/aws/smithy-go"

	"github.com/Drafteame/draft-deploy/internal/pkg/eventrule"
	"github.com/Drafteame/draft-deploy/internal/recovery/engine"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry"
)

// Errors of the steps; distinguish them with errors.Is.
var (
	ErrInvalidInput      = errors.New("trigger steps: invalid input")
	ErrValidationPending = errors.New("trigger steps: the service is not validated yet")
	ErrLedgerNotClean    = errors.New("trigger steps: the ledger has a step that is not confirmed")
)

func init() {
	telemetry.RegisterClassifier(func(err error) (string, bool) {
		for _, t := range []error{ErrInvalidInput, ErrValidationPending, ErrLedgerNotClean} {
			if errors.Is(err, t) {
				return telemetry.ClassValidation, true
			}
		}
		return "", false
	})
}

// Runner is what the steps need from *engine.Engine.
type Runner interface {
	Run(ctx context.Context, spec engine.Spec) (engine.Result, error)
}

// Ledger lists the steps of an operation (*store.Store).
type Ledger interface {
	ListSteps(ctx context.Context, pk, opID string) ([]model.Step, error)
}

// LambdaAPI is the part of Lambda used (*lambda.Client satisfies it).
type LambdaAPI interface {
	ListEventSourceMappings(ctx context.Context, in *lambda.ListEventSourceMappingsInput, opts ...func(*lambda.Options)) (*lambda.ListEventSourceMappingsOutput, error)
	CreateEventSourceMapping(ctx context.Context, in *lambda.CreateEventSourceMappingInput, opts ...func(*lambda.Options)) (*lambda.CreateEventSourceMappingOutput, error)
	UpdateEventSourceMapping(ctx context.Context, in *lambda.UpdateEventSourceMappingInput, opts ...func(*lambda.Options)) (*lambda.UpdateEventSourceMappingOutput, error)
	DeleteEventSourceMapping(ctx context.Context, in *lambda.DeleteEventSourceMappingInput, opts ...func(*lambda.Options)) (*lambda.DeleteEventSourceMappingOutput, error)
	GetPolicy(ctx context.Context, in *lambda.GetPolicyInput, opts ...func(*lambda.Options)) (*lambda.GetPolicyOutput, error)
	// ListTags reads the owner tag of an event source mapping (RemoveAll only).
	ListTags(ctx context.Context, in *lambda.ListTagsInput, opts ...func(*lambda.Options)) (*lambda.ListTagsOutput, error)
}

// EventBridgeAPI is the part of EventBridge used (*eventbridge.Client satisfies it).
type EventBridgeAPI interface {
	PutRule(ctx context.Context, in *eventbridge.PutRuleInput, opts ...func(*eventbridge.Options)) (*eventbridge.PutRuleOutput, error)
	DescribeRule(ctx context.Context, in *eventbridge.DescribeRuleInput, opts ...func(*eventbridge.Options)) (*eventbridge.DescribeRuleOutput, error)
	PutTargets(ctx context.Context, in *eventbridge.PutTargetsInput, opts ...func(*eventbridge.Options)) (*eventbridge.PutTargetsOutput, error)
	ListTargetsByRule(ctx context.Context, in *eventbridge.ListTargetsByRuleInput, opts ...func(*eventbridge.Options)) (*eventbridge.ListTargetsByRuleOutput, error)
	RemoveTargets(ctx context.Context, in *eventbridge.RemoveTargetsInput, opts ...func(*eventbridge.Options)) (*eventbridge.RemoveTargetsOutput, error)
	DeleteRule(ctx context.Context, in *eventbridge.DeleteRuleInput, opts ...func(*eventbridge.Options)) (*eventbridge.DeleteRuleOutput, error)
}

// ErrStatementGone is what Permissions.RemovePermission returns (wrapped) when the
// statement, or the whole policy of the qualified resource, is not there: the wanted
// state of a remove. Any other error, including a NotFound that comes from reading
// the function or its revision, is a real failure.
var ErrStatementGone = errors.New("trigger steps: the permission statement is already gone")

// Permissions writes Lambda resource policy statements. It is REQUIRED: every
// permission write of these steps carries a RevisionId (X7), so a frozen process
// cannot change the function. Build it with NewRevisionPermissions.
type Permissions interface {
	AddPermission(ctx context.Context, in *lambda.AddPermissionInput) error
	RemovePermission(ctx context.Context, in *lambda.RemovePermissionInput) error
}

// Config configures New.
type Config struct {
	Engine      Runner
	Lambda      LambdaAPI
	EventBridge EventBridgeAPI
	// Permissions is required (see the package documentation).
	Permissions Permissions
	Ledger      Ledger
	PK          string
	OpID        string
	// Guard is the lease guard (G1 passes lease.Guard). Required.
	Guard func() error
	// StrongGuard is Lease.GuardStrong (DEV-898): the guard plus a consistent read of STATE. Deleting an event source
	// mapping runs it instead of Guard when it is set.
	StrongGuard func(context.Context) error
}

// Steps builds the trigger steps of ONE operation.
type Steps struct {
	run    Runner
	lam    LambdaAPI
	eb     EventBridgeAPI
	perms  Permissions
	ledger Ledger
	pk     string
	opID   string
	guard  func() error
	strong func(context.Context) error
}

// New validates cfg.
func New(cfg Config) (*Steps, error) {
	if cfg.Engine == nil || cfg.Lambda == nil || cfg.EventBridge == nil || cfg.Permissions == nil || cfg.Ledger == nil || cfg.PK == "" || cfg.OpID == "" || cfg.Guard == nil {
		return nil, fmt.Errorf("%w: an engine, Lambda and EventBridge clients, the permissions writer, the ledger, the partition, the operation id and the lease guard are required", ErrInvalidInput)
	}
	s := &Steps{run: cfg.Engine, lam: cfg.Lambda, eb: cfg.EventBridge, perms: cfg.Permissions, ledger: cfg.Ledger, pk: cfg.PK, opID: cfg.OpID, guard: cfg.Guard, strong: cfg.StrongGuard}
	return s, nil
}

func singleLambda(o *lambda.Options)           { o.RetryMaxAttempts = 1 }
func singleEventBridge(o *eventbridge.Options) { o.RetryMaxAttempts = 1 }

// SyncInput describes the triggers of one function.
type SyncInput struct {
	Function string
	Alias    string
	// AliasARN is the target of the rules.
	AliasARN string
	// Events is the function's events, as in the service config.
	Events []map[string]any
	// RemoveAll says the function declares no trigger at all (its events list is empty): RemoveStale then deletes
	// every event source mapping draft-deploy created for the function (the ones carrying OwnerTagKey) and every
	// EventBridge rule it built, and never a mapping it adopted or somebody else created. Only RemoveStale reads it.
	RemoveAll bool `json:"removeAll,omitempty"`
	// Retry is the explicit retry of a step that verify found not applied.
	Retry bool
	// retried is set by Sync when this operation already has a FAILED apply of the function: the step is a retry.
	retried bool
	// OnboardDeploy says this is the first deploy after the onboarding of the service (STATE.generation is the onboarding's):
	// the only deploy where a mapping Serverless created can still sit on the unqualified function next to the alias mapping.
	// Only then the sync looks for it (one more ListEventSourceMappings per source); a normal deploy never does.
	OnboardDeploy bool `json:"-"`
	// Warn receives the warnings of the sync (a trigger left disabled). Optional.
	Warn func(msg string) `json:"-"`
}

func (in SyncInput) warn(format string, args ...any) {
	if in.Warn != nil {
		in.Warn(fmt.Sprintf(format, args...))
	}
}

type sqsConfig struct {
	ARN                   string `json:"arn"`
	BatchSize             int    `json:"batchSize"`
	MaximumBatchingWindow *int   `json:"maximumBatchingWindow,omitempty"`
	FunctionResponseType  string `json:"functionResponseType,omitempty"`
	MaximumConcurrency    *int   `json:"maximumConcurrency,omitempty"`
	Enabled               *bool  `json:"enabled,omitempty"`
}

type kinesisConfig struct {
	ARN                   string `json:"arn"`
	StartingPosition      string `json:"startingPosition"`
	BatchSize             int    `json:"batchSize"`
	MaximumBatchingWindow *int   `json:"maximumBatchingWindow,omitempty"`
	Enabled               *bool  `json:"enabled,omitempty"`
}

type ebConfig struct {
	Name     string         `json:"name"`
	RuleName string         `json:"ruleName,omitempty"`
	EventBus string         `json:"eventBus,omitempty"`
	Pattern  map[string]any `json:"pattern"`
	Enabled  *bool          `json:"enabled,omitempty"`
}

type scheduleConfig struct {
	Name     string         `json:"name"`
	RuleName string         `json:"ruleName,omitempty"`
	Rate     string         `json:"rate"`
	Input    map[string]any `json:"input,omitempty"`
	Enabled  *bool          `json:"enabled,omitempty"`
}

func (c ebConfig) rule(function string) string {
	return eventrule.EventBridgeName(function, c.Name, c.RuleName)
}

func (c scheduleConfig) rule(function string) string {
	return eventrule.ScheduleName(function, c.Name, c.RuleName)
}

// parsed is the event list after validation.
type parsed struct {
	sqs      []sqsConfig
	kinesis  []kinesisConfig
	eb       []ebConfig
	schedule []scheduleConfig
	arns     map[string]bool
	rules    map[string]bool
}

// skippedEventTypes are event types of the function that are not triggers of this
// step (the HTTP routes are reconciled by RECONCILE_HTTP_API). Any other unknown
// type is refused.
var skippedEventTypes = map[string]bool{"httpApi": true}

// actionable: the package declares at least one trigger this step manages.
func (p parsed) actionable() bool {
	return len(p.sqs)+len(p.kinesis)+len(p.eb)+len(p.schedule) > 0
}

func (s SyncInput) parse() (parsed, error) {
	switch {
	case s.Function == "" || s.Alias == "":
		return parsed{}, fmt.Errorf("%w: function and alias are required", ErrInvalidInput)
	case s.AliasARN == "":
		return parsed{}, fmt.Errorf("%w: the alias ARN is required", ErrInvalidInput)
	}
	p := parsed{arns: map[string]bool{}, rules: map[string]bool{}}
	for i, ev := range s.Events {
		for kind, raw := range ev {
			b, err := json.Marshal(raw)
			if err != nil {
				return p, fmt.Errorf("%w: event %d: %s", ErrInvalidInput, i, kind)
			}
			var perr error
			switch kind {
			case "sqs":
				var c sqsConfig
				if perr = json.Unmarshal(b, &c); perr == nil {
					p.sqs, p.arns[c.ARN] = append(p.sqs, c), true
				}
			case "kinesis":
				var c kinesisConfig
				if perr = json.Unmarshal(b, &c); perr == nil {
					p.kinesis, p.arns[c.ARN] = append(p.kinesis, c), true
				}
			case "eventBridge":
				var c ebConfig
				if perr = json.Unmarshal(b, &c); perr == nil {
					if perr = eventrule.ValidateExplicit(c.RuleName); perr == nil {
						p.eb, p.rules[c.rule(s.Function)] = append(p.eb, c), true
					}
				}
			case "schedule":
				var c scheduleConfig
				if perr = json.Unmarshal(b, &c); perr == nil {
					if perr = eventrule.ValidateExplicit(c.RuleName); perr == nil {
						p.schedule, p.rules[c.rule(s.Function)] = append(p.schedule, c), true
					}
				}
			default:
				if !skippedEventTypes[kind] {
					return p, fmt.Errorf("%w: event %d has the unknown type %q", ErrInvalidInput, i, kind)
				}
			}
			if perr != nil {
				return p, fmt.Errorf("%w: event %d (%s) does not parse", ErrInvalidInput, i, kind)
			}
		}
	}
	return p, nil
}

func (s SyncInput) desired(mode string) string {
	b, _ := json.Marshal(s.Events) // maps are written with sorted keys
	sum := sha256.Sum256(b)
	d := map[string]any{
		"function": s.Function, "alias": s.Alias, "mode": mode, "events": len(s.Events), "eventsDigest": "sha256:" + hex.EncodeToString(sum[:]),
	}
	if s.RemoveAll {
		d["removeAll"] = true
	}
	return canonical(d)
}

const (
	modeApply       = "apply"
	modeRemoveStale = "remove_stale"
)

// Sync creates or updates the triggers (mode apply). No events: no step.
func (s *Steps) Sync(ctx context.Context, in SyncInput) (engine.Result, error) {
	p, err := in.parse()
	if err != nil {
		return engine.Result{}, err
	}
	if !p.actionable() {
		return engine.Result{}, nil
	}
	return s.run.Run(ctx, engine.Spec{
		Kind: model.StepSyncTriggers, Function: in.Function, Desired: in.desired(modeApply),
		AfterFailed: in.Retry, Verify: s.VerifySync(in),
		Call: func(ctx context.Context) (string, error) {
			rin := in
			rin.retried = in.Retry || s.failedApplyBefore(ctx, in.Function)
			changes, err := s.apply(ctx, rin, p)
			if err != nil {
				return "", err
			}
			if changes == nil {
				changes = []MappingChange{} // present and empty: "recorded, nothing changed" differs from an older result with no record
			}
			res := map[string]any{"mode": modeApply, "events": len(in.Events), "mappings": changes}
			return canonical(res), nil
		},
	})
}

// RemoveStale deletes the mappings and rules the package no longer declares
// (mode remove_stale), behind the validation gate (see the package documentation).
func (s *Steps) RemoveStale(ctx context.Context, in SyncInput) (engine.Result, error) {
	p, err := in.parse()
	if err != nil {
		return engine.Result{}, err
	}
	if !p.actionable() && !in.RemoveAll {
		return engine.Result{}, nil
	}
	if err := s.gate(ctx); err != nil {
		return engine.Result{}, err
	}
	return s.run.Run(ctx, engine.Spec{
		Kind: model.StepSyncTriggers, Function: in.Function, Desired: in.desired(modeRemoveStale),
		AfterFailed: in.Retry, Verify: s.VerifyRemoveStale(in),
		Call: func(ctx context.Context) (string, error) {
			maps, rules, err := s.removeStale(ctx, in, p)
			if err != nil {
				return "", err
			}
			return canonical(map[string]any{"mode": modeRemoveStale, "deletedMappings": maps, "deletedRules": rules}), nil
		},
	})
}

// failedApplyBefore: this operation has a FAILED apply of the function, so the step now running is its retry (resume retries a
// failed row through the engine, which does not tell the step). A ledger that cannot be read says no: the tags are then only read
// for a disabled mapping.
func (s *Steps) failedApplyBefore(ctx context.Context, function string) bool {
	rows, err := s.ledger.ListSteps(ctx, s.pk, s.opID)
	if err != nil {
		return false
	}
	return slices.ContainsFunc(rows, func(r model.Step) bool {
		return r.Kind == model.StepSyncTriggers && r.Status == model.StepFailed && r.Function == function && stepMode(r.Desired) == modeApply
	})
}

// gate is X5's: nothing is written and AWS is not called when it refuses.
func (s *Steps) gate(ctx context.Context) error {
	rows, err := s.ledger.ListSteps(ctx, s.pk, s.opID)
	if err != nil {
		return fmt.Errorf("trigger steps: read the ledger: %w", err)
	}
	validated := false
	for _, st := range rows {
		repeatable := st.Kind == model.StepSyncTriggers && st.Status == model.StepFailed && stepMode(st.Desired) == modeRemoveStale
		if st.Status != model.StepConfirmed && !repeatable {
			return fmt.Errorf("%w: %s is %s", ErrLedgerNotClean, st.SK, st.Status)
		}
		switch {
		case st.Kind == model.StepValidateService:
			if !validationPassed(st.Result) {
				return fmt.Errorf("%w: %s was confirmed without a passed healthcheck", ErrValidationPending, st.SK)
			}
			validated = true
		case validated && st.Kind != model.StepDeleteFunction && st.Kind != model.StepTakeover && st.Kind != model.StepSyncTriggers:
			return fmt.Errorf("%w: %s (%s) came after the validation", ErrValidationPending, st.SK, st.Kind)
		}
	}
	if !validated {
		return ErrValidationPending
	}
	return nil
}

// validationPassed is X5's: the top-level "healthcheck" of the result is "passed".
func validationPassed(result string) bool {
	var r struct {
		Healthcheck string `json:"healthcheck"`
	}
	return json.Unmarshal([]byte(result), &r) == nil && r.Healthcheck == "passed"
}

// stepMode reads the top-level "mode" of STEP.desired.
func stepMode(desired string) string {
	var d struct {
		Mode string `json:"mode"`
	}
	if json.Unmarshal([]byte(desired), &d) != nil {
		return ""
	}
	return d.Mode
}

func (s *Steps) qualified(in SyncInput) string { return in.Function + ":" + in.Alias }

func (s *Steps) listMappings(ctx context.Context, in SyncInput, arn string) ([]lambdatypes.EventSourceMappingConfiguration, error) {
	return s.listOn(ctx, s.qualified(in), arn)
}

// listOn lists the mappings of one source attached to function (the alias, or the unqualified name).
func (s *Steps) listOn(ctx context.Context, function, arn string) ([]lambdatypes.EventSourceMappingConfiguration, error) {
	var out []lambdatypes.EventSourceMappingConfiguration
	var marker *string
	for {
		req := &lambda.ListEventSourceMappingsInput{FunctionName: aws.String(function), Marker: marker}
		if arn != "" {
			req.EventSourceArn = aws.String(arn)
		}
		page, err := s.lam.ListEventSourceMappings(ctx, req)
		if err != nil {
			return nil, safe("ListEventSourceMappings", err)
		}
		out = append(out, page.EventSourceMappings...)
		if page.NextMarker == nil || *page.NextMarker == "" {
			return out, nil
		}
		marker = page.NextMarker
	}
}

// findMapping returns the mapping of a source the trigger uses. The one on the alias wins. Without it, the one still
// attached to the unqualified function is returned with moved true: a Serverless deploy attached it there, before the
// migration, and the sync moves it to the alias instead of creating a second consumer of the same queue. Moved is false
// when there is no mapping at all (the caller creates one).
func (s *Steps) findMapping(ctx context.Context, in SyncInput, arn string) (found lambdatypes.EventSourceMappingConfiguration, moved, ok bool, err error) {
	onAlias, err := s.listMappings(ctx, in, arn)
	if err != nil {
		return found, false, false, err
	}
	if len(onAlias) > 0 {
		return onAlias[0], false, true, nil
	}
	unqualifiedARN := strings.TrimSuffix(in.AliasARN, ":"+in.Alias)
	onFunction, err := s.listOn(ctx, in.Function, arn)
	if err != nil {
		return found, false, false, err
	}
	for _, m := range onFunction {
		if fa := aws.ToString(m.FunctionArn); fa == in.Function || fa == unqualifiedARN {
			return m, true, true, nil
		}
	}
	return found, false, false, nil
}

func i32(v *int) *int32 {
	if v == nil {
		return nil
	}
	return aws.Int32(int32(*v))
}

func orDefault(v, d int) int32 {
	if v == 0 {
		return int32(d)
	}
	return int32(v)
}

// apply is today's syncEvents without the stale cleanup. Each mutation is
// preceded by the guard.
func (s *Steps) apply(ctx context.Context, in SyncInput, p parsed) ([]MappingChange, error) {
	var changes []MappingChange
	for _, c := range p.sqs {
		ch, err := s.syncSQS(ctx, in, c)
		if err != nil {
			return changes, err
		}
		changes = append(changes, ch)
		if in.OnboardDeploy {
			dups, err := s.disableUnqualifiedDuplicates(ctx, in, "sqs", c.ARN, ch.UUID)
			changes = append(changes, dups...)
			if err != nil {
				return changes, err
			}
		}
	}
	for _, c := range p.kinesis {
		ch, err := s.syncKinesis(ctx, in, c)
		if err != nil {
			return changes, err
		}
		changes = append(changes, ch)
		if in.OnboardDeploy {
			dups, err := s.disableUnqualifiedDuplicates(ctx, in, "kinesis", c.ARN, ch.UUID)
			changes = append(changes, dups...)
			if err != nil {
				return changes, err
			}
		}
	}
	for _, c := range p.eb {
		rule := c.rule(in.Function)
		put := &eventbridge.PutRuleInput{Name: aws.String(rule), EventPattern: aws.String(jsonString(c.Pattern)), State: ebtypes.RuleStateEnabled}
		if c.EventBus != "" {
			put.EventBusName = aws.String(c.EventBus)
		}
		if err := s.setState(ctx, in, put, c.EventBus, rule, c.Enabled); err != nil {
			return changes, err
		}
		tgt := ebtypes.Target{Arn: aws.String(in.AliasARN)}
		if err := s.putRule(ctx, in, put, tgt, c.EventBus, rule); err != nil {
			return changes, err
		}
	}
	for _, c := range p.schedule {
		rule := c.rule(in.Function)
		put := &eventbridge.PutRuleInput{Name: aws.String(rule), ScheduleExpression: aws.String(c.Rate), State: ebtypes.RuleStateEnabled}
		if err := s.setState(ctx, in, put, "", rule, c.Enabled); err != nil {
			return changes, err
		}
		tgt := ebtypes.Target{Arn: aws.String(in.AliasARN)}
		if c.Input != nil {
			tgt.Input = aws.String(jsonString(c.Input))
		}
		if err := s.putRule(ctx, in, put, tgt, "", rule); err != nil {
			return changes, err
		}
	}
	return changes, nil
}

// OwnerTagKey and OwnerTagValue mark the event source mappings this step creates. They are how RemoveAll (an events list that
// became empty) tells a mapping draft-deploy created from one it adopted (it existed already and only got updated) or that
// somebody else owns: only a tagged mapping is ever deleted for that reason. A mapping created before the tag existed is not
// tagged, so it is never removed that way. Creating a tagged mapping needs lambda:TagResource, reading the tag lambda:ListTags.
const (
	OwnerTagKey   = "draft-deploy:owner"
	OwnerTagValue = "draft-deploy"
)

// OpTagKey names the operation that created a mapping: a retry of a failed apply finds the mapping its first attempt created and
// still records it as created, so a rollback disables it.
const OpTagKey = "draft-deploy:op"

func (s *Steps) ownerTags() map[string]string {
	t := map[string]string{OwnerTagKey: OwnerTagValue}
	if s.opID != "" {
		t[OpTagKey] = s.opID
	}
	return t
}

// MappingChange is what a Sync did to one event source mapping, kept in the result of the SYNC_TRIGGERS row so a rollback can
// undo it: a created mapping is disabled, an updated one gets its previous batch size, batching window, response types and
// maximum concurrency back. UUIDs are opaque ids, never an ARN or a value of the package.
type MappingChange struct {
	UUID    string `json:"uuid"`
	Source  string `json:"source"` // "sqs" or "kinesis"
	Created bool   `json:"created,omitempty"`
	// Reenabled: the mapping was disabled (by a rollback, or its event now asks for it enabled) and the sync enabled it; undoing
	// disables it again.
	Reenabled bool `json:"reenabled,omitempty"`
	// Disabled: the mapping was enabled and the sync disabled it, because its event asks for it disabled; undoing enables it again.
	Disabled bool `json:"disabled,omitempty"`
	// Moved: the mapping was attached to the unqualified function and the sync moved it to the alias. PreviousFunction is the
	// name it was attached to; the undo moves it back there.
	Moved            bool   `json:"moved,omitempty"`
	PreviousFunction string `json:"previousFunction,omitempty"`
	// Duplicate: an Enabled mapping of the same source stayed attached to the unqualified function next to the alias mapping
	// (two consumers of one queue) and the sync disabled it, never deleted it. Disabled is set too: the undo enables it again.
	Duplicate bool `json:"duplicate,omitempty"`
	// Previous* are the values an updated mapping had before the sync (absent when it had none).
	PreviousBatchSize             *int32   `json:"previousBatchSize,omitempty"`
	PreviousMaximumBatchingWindow *int32   `json:"previousMaximumBatchingWindow,omitempty"`
	PreviousResponseTypes         []string `json:"previousResponseTypes,omitempty"`
	PreviousMaximumConcurrency    *int32   `json:"previousMaximumConcurrency,omitempty"`
}

func previousOf(source string, m lambdatypes.EventSourceMappingConfiguration) MappingChange {
	ch := MappingChange{UUID: aws.ToString(m.UUID), Source: source, PreviousBatchSize: m.BatchSize, PreviousMaximumBatchingWindow: m.MaximumBatchingWindowInSeconds}
	for _, ft := range m.FunctionResponseTypes {
		ch.PreviousResponseTypes = append(ch.PreviousResponseTypes, string(ft))
	}
	if m.ScalingConfig != nil {
		ch.PreviousMaximumConcurrency = m.ScalingConfig.MaximumConcurrency
	}
	return ch
}

func (s *Steps) syncSQS(ctx context.Context, in SyncInput, c sqsConfig) (MappingChange, error) {
	existing, moved, ok, err := s.findMapping(ctx, in, c.ARN)
	if err != nil {
		return MappingChange{}, err
	}
	batch := orDefault(c.BatchSize, 10)
	var types []lambdatypes.FunctionResponseType
	if c.FunctionResponseType != "" {
		types = []lambdatypes.FunctionResponseType{lambdatypes.FunctionResponseType(c.FunctionResponseType)}
	}
	var scaling *lambdatypes.ScalingConfig
	if c.MaximumConcurrency != nil {
		scaling = &lambdatypes.ScalingConfig{MaximumConcurrency: i32(c.MaximumConcurrency)}
	}
	if err := s.guard(); err != nil {
		return MappingChange{}, err
	}
	if ok {
		ch, err := s.updateMapping(ctx, in, "sqs", existing, c.Enabled, &lambda.UpdateEventSourceMappingInput{
			UUID: existing.UUID, FunctionName: aws.String(s.qualified(in)), BatchSize: aws.Int32(batch),
			FunctionResponseTypes: types, ScalingConfig: scaling, MaximumBatchingWindowInSeconds: i32(c.MaximumBatchingWindow),
		})
		return markMoved(ch, in, moved), err
	}
	out, err := s.createMapping(ctx, in, &lambda.CreateEventSourceMappingInput{
		EventSourceArn: aws.String(c.ARN), FunctionName: aws.String(s.qualified(in)), BatchSize: aws.Int32(batch), Enabled: aws.Bool(eventrule.EnabledOnCreate(c.Enabled)),
		FunctionResponseTypes: types, ScalingConfig: scaling, MaximumBatchingWindowInSeconds: i32(c.MaximumBatchingWindow),
	})
	return createdOf("sqs", out), safe("CreateEventSourceMapping", err)
}

// markMoved records that a mapping was moved from the unqualified function (see findMapping).
func markMoved(ch MappingChange, in SyncInput, moved bool) MappingChange {
	if moved {
		ch.Moved, ch.PreviousFunction = true, in.Function
	}
	return ch
}

func createdOf(source string, out *lambda.CreateEventSourceMappingOutput) MappingChange {
	ch := MappingChange{Source: source, Created: true}
	if out != nil {
		ch.UUID = aws.ToString(out.UUID)
	}
	return ch
}

// enabledOnUnqualified returns the mappings of a source that are attached to the unqualified function and not disabled. The
// alias mapping wins in findMapping, so one left there next to it is a second consumer of the same source (a CloudFormation
// mapping Serverless created, kept when the stack was retained).
func (s *Steps) enabledOnUnqualified(ctx context.Context, in SyncInput, arn string) ([]lambdatypes.EventSourceMappingConfiguration, error) {
	onFunction, err := s.listOn(ctx, in.Function, arn)
	if err != nil {
		return nil, err
	}
	unqualifiedARN := strings.TrimSuffix(in.AliasARN, ":"+in.Alias)
	var out []lambdatypes.EventSourceMappingConfiguration
	for _, m := range onFunction {
		if fa := aws.ToString(m.FunctionArn); (fa == in.Function || fa == unqualifiedARN) && !isDisabled(m) {
			out = append(out, m)
		}
	}
	return out, nil
}

// disableUnqualifiedDuplicates disables, never deletes, every Enabled mapping of the source that is still attached to the
// unqualified function once the alias has its own (keep is the UUID of the alias mapping). Each one is recorded with its
// state so the undo enables it again, and reported as a warning.
func (s *Steps) disableUnqualifiedDuplicates(ctx context.Context, in SyncInput, source, arn, keep string) ([]MappingChange, error) {
	dups, err := s.enabledOnUnqualified(ctx, in, arn)
	if err != nil {
		return nil, err
	}
	var changes []MappingChange
	for _, m := range dups {
		if aws.ToString(m.UUID) == keep {
			continue
		}
		if err := s.guard(); err != nil {
			return changes, err
		}
		if _, err := s.lam.UpdateEventSourceMapping(ctx, &lambda.UpdateEventSourceMappingInput{UUID: m.UUID, Enabled: aws.Bool(false)}, singleLambda); err != nil {
			return changes, safe("UpdateEventSourceMapping", err)
		}
		ch := previousOf(source, m)
		ch.Disabled, ch.Duplicate = true, true
		changes = append(changes, ch)
		in.warn("event source mapping %s of %s (%s) was Enabled on the unqualified function next to the alias mapping (two consumers of one source): disabled, not deleted; enable it again with the rollback of this deploy", aws.ToString(m.UUID), in.Function, aws.ToString(m.EventSourceArn))
	}
	return changes, nil
}

// updateMapping updates a mapping that exists already and says what it changed:
//   - a mapping this same operation created in an earlier, failed attempt of the apply (found by its operation tag when the step
//     is retried) is recorded as created, so a rollback disables it;
//   - an event with an explicit state (want) gets it, whoever owns the mapping, and the change records it so a rollback puts the
//     previous state back;
//   - without one, a mapping draft-deploy owns that is disabled (a rollback disabled it) is enabled again: the deploy that brings
//     the trigger back must consume the queue or stream. One someone else disabled, or that has no owner tag, stays as it is,
//     with a warning.
//
// The tags are read only when they are needed (a disabled mapping without an explicit state, a retry); a role that cannot read
// them leaves the mapping treated as not owned.
func (s *Steps) updateMapping(ctx context.Context, in SyncInput, source string, m lambdatypes.EventSourceMappingConfiguration, want *bool, up *lambda.UpdateEventSourceMappingInput) (MappingChange, error) {
	var tags map[string]string
	if (isDisabled(m) && want == nil) || in.retried {
		var err error
		if tags, err = s.mappingTags(ctx, in, m); err != nil {
			return MappingChange{}, err
		}
	}
	owned := tags[OwnerTagKey] == OwnerTagValue
	createdHere := in.retried && owned && s.opID != "" && tags[OpTagKey] == s.opID
	change := previousOf(source, m)
	if createdHere {
		change = MappingChange{UUID: aws.ToString(m.UUID), Source: source, Created: true}
	}
	switch {
	case want != nil && *want && isDisabled(m):
		up.Enabled = aws.Bool(true)
		change.Reenabled = !createdHere
	case want != nil && !*want && !isDisabled(m):
		up.Enabled = aws.Bool(false)
		change.Disabled = !createdHere
	case want != nil:
	case isDisabled(m) && owned:
		up.Enabled = aws.Bool(true)
		change.Reenabled = !createdHere
	case isDisabled(m):
		warnIfDisabled(in, m)
	}
	_, err := s.lam.UpdateEventSourceMapping(ctx, up, singleLambda)
	return change, safe("UpdateEventSourceMapping", err)
}

// mappingTags reads the tags of a mapping. A role without lambda:ListTags reads none (nil, no error): the mapping is then
// treated as not owned.
func (s *Steps) mappingTags(ctx context.Context, in SyncInput, m lambdatypes.EventSourceMappingConfiguration) (map[string]string, error) {
	arn := aws.ToString(m.EventSourceMappingArn)
	if arn == "" {
		return nil, nil
	}
	out, err := s.lam.ListTags(ctx, &lambda.ListTagsInput{Resource: aws.String(arn)}, singleLambda)
	if telemetry.ClassifyError(err) == telemetry.ClassPermission {
		in.warn("the tags of mapping %s of %s cannot be read (lambda:ListTags is denied): it is treated as not owned by draft-deploy", aws.ToString(m.UUID), in.Function)
		return nil, nil
	}
	if err != nil {
		return nil, safe("ListTags", err)
	}
	return out.Tags, nil
}

// warnIfDisabled: an update never sends Enabled, so a mapping someone disabled stays disabled.
func warnIfDisabled(in SyncInput, m lambdatypes.EventSourceMappingConfiguration) {
	if st := aws.ToString(m.State); st == "Disabled" || st == "Disabling" {
		in.warn("trigger %s (%s) is %s in AWS and stays so: its event sets no enabled state", aws.ToString(m.EventSourceArn), in.Function, strings.ToUpper(st))
	}
}

func (s *Steps) syncKinesis(ctx context.Context, in SyncInput, c kinesisConfig) (MappingChange, error) {
	existing, moved, ok, err := s.findMapping(ctx, in, c.ARN)
	if err != nil {
		return MappingChange{}, err
	}
	batch := orDefault(c.BatchSize, 100)
	pos := c.StartingPosition
	if pos == "" {
		pos = "LATEST"
	}
	if err := s.guard(); err != nil {
		return MappingChange{}, err
	}
	if ok {
		ch, err := s.updateMapping(ctx, in, "kinesis", existing, c.Enabled, &lambda.UpdateEventSourceMappingInput{
			UUID: existing.UUID, FunctionName: aws.String(s.qualified(in)), BatchSize: aws.Int32(batch), MaximumBatchingWindowInSeconds: i32(c.MaximumBatchingWindow),
		})
		return markMoved(ch, in, moved), err
	}
	out, err := s.createMapping(ctx, in, &lambda.CreateEventSourceMappingInput{
		EventSourceArn: aws.String(c.ARN), FunctionName: aws.String(s.qualified(in)), BatchSize: aws.Int32(batch),
		StartingPosition: lambdatypes.EventSourcePosition(pos), Enabled: aws.Bool(eventrule.EnabledOnCreate(c.Enabled)), MaximumBatchingWindowInSeconds: i32(c.MaximumBatchingWindow),
	})
	return createdOf("kinesis", out), safe("CreateEventSourceMapping", err)
}

// setState sets the State of PutRule. An explicit state of the event is sent as it is. Without
// one, PutRule leaves the state of an existing rule as it is: a new rule is created ENABLED, a
// rule that exists is put with the state it has (a rule someone disabled stays disabled, with a
// warning).
func (s *Steps) setState(ctx context.Context, in SyncInput, put *eventbridge.PutRuleInput, bus, rule string, enabled *bool) error {
	if enabled != nil {
		put.State = eventrule.RuleState(*enabled)
		return nil
	}
	d := &eventbridge.DescribeRuleInput{Name: aws.String(rule)}
	if bus != "" {
		d.EventBusName = aws.String(bus)
	}
	r, err := s.eb.DescribeRule(ctx, d, singleEventBridge)
	if err != nil {
		var nf *ebtypes.ResourceNotFoundException
		if errors.As(err, &nf) {
			return nil
		}
		return safe("DescribeRule", err)
	}
	if r.State != "" {
		put.State = r.State
	}
	if r.State == ebtypes.RuleStateDisabled {
		in.warn("trigger %s is DISABLED in AWS and stays disabled: its event sets no enabled state", rule)
	}
	return nil
}

// putRule is PutRule, the target and the invoke permission of one rule. The
// target is adopted: an existing target that already points at the alias keeps its
// id (tgt carries no id; PlanTargets chooses it), and the other targets of the same
// function are removed once the alias target is in place (see eventrule.PlanTargets).
func (s *Steps) putRule(ctx context.Context, in SyncInput, put *eventbridge.PutRuleInput, tgt ebtypes.Target, bus, rule string) error {
	if err := s.guard(); err != nil {
		return err
	}
	out, err := s.eb.PutRule(ctx, put, singleEventBridge)
	if err != nil {
		return safe("PutRule", err)
	}
	existing, err := s.ruleTargets(ctx, rule, bus)
	if err != nil {
		return err
	}
	keepID, stale := eventrule.PlanTargets(toTargets(existing), rule, in.Function, in.Alias)
	tgt.Id = aws.String(keepID)
	targets := &eventbridge.PutTargetsInput{Rule: aws.String(rule), Targets: []ebtypes.Target{tgt}}
	if bus != "" {
		targets.EventBusName = aws.String(bus)
	}
	if err := s.guard(); err != nil {
		return err
	}
	if _, err := s.eb.PutTargets(ctx, targets, singleEventBridge); err != nil {
		return safe("PutTargets", err)
	}
	if len(stale) > 0 {
		rm := &eventbridge.RemoveTargetsInput{Rule: aws.String(rule), Ids: stale}
		if bus != "" {
			rm.EventBusName = aws.String(bus)
		}
		if err := s.guard(); err != nil {
			return err
		}
		if _, err := s.eb.RemoveTargets(ctx, rm, singleEventBridge); err != nil && !isNotFound(err) {
			return safe("RemoveTargets", err)
		}
	}
	// The permission: kept as it is when a statement already allows this rule on
	// this alias (Serverless wrote one for an adopted rule), whatever its Sid.
	doc, err := s.policy(ctx, in)
	if err != nil {
		return err
	}
	for _, st := range doc.Statement {
		if st.Sid == "eb-"+rule || st.AllowsRule(in.Function, in.Alias, aws.ToString(out.RuleArn)) {
			return nil
		}
	}
	add := &lambda.AddPermissionInput{
		FunctionName: aws.String(in.Function), Qualifier: aws.String(in.Alias), StatementId: aws.String("eb-" + rule),
		Action: aws.String("lambda:InvokeFunction"), Principal: aws.String("events.amazonaws.com"), SourceArn: out.RuleArn,
	}
	if err := s.guard(); err != nil {
		return err
	}
	perr := s.perms.AddPermission(ctx, add)
	var conflict *lambdatypes.ResourceConflictException
	if errors.As(perr, &conflict) {
		// Lambda also answers ResourceConflict for "an update is in progress", so
		// the statement is only taken as there after reading the policy.
		doc, gerr := s.policy(ctx, in)
		if gerr != nil {
			return gerr
		}
		for _, st := range doc.Statement {
			if st.Sid == "eb-"+rule {
				return nil
			}
		}
	}
	return safe("AddPermission", perr)
}

// ruleTargets lists every target of a rule (all pages).
func (s *Steps) ruleTargets(ctx context.Context, rule, bus string) ([]ebtypes.Target, error) {
	var out []ebtypes.Target
	var token *string
	for {
		req := &eventbridge.ListTargetsByRuleInput{Rule: aws.String(rule), NextToken: token}
		if bus != "" {
			req.EventBusName = aws.String(bus)
		}
		page, err := s.eb.ListTargetsByRule(ctx, req)
		if err != nil {
			return nil, safe("ListTargetsByRule", err)
		}
		out = append(out, page.Targets...)
		if aws.ToString(page.NextToken) == "" {
			return out, nil
		}
		token = page.NextToken
	}
}

func toTargets(ts []ebtypes.Target) []eventrule.Target {
	out := make([]eventrule.Target, 0, len(ts))
	for _, t := range ts {
		out = append(out, eventrule.Target{ID: aws.ToString(t.Id), ARN: aws.ToString(t.Arn)})
	}
	return out
}

type policyDoc struct {
	Statement []eventrule.Statement
}

func (s *Steps) policy(ctx context.Context, in SyncInput) (policyDoc, error) {
	var doc policyDoc
	out, err := s.lam.GetPolicy(ctx, &lambda.GetPolicyInput{FunctionName: aws.String(in.Function), Qualifier: aws.String(in.Alias)})
	if err != nil {
		var nf *lambdatypes.ResourceNotFoundException
		if errors.As(err, &nf) {
			return doc, nil
		}
		return doc, safe("GetPolicy", err)
	}
	st, err := eventrule.ParsePolicy(aws.ToString(out.Policy))
	if err != nil {
		return doc, fmt.Errorf("trigger steps: the function policy does not parse")
	}
	doc.Statement = st
	return doc, nil
}

// removeStale is removeStaleEventSourceMappings and removeStaleEventBridgeRules.
func (s *Steps) removeStale(ctx context.Context, in SyncInput, p parsed) (mappings, rules int, err error) {
	existing, err := s.listMappings(ctx, in, "")
	if err != nil {
		return 0, 0, err
	}
	for _, m := range existing {
		if p.arns[aws.ToString(m.EventSourceArn)] {
			continue
		}
		if in.RemoveAll {
			owned, err := s.ownedMapping(ctx, in, m)
			if err != nil {
				return mappings, rules, err
			}
			if !owned {
				// adopted or somebody else's: never removed because the events list is empty
				in.warn("mapping %s (%s) of %s stays: it has no draft-deploy owner tag (adopted or created outside draft-deploy), so removing the last trigger does not delete it", aws.ToString(m.UUID), aws.ToString(m.EventSourceArn), in.Function)
				continue
			}
		}
		guard := s.guard
		if s.strong != nil {
			guard = func() error { return s.strong(ctx) }
		}
		if err := guard(); err != nil {
			return mappings, rules, err
		}
		if _, err := s.lam.DeleteEventSourceMapping(ctx, &lambda.DeleteEventSourceMappingInput{UUID: m.UUID}, singleLambda); err != nil && !isNotFound(err) {
			return mappings, rules, safe("DeleteEventSourceMapping", err)
		}
		mappings++
	}
	if len(p.rules) == 0 && !in.RemoveAll {
		return mappings, rules, nil
	}
	doc, err := s.policy(ctx, in)
	if err != nil {
		return mappings, rules, err
	}
	for _, st := range doc.Statement {
		if !strings.HasPrefix(st.Sid, "eb-") {
			continue
		}
		rule := strings.TrimPrefix(st.Sid, "eb-")
		// A declared rule is never stale (built or explicit name); a rule
		// draft-deploy did not name (a Serverless rule, an explicit ruleName) is
		// never deleted, even when it is no longer declared.
		if p.rules[rule] || !eventrule.BuiltByDeploy(in.Function, rule) {
			continue
		}
		bus := busFromRuleARN(st.SourceARN())
		// A rule that is already gone (a cut left DeleteRule done and the permission
		// pending) is "already removed": go on to the permission.
		targets, err := s.eb.ListTargetsByRule(ctx, &eventbridge.ListTargetsByRuleInput{Rule: aws.String(rule), EventBusName: bus})
		switch {
		case isNotFound(err):
			targets = &eventbridge.ListTargetsByRuleOutput{}
		case err != nil:
			return mappings, rules, safe("ListTargetsByRule", err)
		}
		if len(targets.Targets) > 0 {
			ids := make([]string, 0, len(targets.Targets))
			for _, t := range targets.Targets {
				ids = append(ids, aws.ToString(t.Id))
			}
			if err := s.guard(); err != nil {
				return mappings, rules, err
			}
			if _, err := s.eb.RemoveTargets(ctx, &eventbridge.RemoveTargetsInput{Rule: aws.String(rule), EventBusName: bus, Ids: ids}, singleEventBridge); err != nil && !isNotFound(err) {
				return mappings, rules, safe("RemoveTargets", err)
			}
		}
		if err := s.guard(); err != nil {
			return mappings, rules, err
		}
		if _, err := s.eb.DeleteRule(ctx, &eventbridge.DeleteRuleInput{Name: aws.String(rule), EventBusName: bus}, singleEventBridge); err != nil && !isNotFound(err) {
			return mappings, rules, safe("DeleteRule", err)
		}
		rem := &lambda.RemovePermissionInput{FunctionName: aws.String(in.Function), Qualifier: aws.String(in.Alias), StatementId: aws.String(st.Sid)}
		if err := s.guard(); err != nil {
			return mappings, rules, err
		}
		if rerr := s.perms.RemovePermission(ctx, rem); rerr != nil && !errors.Is(rerr, ErrStatementGone) {
			return mappings, rules, safe("RemovePermission", rerr)
		}
		rules++
	}
	return mappings, rules, nil
}

// ownedMapping: the event source mapping carries the owner tag, so draft-deploy created it. A mapping without an ARN in the
// listing cannot be asked and is not owned.
func (s *Steps) ownedMapping(ctx context.Context, in SyncInput, m lambdatypes.EventSourceMappingConfiguration) (bool, error) {
	arn := aws.ToString(m.EventSourceMappingArn)
	if arn == "" {
		return false, nil
	}
	out, err := s.lam.ListTags(ctx, &lambda.ListTagsInput{Resource: aws.String(arn)}, singleLambda)
	if telemetry.ClassifyError(err) == telemetry.ClassPermission {
		// Without lambda:ListTags the owner cannot be read: the mapping is treated as not owned (never removed).
		in.warn("mapping %s of %s was not removed: the deploy role cannot read its tags (lambda:ListTags is denied), so it cannot tell whether draft-deploy created it", aws.ToString(m.UUID), in.Function)
		return false, nil
	}
	if err != nil {
		return false, safe("ListTags", err)
	}
	return out.Tags[OwnerTagKey] == OwnerTagValue, nil
}

// createMapping creates a mapping with the owner tag. When the role lacks lambda:TagResource the create is refused: it is retried
// once without the tag (the mapping then is not owned, so a later RemoveAll never deletes it) and the sync says so.
func (s *Steps) createMapping(ctx context.Context, in SyncInput, req *lambda.CreateEventSourceMappingInput) (*lambda.CreateEventSourceMappingOutput, error) {
	req.Tags = s.ownerTags()
	out, err := s.lam.CreateEventSourceMapping(ctx, req, singleLambda)
	if telemetry.ClassifyError(err) != telemetry.ClassPermission {
		return out, err
	}
	req.Tags = nil
	out, err2 := s.lam.CreateEventSourceMapping(ctx, req, singleLambda)
	if err2 != nil {
		return out, err // the refusal is not about the tag: the first error stands
	}
	in.warn("the mapping created for %s has no draft-deploy owner tag: the deploy role lacks lambda:TagResource, so removing the last trigger of the function will not delete it", in.Function)
	return out, nil
}

// isNotFound: AWS says the thing is not there (the wanted state of a delete).
func isNotFound(err error) bool {
	return err != nil && telemetry.ClassifyError(err) == telemetry.ClassNotFound
}

func busFromRuleARN(arn string) *string {
	parts := strings.SplitN(arn, ":rule/", 2)
	if len(parts) != 2 {
		return nil
	}
	if i := strings.LastIndex(parts[1], "/"); i != -1 {
		return aws.String(parts[1][:i])
	}
	return nil
}

// VerifySync reads AWS and says whether every declared trigger is as asked.
func (s *Steps) VerifySync(in SyncInput) engine.VerifyFunc {
	return func(ctx context.Context) (bool, string, error) {
		p, err := in.parse()
		if err != nil {
			return false, "", err
		}
		for _, c := range p.sqs {
			ok, err := s.mappingIs(ctx, in, c.ARN, orDefault(c.BatchSize, 10), c.MaximumBatchingWindow, c.Enabled, func(m lambdatypes.EventSourceMappingConfiguration) bool {
				if c.FunctionResponseType != "" && !(len(m.FunctionResponseTypes) == 1 && string(m.FunctionResponseTypes[0]) == c.FunctionResponseType) {
					return false
				}
				return c.MaximumConcurrency == nil || (m.ScalingConfig != nil && aws.ToInt32(m.ScalingConfig.MaximumConcurrency) == int32(*c.MaximumConcurrency))
			})
			if !ok || err != nil {
				return false, "", err
			}
			if in.OnboardDeploy {
				if dups, err := s.enabledOnUnqualified(ctx, in, c.ARN); len(dups) > 0 || err != nil {
					return false, "", err
				}
			}
		}
		for _, c := range p.kinesis {
			ok, err := s.mappingIs(ctx, in, c.ARN, orDefault(c.BatchSize, 100), c.MaximumBatchingWindow, c.Enabled, nil)
			if !ok || err != nil {
				return false, "", err
			}
			if in.OnboardDeploy {
				if dups, err := s.enabledOnUnqualified(ctx, in, c.ARN); len(dups) > 0 || err != nil {
					return false, "", err
				}
			}
		}
		doc, err := s.policy(ctx, in)
		if err != nil {
			return false, "", err
		}
		for _, c := range p.eb {
			rule := c.rule(in.Function)
			ok, err := s.ruleIs(ctx, in, doc, rule, c.EventBus, func(r *eventbridge.DescribeRuleOutput) bool {
				return sameJSON(aws.ToString(r.EventPattern), c.Pattern) && stateIs(r, c.Enabled)
			}, "")
			if !ok || err != nil {
				return false, "", err
			}
		}
		for _, c := range p.schedule {
			rule := c.rule(in.Function)
			input := ""
			if c.Input != nil {
				input = jsonString(c.Input)
			}
			ok, err := s.ruleIs(ctx, in, doc, rule, "", func(r *eventbridge.DescribeRuleOutput) bool {
				return aws.ToString(r.ScheduleExpression) == c.Rate && stateIs(r, c.Enabled)
			}, input)
			if !ok || err != nil {
				return false, "", err
			}
		}
		return true, canonical(map[string]any{"mode": modeApply, "verified": true}), nil
	}
}

func (s *Steps) mappingIs(ctx context.Context, in SyncInput, arn string, batch int32, window *int, want *bool, extra func(lambdatypes.EventSourceMappingConfiguration) bool) (bool, error) {
	ms, err := s.listMappings(ctx, in, arn)
	if err != nil || len(ms) == 0 {
		return false, err
	}
	m := ms[0]
	if aws.ToInt32(m.BatchSize) != batch {
		return false, nil
	}
	if window != nil && aws.ToInt32(m.MaximumBatchingWindowInSeconds) != int32(*window) {
		return false, nil
	}
	if extra != nil && !extra(m) {
		return false, nil
	}
	if want != nil {
		return isDisabled(m) != *want, nil
	}
	if isDisabled(m) {
		// A mapping draft-deploy owns must be consuming: one a rollback disabled is not yet applied.
		tags, err := s.mappingTags(ctx, in, m)
		if err != nil {
			return false, err
		}
		return tags[OwnerTagKey] != OwnerTagValue, nil
	}
	return true, nil
}

// stateIs: the rule has the state its event asks for; any state when the event sets none.
func stateIs(r *eventbridge.DescribeRuleOutput, want *bool) bool {
	return want == nil || r.State == eventrule.RuleState(*want)
}

func (s *Steps) ruleIs(ctx context.Context, in SyncInput, doc policyDoc, rule, bus string, same func(*eventbridge.DescribeRuleOutput) bool, input string) (bool, error) {
	d := &eventbridge.DescribeRuleInput{Name: aws.String(rule)}
	if bus != "" {
		d.EventBusName = aws.String(bus)
	}
	r, err := s.eb.DescribeRule(ctx, d)
	if err != nil {
		var nf *ebtypes.ResourceNotFoundException
		if errors.As(err, &nf) {
			return false, nil
		}
		return false, safe("DescribeRule", err)
	}
	// Without an explicit state (see stateIs) apply leaves an existing rule as it is, so any state is right.
	if !same(r) {
		return false, nil
	}
	existing, err := s.ruleTargets(ctx, rule, bus)
	if err != nil {
		return false, err
	}
	// Exactly the target adoption would leave: nothing to remove, and the kept
	// target is the alias (with the input, for a schedule).
	keepID, stale := eventrule.PlanTargets(toTargets(existing), rule, in.Function, in.Alias)
	if len(stale) > 0 {
		return false, nil
	}
	found := false
	for _, t := range existing {
		if aws.ToString(t.Id) == keepID && aws.ToString(t.Arn) == in.AliasARN && (input == "" || sameJSON(aws.ToString(t.Input), jsonValue(input))) {
			found = true
		}
	}
	if !found {
		return false, nil
	}
	for _, st := range doc.Statement {
		if st.Sid == "eb-"+rule || st.AllowsRule(in.Function, in.Alias, aws.ToString(r.Arn)) {
			return true, nil
		}
	}
	return false, nil
}

// VerifyRemoveStale reads AWS and says whether no stale mapping or rule is left.
func (s *Steps) VerifyRemoveStale(in SyncInput) engine.VerifyFunc {
	return func(ctx context.Context) (bool, string, error) {
		p, err := in.parse()
		if err != nil {
			return false, "", err
		}
		ms, err := s.listMappings(ctx, in, "")
		if err != nil {
			return false, "", err
		}
		for _, m := range ms {
			if p.arns[aws.ToString(m.EventSourceArn)] {
				continue
			}
			if in.RemoveAll {
				if owned, err := s.ownedMapping(ctx, in, m); err != nil {
					return false, "", err
				} else if !owned {
					continue
				}
			}
			return false, "", nil
		}
		if len(p.rules) > 0 || in.RemoveAll {
			doc, err := s.policy(ctx, in)
			if err != nil {
				return false, "", err
			}
			for _, st := range doc.Statement {
				if rule := strings.TrimPrefix(st.Sid, "eb-"); strings.HasPrefix(st.Sid, "eb-") && !p.rules[rule] && eventrule.BuiltByDeploy(in.Function, rule) {
					return false, "", nil
				}
			}
		}
		return true, canonical(map[string]any{"mode": modeRemoveStale, "verified": true}), nil
	}
}

func jsonString(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

func jsonValue(s string) any {
	var v any
	_ = json.Unmarshal([]byte(s), &v)
	return v
}

// sameJSON compares a JSON text with a value, ignoring formatting.
func sameJSON(text string, v any) bool {
	var a any
	if json.Unmarshal([]byte(text), &a) != nil {
		return false
	}
	return slices.Equal([]byte(jsonString(a)), []byte(jsonString(v)))
}

func canonical(v any) string { return jsonString(v) }

// safeError is an AWS error whose text is not used: operation and code only;
// Unwrap keeps the original for classification.
type safeError struct {
	op  string
	err error
}

func (e *safeError) Error() string { return e.op + ": " + errorCode(e.err) }
func (e *safeError) Unwrap() error { return e.err }

func errorCode(err error) string {
	var api smithy.APIError
	switch {
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.Is(err, context.DeadlineExceeded):
		return "deadline exceeded"
	case errors.As(err, &api):
		return api.ErrorCode()
	}
	return fmt.Sprintf("%T", err)
}

func safe(op string, err error) error {
	var se *safeError
	if err == nil || errors.As(err, &se) {
		return err
	}
	return &safeError{op: op, err: err}
}
