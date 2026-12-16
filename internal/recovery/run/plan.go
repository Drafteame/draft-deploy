package run

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/Drafteame/draft-deploy/internal/config"
	"github.com/Drafteame/draft-deploy/internal/deployer"
	"github.com/Drafteame/draft-deploy/internal/recovery/engine"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/observe"
	"github.com/Drafteame/draft-deploy/internal/recovery/pkgstore"
	"github.com/Drafteame/draft-deploy/internal/recovery/planner"
	"github.com/Drafteame/draft-deploy/internal/recovery/steps/alias"
	httpapisteps "github.com/Drafteame/draft-deploy/internal/recovery/steps/httpapi"
	"github.com/Drafteame/draft-deploy/internal/recovery/steps/iam"
	lambdasteps "github.com/Drafteame/draft-deploy/internal/recovery/steps/lambda"
	"github.com/Drafteame/draft-deploy/internal/recovery/steps/lifecycle"
	"github.com/Drafteame/draft-deploy/internal/recovery/steps/runtime"
	"github.com/Drafteame/draft-deploy/internal/recovery/steps/secretsync"
	"github.com/Drafteame/draft-deploy/internal/recovery/steps/triggers"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry"
	"github.com/Drafteame/draft-deploy/internal/resources"
)

// Plan is what G1-A hands to G1-B: the classification, the ordered steps with
// the input of each one, and what telemetry reported. Building it executes
// nothing and writes nothing to AWS.
//
// A Plan holds RESOLVED environment values (in Settings.Env, CreateInput.Env):
// never serialize it, log it or put it on a span. Use Summary to print it.
type Plan struct {
	// Functions are the classified functions, sorted by key.
	Functions []planner.ClassifyFunction
	// Steps are in execution order (L2's order, with SYNC_TRIGGERS expanded per
	// function and RemoveStale after the deletes).
	Steps []PlanStep
	// Info is what recovery.plan reported.
	Info telemetry.PlanInfo
	// Drift is the drift report (never carries a value).
	Drift planner.DriftReport
	// IAM is the IAM decision (zero when the service has no managed role).
	IAM planner.IAMDecision
}

// PlanStep is one planned step. Index is the position in the plan (from 1),
// NOT the ledger step number: the engine assigns those when it runs, and a step that
// is skipped or expanded (several specs) shifts them.
type PlanStep struct {
	Index    int64
	Kind     model.StepKind
	Function string // function key; empty for global steps
	Field    string // UPDATE_UNPUBLISHED_FIELD: planner.ClassifyField*
	Spec     StepSpec
}

// StepSpec is the input of a step: exactly the field that matches Kind is set
// (several for the kinds noted). G1-B hands each to the matching Kit method.
// Nothing here has been executed.
type StepSpec struct {
	// CREATE_FUNCTION: Kit.Lifecycle.CreateFunction. Resolve it with
	// Kit.Lifecycle.VerifyCreate (X5's strict verifier), never X2's.
	Create *lifecycle.CreateInput
	// UPDATE_CODE: Kit.Revisions.UpdateCode.
	Code *lambdasteps.Code
	// UPDATE_PUBLISHED_CONFIG: Kit.Revisions.UpdateSettings.
	Settings *lambdasteps.SettingsChange
	// UPDATE_UNPUBLISHED_FIELD: one or two ready engine specs (tags are a set and
	// a remove), run in order with Kit.Engine.Run.
	Runtime []engine.Spec
	// Concurrency describes the reserved/provisioned concurrency change of an
	// UPDATE_UNPUBLISHED_FIELD step (nil for the other fields); report only.
	Concurrency *ConcurrencyChange
	// PUBLISH_VERSION: Kit.Revisions.Publish. Its result's Version goes into
	// Alias.Version.
	Publish *lambdasteps.Publish
	// PREFLIGHT, UPDATE_ALIAS, VALIDATE_STAGE: Alias is the Params of the function
	// for Kit.Alias (Baseline, then Rollout, which runs those three steps and
	// the service validation of the function). Params.Version is EMPTY here: G1-B
	// sets it from the PUBLISH_VERSION result. The traffic class and BlueVersion of
	// X6's Baseline must be persisted by G1-B and never recomputed.
	Alias *alias.Params
	// VALIDATE_SERVICE: the functions to validate (the Params of every function
	// that is rolled out; Version empty, see Alias).
	ValidateService []alias.Params
	// ENSURE_IAM: Kit.IAM.EnsureIAM.
	IAM *iam.EnsureInput
	// SYNC_SECRETS: Kit.Secrets.Sync. It holds decrypted values in memory (see Plan).
	Secrets *secretsync.SyncInput
	// RECONCILE_HTTP_API: Kit.HTTPAPI.Reconcile.
	HTTPAPI *httpapisteps.ReconcileInput
	// SYNC_TRIGGERS: Kit.Triggers.Sync, or Kit.Triggers.RemoveStale when
	// RemoveStale is true (after every DELETE_FUNCTION).
	Triggers    *triggers.SyncInput
	RemoveStale bool
	// DELETE_FUNCTION: Kit.Lifecycle.DeleteFunction (mode DeleteAfterValidation).
	Delete *lifecycle.DeleteInput
}

// Summary prints the plan without any value of the environment.
func (p *Plan) Summary() string {
	lines := make([]string, 0, len(p.Steps))
	for _, s := range p.Steps {
		parts := []string{strconv.FormatInt(s.Index, 10), string(s.Kind)}
		if s.Function != "" {
			parts = append(parts, s.Function)
		}
		if s.Field != "" {
			parts = append(parts, "("+s.Field+")")
		}
		if s.Spec.RemoveStale {
			parts = append(parts, "remove-stale")
		}
		lines = append(lines, strings.Join(parts, " "))
	}
	return strings.Join(lines, "\n") + "\n"
}

// planInput is what buildPlan reads.
type planInput struct {
	in       Input
	d        Deps
	manifest model.Manifest // refs resolved, in memory only
	pkg      *pkgstore.VerifiedPackage
	observed model.Snapshot
	class    planner.ClassifyResult
	rt       *runtime.Steps
	// cleared are the functions whose list of events became empty (clearedTriggers): they get a RemoveAll step.
	cleared map[string]bool
}

// buildPlan turns the classification into steps with their inputs. Pure except
// for building the runtime specs (closures, nothing is called).
func buildPlan(pi planInput) ([]PlanStep, error) {
	fns := map[string]planner.ClassifyFunction{}
	for _, f := range pi.class.Functions {
		fns[f.Key] = f
	}
	var steps []PlanStep
	add := func(kind model.StepKind, fn, field string, spec StepSpec) {
		steps = append(steps, PlanStep{Index: int64(len(steps) + 1), Kind: kind, Function: fn, Field: field, Spec: spec})
	}
	params := func(key, name string) alias.Params {
		strategy := pi.in.Strategy
		// Provisioned concurrency cannot be split between versions: a function that
		// wants it flips directly (deployer.bluegreen does the same, and X6 says so).
		if v, ok := cfgInt32Ptr(pi.manifest.Functions[key], planner.ClassifyKeyProvisioned); ok && v != nil {
			strategy = deployer.RolloutStrategyDirect
		}
		return alias.Params{Function: name, Alias: pi.in.Alias, Strategy: strategy, Health: pi.in.healthFor(key)}
	}
	var rolled []alias.Params
	for _, cs := range pi.class.Steps {
		f := fns[cs.Function]
		m := pi.manifest.Functions[cs.Function]
		name := f.Name
		switch cs.Kind {
		case model.StepEnsureIAM:
			// External role or none: no IAM step.
			if pi.in.IAM != nil && pi.in.IAM.Role.Ref == "" {
				ei := pi.in.IAM.ensureInput(pi.in, pi.class)
				add(cs.Kind, "", "", StepSpec{IAM: &ei})
			}
			// SYNC_SECRETS goes right after ENSURE_IAM (a new role may need to read the secret) and before the first
			// function step (the functions read the secret when their environment starts).
			if pi.in.Secrets.needsStep() {
				si := pi.in.Secrets.syncInput()
				add(model.StepSyncSecrets, "", "", StepSpec{Secrets: &si})
			}
		case model.StepCreateFunction:
			z, ok := pi.pkg.Zips[cs.Function]
			if !ok {
				return nil, fmt.Errorf("%w: package has no ZIP for %q", ErrPackage, cs.Function)
			}
			add(cs.Kind, cs.Function, "", StepSpec{Create: &lifecycle.CreateInput{
				Name: m.Name, Role: cfgString(m, planner.ClassifyKeyRole), Runtime: cfgString(m, planner.ClassifyKeyRuntime),
				Handler: handlerOf(m), Architecture: arch(m), MemoryMB: cfgInt(m, planner.ClassifyKeyMemory),
				TimeoutSec: cfgInt(m, planner.ClassifyKeyTimeout), Layers: cfgStrings(m, planner.ClassifyKeyLayers),
				Env: cfgMap(m, planner.ClassifyKeyEnv), SubnetIDs: cfgStrings(m, planner.ClassifyKeyVPCSubnets),
				SecurityIDs: cfgStrings(m, planner.ClassifyKeyVPCSecurityGroups),
				Code:        lifecycle.Code{Bucket: pi.d.Bucket, Key: z.Key, ObjectVersion: z.VersionID}, CodeSHA256: m.ZipSHA256,
			}})
		case model.StepUpdateCode:
			z, ok := pi.pkg.Zips[cs.Function]
			if !ok {
				return nil, fmt.Errorf("%w: package has no ZIP for %q", ErrPackage, cs.Function)
			}
			sha, err := lambdasteps.CodeSHA256FromHex(m.ZipSHA256)
			if err != nil {
				return nil, err
			}
			add(cs.Kind, cs.Function, "", StepSpec{Code: &lambdasteps.Code{
				Function: name, Bucket: pi.d.Bucket, Key: z.Key, ObjectVersion: z.VersionID, CodeSHA256: sha, Architecture: arch(m),
			}})
		case model.StepUpdatePublishedConfig:
			add(cs.Kind, cs.Function, "", StepSpec{Settings: &lambdasteps.SettingsChange{Function: name, Settings: changeSettings(m, f.ConfigFields)}})
		case model.StepUpdateUnpublishedField:
			specs, err := pi.runtimeSpecs(f, m, cs.Field)
			if err != nil {
				return nil, fmt.Errorf("function %q: %w", cs.Function, err)
			}
			add(cs.Kind, cs.Function, cs.Field, StepSpec{Runtime: specs, Concurrency: concurrencyChange(m, cs.Field)})
		case model.StepPublishVersion:
			sha, err := lambdasteps.CodeSHA256FromHex(m.ZipSHA256)
			if err != nil {
				return nil, err
			}
			var base lambdasteps.Settings
			if f.Class == model.ClassCreate {
				base = createdBaseline(m)
			} else if base, err = BaselineSettings(cs.Function, pi.observed.Functions[cs.Function]); err != nil {
				return nil, err
			}
			want := changeSettings(m, f.ConfigFields)
			if f.ArchitectureChanged {
				want.Architecture = arch(m)
			}
			add(cs.Kind, cs.Function, "", StepSpec{Publish: &lambdasteps.Publish{
				Function: name, Want: lambdasteps.Published{CodeSHA256: sha, Settings: want}, Baseline: base,
			}})
		case model.StepPreflight, model.StepUpdateAlias, model.StepValidateStage:
			p := params(cs.Function, name)
			add(cs.Kind, cs.Function, "", StepSpec{Alias: &p})
			if cs.Kind == model.StepUpdateAlias {
				rolled = append(rolled, p)
			}
		case model.StepReconcileHTTPAPI:
			if pi.in.HTTPAPI == nil {
				continue
			}
			h := *pi.in.HTTPAPI
			add(cs.Kind, "", "", StepSpec{HTTPAPI: &h})
		case model.StepSyncTriggers:
			for _, key := range slices.Sorted(maps.Keys(pi.manifest.Functions)) {
				if si, ok := pi.syncInput(key); ok {
					add(cs.Kind, key, "", StepSpec{Triggers: &si})
				}
			}
		case model.StepValidateService:
			add(cs.Kind, "", "", StepSpec{ValidateService: slices.Clone(rolled)})
		case model.StepDeleteFunction:
			add(cs.Kind, cs.Function, "", StepSpec{Delete: &lifecycle.DeleteInput{Name: name, Alias: pi.in.Alias, Mode: lifecycle.DeleteAfterValidation}})
		default:
			return nil, fmt.Errorf("%w: unknown planned step kind %q", ErrInvalidInput, cs.Kind)
		}
	}
	// RemoveStale goes after the deletes (X8: it needs the validation behind it).
	if len(steps) > 0 && hasValidateService(steps) {
		for _, key := range slices.Sorted(maps.Keys(pi.manifest.Functions)) {
			if si, ok := pi.syncInput(key); ok {
				add(model.StepSyncTriggers, key, "", StepSpec{Triggers: &si, RemoveStale: true})
			} else if si, ok := pi.clearInput(key); ok {
				add(model.StepSyncTriggers, key, "", StepSpec{Triggers: &si, RemoveStale: true})
			}
		}
	}
	if err := checkAliasOrder(steps, fns); err != nil {
		return nil, err
	}
	return steps, nil
}

// checkAliasOrder is a defensive check on the order L2 gives: the async-invoke
// and provisioned-concurrency steps use the ALIAS as qualifier, so for a function
// that is being created they must come after its UPDATE_ALIAS (which creates the
// alias). A plan that says otherwise would fail half way in AWS: refuse it here.
func checkAliasOrder(steps []PlanStep, fns map[string]planner.ClassifyFunction) error {
	aliased := map[string]bool{}
	for _, s := range steps {
		switch {
		case s.Kind == model.StepUpdateAlias:
			aliased[s.Function] = true
		case s.Kind == model.StepUpdateUnpublishedField && fns[s.Function].Class == model.ClassCreate && !aliased[s.Function] &&
			(s.Field == planner.ClassifyFieldAsync || s.Field == planner.ClassifyFieldProvisioned):
			return fmt.Errorf("%w: step %d (%s of %q) uses the alias before UPDATE_ALIAS creates it", ErrInvalidPlanOrder, s.Index, s.Field, s.Function)
		}
	}
	return nil
}

// MissingClientError says which client a step of the plan needs and was not given.
type MissingClientError struct {
	Kind   model.StepKind
	Client string
}

func (e *MissingClientError) Error() string {
	return fmt.Sprintf("%v: the plan has a %s step and no %s client was given", ErrInvalidInput, e.Kind, e.Client)
}

// Is makes errors.Is(err, ErrInvalidInput) true.
func (e *MissingClientError) Is(t error) bool { return t == ErrInvalidInput }

// requireClients checks, before any effect, that every step of the plan can run
// with the clients of the Kit: a nil client would be dereferenced by G1-B,
// possibly after writes.
func requireClients(steps []PlanStep, in Input, c Clients) error {
	need := func(kind model.StepKind, ok bool, name string) error {
		if !ok {
			return &MissingClientError{Kind: kind, Client: name}
		}
		return nil
	}
	if in.Secrets != nil && (in.Secrets.needsStep() || len(in.Secrets.Changes.Deleted) > 0) {
		if err := need(model.StepSyncSecrets, c.Secrets != nil, "Secrets Manager"); err != nil {
			return err
		}
	}
	if in.HTTPAPI != nil {
		if err := need(model.StepReconcileHTTPAPI, c.API != nil, "HTTP API"); err != nil {
			return err
		}
		if err := need(model.StepReconcileHTTPAPI, c.APIPerms != nil, "HTTP API Lambda permissions"); err != nil {
			return err
		}
	}
	for _, s := range steps {
		var err error
		switch s.Kind {
		case model.StepPreflight, model.StepUpdateAlias, model.StepValidateStage, model.StepValidateService:
			if err = need(s.Kind, c.Invoker != nil, "Lambda invoker"); err == nil {
				err = need(s.Kind, c.Metrics != nil, "CloudWatch")
			}
		case model.StepReconcileHTTPAPI:
			if err = need(s.Kind, c.API != nil, "HTTP API"); err == nil {
				err = need(s.Kind, c.APIPerms != nil, "HTTP API Lambda permissions")
			}
		case model.StepSyncTriggers:
			if err = need(s.Kind, c.Triggers != nil, "Lambda triggers"); err == nil {
				if err = need(s.Kind, c.EventBridge != nil, "EventBridge"); err == nil {
					err = need(s.Kind, c.Permissions != nil, "Lambda permissions")
				}
			}
		case model.StepDeleteFunction:
			if err = need(s.Kind, c.Aliases != nil, "Lambda alias lister"); err == nil {
				err = need(s.Kind, c.Lifecycle != nil, "Lambda trigger lister")
			}
		case model.StepEnsureIAM:
			err = need(s.Kind, c.IAM != nil, "IAM")
		case model.StepSyncSecrets:
			err = need(s.Kind, c.Secrets != nil, "Secrets Manager")
		}
		if err != nil {
			return err
		}
	}
	return nil
}

func hasValidateService(steps []PlanStep) bool {
	return slices.ContainsFunc(steps, func(s PlanStep) bool { return s.Kind == model.StepValidateService })
}

// syncInput builds the triggers input of a function that declares events.
func (pi planInput) syncInput(key string) (triggers.SyncInput, bool) {
	m := pi.manifest.Functions[key]
	v, ok, _ := cfgValue(m, "events")
	list, _ := v.([]any)
	if !ok || len(list) == 0 {
		return triggers.SyncInput{}, false
	}
	events := make([]map[string]any, 0, len(list))
	for _, e := range list {
		if obj, isObj := e.(map[string]any); isObj {
			events = append(events, obj)
		}
	}
	return triggers.SyncInput{Function: m.Name, Alias: pi.in.Alias, AliasARN: pi.functionARN(m.Name) + ":" + pi.in.Alias, Events: events}, true
}

// clearInput is the RemoveAll input of a function whose events became empty.
func (pi planInput) clearInput(key string) (triggers.SyncInput, bool) {
	m := pi.manifest.Functions[key]
	if !pi.cleared[m.Name] {
		return triggers.SyncInput{}, false
	}
	if _, has := pi.syncInput(key); has {
		return triggers.SyncInput{}, false
	}
	return triggers.SyncInput{Function: m.Name, Alias: pi.in.Alias, AliasARN: pi.functionARN(m.Name) + ":" + pi.in.Alias, RemoveAll: true}, true
}

func (pi planInput) functionARN(name string) string {
	return fmt.Sprintf("arn:aws:lambda:%s:%s:function:%s", pi.in.Region, pi.in.Account, name)
}

// ConcurrencyChange is what an UPDATE_UNPUBLISHED_FIELD step of reserved or
// provisioned concurrency does: remove the value (the service configuration
// does not declare it) or set Value. Numbers only; used to word the report.
type ConcurrencyChange struct {
	Remove bool
	Value  int32
}

// concurrencyChange is nil for a field that is not a concurrency one.
func concurrencyChange(m model.ManifestFunction, field string) *ConcurrencyChange {
	var key string
	switch field {
	case planner.ClassifyFieldReserved:
		key = planner.ClassifyKeyReservedConcurrency
	case planner.ClassifyFieldProvisioned:
		key = planner.ClassifyKeyProvisioned
	default:
		return nil
	}
	if v, _ := cfgInt32Ptr(m, key); v != nil {
		return &ConcurrencyChange{Value: *v}
	}
	return &ConcurrencyChange{Remove: true}
}

// runtimeSpecs builds the engine specs of one out-of-version field.
func (pi planInput) runtimeSpecs(f planner.ClassifyFunction, m model.ManifestFunction, field string) ([]engine.Spec, error) {
	name := m.Name
	one := func(sp engine.Spec, err error) ([]engine.Spec, error) {
		if err != nil {
			return nil, err
		}
		return []engine.Spec{sp}, nil
	}
	switch field {
	case planner.ClassifyFieldReserved:
		v, _ := cfgInt32Ptr(m, planner.ClassifyKeyReservedConcurrency)
		return one(pi.rt.ReservedConcurrency(name, v))
	case planner.ClassifyFieldProvisioned:
		v, _ := cfgInt32Ptr(m, planner.ClassifyKeyProvisioned)
		return one(pi.rt.ProvisionedConcurrency(name, pi.in.Alias, v))
	case planner.ClassifyFieldAsync:
		cfg := cfgMap(m, planner.ClassifyKeyAsyncInvoke)
		for k, v := range cfgMap(m, planner.ClassifyKeyDestinations) {
			cfg[k] = v
		}
		return one(pi.rt.AsyncInvoke(name, pi.in.Alias, cfg))
	case planner.ClassifyFieldTags:
		want := cfgMap(m, planner.ClassifyKeyTags)
		var remove []string
		for k := range pi.observed.Functions[f.Key].Tags {
			if _, keep := want[k]; !keep && !strings.HasPrefix(k, "aws:") {
				remove = append(remove, k)
			}
		}
		slices.Sort(remove)
		return pi.rt.TagSteps(pi.functionARN(name), want, remove)
	}
	return nil, fmt.Errorf("%w: unknown field %q", ErrInvalidInput, field)
}

// IAMDesired is the managed role of the service (from the service config).
type IAMDesired struct {
	Service, Stage string
	Role           config.ResourceSpec
	Trust          []string
	Policies       map[string]config.PolicyConfig
}

func (d IAMDesired) ensureInput(in Input, class planner.ClassifyResult) iam.EnsureInput {
	code, cfg := planChanges(class)
	return iam.EnsureInput{
		Service: d.Service, Stage: d.Stage, Role: d.Role, Trust: d.Trust, Policies: d.Policies,
		AllowRemoval: in.AllowIAMRemoval, Reason: in.IAMReason, HasCodeChange: code, HasConfigChange: cfg,
	}
}

// planChanges says whether the plan changes code or configuration, for the IAM
// rule (a deploy that removes permissions may do nothing else).
func planChanges(class planner.ClassifyResult) (code, cfg bool) {
	for _, f := range class.Functions {
		switch f.Class {
		case model.ClassNoop:
		case model.ClassCreate, model.ClassDelete:
			code, cfg = true, true
		default:
			code = code || f.CodeChanged
			cfg = cfg || len(f.ConfigFields) > 0 || len(f.OutOfVersionFields) > 0
		}
	}
	return code, cfg
}

// checkIAM applies the IAM rule (L5) before any effect, reading the role. It
// mirrors the check X8 runs inside the step, so a rejected plan is refused here,
// before the operation moves. The info carries counts only.
func checkIAM(ctx context.Context, client resources.IAM, d IAMDesired, in Input, class planner.ClassifyResult) (planner.IAMDecision, telemetry.PlanInfo, error) {
	if d.Role.Ref != "" {
		return planner.IAMDecision{}, telemetry.PlanInfo{}, nil
	}
	name := d.Role.PhysicalRoleName(d.Service, d.Stage)
	role, err := client.GetRole(ctx, name)
	var current planner.IAMPolicy
	switch {
	case errors.Is(err, resources.ErrNotFound):
	case err != nil:
		return planner.IAMDecision{}, telemetry.PlanInfo{}, fmt.Errorf("reading role %s: %w", name, err)
	case role.ManagedBy != config.ManagedBy:
		return planner.IAMDecision{}, telemetry.PlanInfo{}, fmt.Errorf("role %s exists and is not managed by %s", name, config.ManagedBy)
	default:
		if current, err = mergePolicies(role.Policies, nil); err != nil {
			return planner.IAMDecision{}, telemetry.PlanInfo{}, err
		}
		current.TrustServices = slices.Clone(role.Trust)
		current.ManagedPolicies = slices.Clone(role.ManagedPolicies)
	}
	docs := make(map[string]map[string]any, len(d.Policies))
	for n, p := range d.Policies {
		docs[n] = p.Document
	}
	desired, err := mergePolicies(role.Policies, docs)
	if err != nil {
		return planner.IAMDecision{}, telemetry.PlanInfo{}, err
	}
	desired.TrustServices = slices.Clone(d.Trust)
	desired.ManagedPolicies = d.Role.ManagedPolicyArns
	if !in.AllowIAMRemoval {
		desired.ManagedPolicies = append(slices.Clone(role.ManagedPolicies), d.Role.ManagedPolicyArns...)
	}
	code, cfg := planChanges(class)
	dec, err := planner.CheckIAMRule(planner.IAMRuleInput{
		Current: current, Desired: desired, AllowRemoval: in.AllowIAMRemoval, Reason: in.IAMReason,
		HasCodeChange: code, HasConfigChange: cfg,
	})
	info := planner.IAMTraceInfo(dec, err)
	var only *planner.IAMRemovalOnlyError
	if errors.As(err, &only) {
		info.IAMRemovals = int64(only.RemovalCount())
	}
	return dec, info, err
}

func mergePolicies(base, over map[string]map[string]any) (planner.IAMPolicy, error) {
	all := maps.Clone(base)
	if all == nil {
		all = map[string]map[string]any{}
	}
	maps.Copy(all, over)
	var out planner.IAMPolicy
	for _, n := range slices.Sorted(maps.Keys(all)) {
		p, err := planner.ParseIAMPolicy(all[n])
		if err != nil {
			return planner.IAMPolicy{}, fmt.Errorf("policy %q: %w", n, err)
		}
		out.Statements = append(out.Statements, p.Statements...)
	}
	return out, nil
}

// targetsFor lists what to observe: the union of the desired functions and the
// baseline functions (L3 contract: a baseline function that is not observed is
// an error, not "deleted by hand").
func targetsFor(m model.Manifest, base *model.Snapshot) []observe.Target {
	seen := map[string]observe.Target{}
	if base != nil {
		for k, f := range base.Functions {
			if f.Name != "" {
				seen[k] = observe.Target{Key: k, Name: f.Name}
			}
		}
	}
	for k, f := range m.Functions {
		seen[k] = observe.Target{Key: k, Name: f.Name}
	}
	out := make([]observe.Target, 0, len(seen))
	for _, k := range slices.Sorted(maps.Keys(seen)) {
		out = append(out, seen[k])
	}
	return out
}
