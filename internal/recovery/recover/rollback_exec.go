package recover

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/lambda"
	lambdatypes "github.com/aws/aws-sdk-go-v2/service/lambda/types"

	apiv2 "github.com/Drafteame/draft-deploy/internal/httpapi"
	"github.com/Drafteame/draft-deploy/internal/recovery/engine"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/observe"
	"github.com/Drafteame/draft-deploy/internal/recovery/steps/alias"
	httpapisteps "github.com/Drafteame/draft-deploy/internal/recovery/steps/httpapi"
	"github.com/Drafteame/draft-deploy/internal/recovery/steps/lifecycle"
	"github.com/Drafteame/draft-deploy/internal/recovery/steps/runtime"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry"
)

// execute runs the rollback in a fixed order. Each phase reads AWS and skips what
// is already back, so a rollback that was cut finishes by running again:
//
//  1. resolve the step left INTENT/UNKNOWN (X2's verify);
//  2. the aliases, in REVERSE order of the movement, each restored and validated;
//  3. the fields outside the version the deploy touched;
//  4. the stage of the HTTP API (before the functions it routes to are deleted);
//  5. the functions the deploy created are deleted;
//  6. the guard on $LATEST (see checkLatest).
func (r *rollbacker) execute() error {
	if err := r.resolvePending(); err != nil {
		return err
	}
	for _, name := range slices.Backward(r.view.order) {
		if err := r.restoreAlias(name); err != nil {
			return err
		}
	}
	if err := r.restoreFields(); err != nil {
		return err
	}
	if err := r.restoreAPI(); err != nil {
		return err
	}
	if err := r.deleteCreated(); err != nil {
		return err
	}
	if err := r.checkLatest(); err != nil {
		return err
	}
	r.addWarnings()
	return nil
}

// --- 1. the step left pending ------------------------------------------------

// resolvePending closes the last step of the ledger when it is INTENT or UNKNOWN,
// reading AWS (the engine refuses any further step otherwise). A read that cannot
// decide leaves the step as it was and the rollback blocks AWS_RESULT_UNKNOWN.
// PREFLIGHT and VALIDATE_* only read or invoke: they are closed FAILED without
// claiming they applied anything (never CONFIRMED by a verify, never a synthesized
// "passed").
func (r *rollbacker) resolvePending() error {
	last, ok := r.kit.eng.Last()
	if !ok || last.Status.IsClosed() {
		return nil
	}
	rs := engine.ResolveSpec{}
	var err error
	switch last.Kind {
	case model.StepPreflight, model.StepValidateStage, model.StepValidateService:
		rs.Verify = func(context.Context) (bool, string, error) { return false, "", nil }
	case model.StepUpdateAlias:
		rs.Verify, rs.Function, err = r.verifyAlias(last)
	case model.StepUpdateUnpublishedField:
		rs.Verify, rs.Function, err = r.verifyField(last)
	case model.StepDeleteFunction:
		var d struct {
			Function string `json:"function"`
		}
		if json.Unmarshal([]byte(last.Desired), &d) != nil || d.Function == "" {
			return fmt.Errorf("%w: step %d: unreadable desired value", ErrRollbackPending, stepNumber(last))
		}
		rs.Verify, rs.Function = r.kit.life.VerifyDelete(d.Function), d.Function
	case model.StepReconcileHTTPAPI:
		rs.Verify, err = r.verifyAPI(last)
	default:
		return r.view.pendingError(r.state.ActiveOperationID) // prepare refused it before the lease
	}
	if err != nil {
		return err
	}
	_, err = r.kit.eng.Resolve(r.work, rs)
	if err == nil || errors.Is(err, engine.ErrNotApplied) {
		return nil
	}
	return err
}

func (r *rollbacker) verifyAlias(s model.Step) (engine.VerifyFunc, string, error) {
	var d struct {
		Alias        string `json:"alias"`
		Blue         string `json:"blue"`
		Function     string `json:"function"`
		GreenPercent int    `json:"greenPercent"`
		Version      string `json:"version"`
	}
	if json.Unmarshal([]byte(s.Desired), &d) != nil || d.Function == "" || d.Alias == "" || d.Version == "" {
		return nil, "", fmt.Errorf("%w: step %d: unreadable desired value", ErrRollbackPending, stepNumber(s))
	}
	routing := map[string]float64{d.Version: 1}
	if d.GreenPercent < 100 {
		blue := float64(100-d.GreenPercent) / 100
		routing = map[string]float64{d.Blue: blue, d.Version: 1 - blue}
	}
	v := engine.NewVerifier(r.d.Clients.reader(), d.Alias, engine.WithGuard(r.lease.Guard), engine.WithSettle(engine.DefaultSettle, r.d.clock().Sleep))
	return v.UpdateAlias(observe.Target{Key: d.Function, Name: d.Function}, routing), d.Function, nil
}

// verifyField rebuilds the spec of the pending field step from its desired value
// and returns its Verify.
func (r *rollbacker) verifyField(s model.Step) (engine.VerifyFunc, string, error) {
	var d struct {
		Field    string            `json:"field"`
		Function string            `json:"function"`
		Alias    string            `json:"alias"`
		Value    *int32            `json:"value"`
		Config   map[string]string `json:"config"`
		Set      map[string]string `json:"set"`
		Remove   []string          `json:"remove"`
	}
	if json.Unmarshal([]byte(s.Desired), &d) != nil || d.Function == "" {
		return nil, "", fmt.Errorf("%w: step %d: unreadable desired value", ErrRollbackPending, stepNumber(s))
	}
	var spec engine.Spec
	var err error
	switch d.Field {
	case "reserved_concurrency":
		spec, err = r.kit.runtime.ReservedConcurrency(d.Function, d.Value)
	case "provisioned_concurrency":
		spec, err = r.kit.runtime.ProvisionedConcurrency(d.Function, d.Alias, d.Value)
	case "async_invoke":
		spec, err = r.kit.runtime.AsyncInvoke(d.Function, d.Alias, d.Config)
	case "tags_set":
		spec, err = r.kit.runtime.TagsSet(r.functionARN(d.Function), d.Set)
	case "tags_remove":
		spec, err = r.kit.runtime.TagsRemove(r.functionARN(d.Function), d.Remove)
	default:
		err = fmt.Errorf("unknown field %q", d.Field)
	}
	if err != nil || spec.Verify == nil {
		return nil, "", fmt.Errorf("%w: step %d: %v", ErrRollbackPending, stepNumber(s), err)
	}
	return spec.Verify, d.Function, nil
}

func (r *rollbacker) verifyAPI(s model.Step) (engine.VerifyFunc, error) {
	var d struct {
		Action     string `json:"action"`
		APIID      string `json:"apiId"`
		Name       string `json:"name"`
		Previous   string `json:"previousDeployment"`
		Deployment string `json:"deployment"`
	}
	if json.Unmarshal([]byte(s.Desired), &d) != nil || r.kit.api == nil {
		return nil, fmt.Errorf("%w: step %d (RECONCILE_HTTP_API) cannot be read without an HTTP API client", ErrRollbackPending, stepNumber(s))
	}
	if d.Action == "restore" {
		api := r.d.Clients.API
		return func(ctx context.Context) (bool, string, error) {
			st, err := api.GetStage(ctx, d.APIID, string(apiv2.DefaultStage))
			if err != nil {
				return false, "", err
			}
			return st.ActiveDeployment == d.Deployment, "", nil
		}, nil
	}
	return r.kit.api.VerifyReconcile(apiv2.Desired{APIID: d.APIID, Name: d.Name}, d.Previous), nil
}

// functionARN is the unqualified ARN of a function (the resource of its tags).
func (r *rollbacker) functionARN(name string) string {
	return fmt.Sprintf("arn:aws:lambda:%s:%s:function:%s", r.in.Region, r.in.Account, name)
}

// --- 2. the aliases ----------------------------------------------------------

// aliasBaseline rebuilds X6's Baseline from the FUNCTION row of the operation
// (written once, before the first move, by G1-B) and NEVER recomputes it: once the
// alias moved, alias.Controller.Baseline would answer the green version. An
// unknown or unrecorded class reads as low traffic (the stricter one), an empty
// BlueVersion as a new alias. It is the same rule as run.ReadAliasBaseline
// (TestAliasBaselineMatchesRun pins it).
func (r *rollbacker) aliasBaseline(key string) (alias.Baseline, error) {
	row, err := r.d.Store.GetFunction(r.work, r.pk, r.state.ActiveOperationID, key)
	if err != nil {
		return alias.Baseline{}, fmt.Errorf("recover: read the alias baseline of %q: %w", key, err)
	}
	ab := row.AliasBaseline()
	traffic := telemetry.TrafficClass(ab.Traffic)
	if ab.BlueVersion != "" && traffic == "" {
		traffic = telemetry.TrafficLow
	}
	return alias.Baseline{BlueVersion: ab.BlueVersion, Traffic: traffic}, nil
}

// restoreAlias puts the alias of one function back on the version it served before
// the deploy and validates the service, through the same Controller G1 uses.
func (r *rollbacker) restoreAlias(name string) error {
	moves := r.view.moves[name]
	if r.isCreated(name) || len(moves) == 0 {
		return nil // a created function is deleted in step 5: it has no alias to go back to
	}
	key, ok := r.keys[name]
	if !ok {
		return fmt.Errorf("%w: the alias of %s moved but the function is neither in the baseline nor created by this deploy", errManual, name)
	}
	b, err := r.aliasBaseline(key)
	if err != nil {
		return err
	}
	green := greenOf(moves, b.BlueVersion)
	if green == "" {
		return nil // it only ever moved to its previous version
	}
	if b.BlueVersion == "" {
		return fmt.Errorf("%w: the alias baseline of %s was never recorded, so the version to go back to is unknown", errManual, name)
	}
	p := alias.Params{Function: name, Alias: moves[len(moves)-1].Alias, Version: green, Health: r.in.Health}
	serves, onBlue, found, err := r.aliasState(p, b.BlueVersion)
	if err != nil {
		return fmt.Errorf("recover: read the alias of %s: %w", name, err)
	}
	switch {
	case serves:
		box := &causeBox{}
		rolledBack, err := r.kit.alias.RestoreAfterResolvedMove(r.work, p, b, box)
		if err != error(box) {
			if rolledBack {
				r.res.Restored = append(r.res.Restored, name)
			}
			return err
		}
	case onBlue:
		// Already back. If the restore was written but its validation was not (a cut,
		// or G1's own restore), validate now: the rollback never closes on an alias it
		// did not see healthy.
		if lr := lastRestore(moves, b.BlueVersion); lr > 0 && r.view.validations[name] < lr {
			if err := r.kit.alias.ValidateService(r.work, p, b); err != nil {
				return err
			}
		}
	default:
		return fmt.Errorf("%w: the alias of %s serves version %s, neither the one the deploy published (%s) nor the previous one (%s): someone moved it", errManual, name, found, green, b.BlueVersion)
	}
	r.res.Restored = append(r.res.Restored, name)
	return nil
}

// causeBox carries "no error" through Controller.RestoreAfterResolvedMove, which
// returns its cause unchanged when the restore and its validation went through.
type causeBox struct{}

func (*causeBox) Error() string { return "recover: restored" }

// aliasState reads the alias: serves says it still routes (part of) its traffic to
// the version the deploy published; onBlue says it serves only the previous one.
func (r *rollbacker) aliasState(p alias.Params, blue string) (serves, onBlue bool, found string, err error) {
	out, err := r.d.Clients.reader().GetAlias(r.work, &lambda.GetAliasInput{FunctionName: aws.String(p.Function), Name: aws.String(p.Alias)})
	if err != nil {
		return false, false, "", err
	}
	var extra map[string]float64
	if out.RoutingConfig != nil {
		extra = out.RoutingConfig.AdditionalVersionWeights
	}
	found = aws.ToString(out.FunctionVersion)
	if _, has := extra[p.Version]; has || found == p.Version {
		return true, false, found, nil
	}
	return false, found == blue && len(extra) == 0, found, nil
}

func (r *rollbacker) isCreated(name string) bool {
	for _, c := range r.view.created {
		if c.Name == name {
			return true
		}
	}
	return false
}

// --- 3. fields outside the version -------------------------------------------

// restoreFields returns the fields the deploy touched outside the version to the
// baseline value: provisioned concurrency, asynchronous invocation and tags exactly;
// reserved concurrency to max(previous, new) (X4's ReservedRollbackTarget: a rollback
// never leaves less capacity than before). Every step is a rollback step
// (AfterFailed) and is skipped when AWS already has the target.
func (r *rollbacker) restoreFields() error {
	for _, name := range sortedKeys(r.view.fields) {
		if r.isCreated(name) || slices.Contains(r.view.deleted, name) {
			continue
		}
		key, ok := r.keys[name]
		if !ok {
			return fmt.Errorf("%w: %s had fields changed but is neither in the baseline nor created by this deploy", errManual, name)
		}
		fs, f := r.doc.Snapshot.Functions[key], r.view.fields[name]
		var specs []engine.Spec
		add := func(sp engine.Spec, err error) error {
			if err != nil {
				return fmt.Errorf("recover: rebuild the step that restores a field of %s: %w", name, err)
			}
			specs = append(specs, sp)
			return nil
		}
		if f.reserved {
			target := runtime.ReservedRollbackTarget(fs.ReservedConcurrency, f.reservedValue)
			if err := add(r.kit.runtime.ReservedConcurrency(name, target)); err != nil {
				return err
			}
			if !equalInt32Ptr(target, fs.ReservedConcurrency) {
				r.warn("reserved concurrency of %s stays at %s (the larger of the previous and the new value, so the rollback never leaves less capacity); a new deploy changes it", name, describeLimit(target))
			}
		}
		if f.provisioned && !r.provisionedBack(name, f.provisionedAlia, fs.ProvisionedConcurrency) {
			// Not through Verify: for a value that differs it polls until PollTimeout (15 minutes
			// of a lease that is being renewed), and here a single read says whether to act.
			if err := add(r.kit.runtime.ProvisionedConcurrency(name, f.provisionedAlia, fs.ProvisionedConcurrency)); err != nil {
				return err
			}
		}
		if f.async {
			if err := add(r.kit.runtime.AsyncInvoke(name, f.asyncAlias, fs.AsyncInvoke)); err != nil {
				return err
			}
		}
		if len(f.tagKeys) > 0 {
			set, remove := map[string]string{}, []string{}
			for _, k := range sortedKeys(f.tagKeys) {
				if v, had := fs.Tags[k]; had {
					set[k] = v
				} else {
					remove = append(remove, k)
				}
			}
			tagSpecs, err := r.kit.runtime.TagSteps(r.functionARN(name), set, remove)
			if err != nil {
				return fmt.Errorf("recover: rebuild the tag steps of %s: %w", name, err)
			}
			specs = append(specs, tagSpecs...)
		}
		for _, sp := range specs {
			if sp.Verify != nil && !strings.Contains(sp.Desired, `"provisioned_concurrency"`) {
				if done, _, err := sp.Verify(r.work); err == nil && done {
					continue // AWS already has the baseline value
				}
			}
			sp.AfterFailed = true
			if _, err := r.kit.eng.Run(r.work, sp); err != nil {
				return err
			}
		}
	}
	return nil
}

// --- 4. the HTTP API ---------------------------------------------------------

// restoreAPI moves the stage back to the deployment recorded BEFORE the deploy
// promoted (X8 RestoreStage), whatever state the reconcile step is in: the step is
// idempotent and makes no call when the stage already serves it. An API the deploy
// created has no previous deployment: it stays (deleting an API is not undoing a
// stage) and it is said.
func (r *rollbacker) restoreAPI() error {
	if r.view.api == nil {
		return nil
	}
	if r.kit.api == nil {
		return fmt.Errorf("%w: the deploy reconciled an HTTP API and rollback has no API client to restore its stage", errManual)
	}
	_, err := r.kit.api.RestoreStage(r.work, httpapisteps.RestoreInput{Desired: apiv2.Desired{APIID: r.view.api.APIID, Name: r.view.api.Name}, DeploymentOp: r.state.ActiveOperationID})
	if errors.Is(err, httpapisteps.ErrNoPreviousDeployment) {
		r.warn("the HTTP API %s had no deployment before this deploy: its stage was not restored (rollback does not delete an API)", apiLabel(r.view.api))
		return nil
	}
	return err
}

func apiLabel(a *apiTouch) string {
	if a.Name != "" {
		return a.Name
	}
	return a.APIID
}

// --- 5. created functions ----------------------------------------------------

// deleteCreated deletes the functions this deploy created, through X5's rollback
// mode (it requires a CONFIRMED CREATE_FUNCTION of the function in this operation,
// so a function that existed before can never be deleted). A create that was not
// confirmed is not deleted here: the final check refuses to close while such a
// function exists.
func (r *rollbacker) deleteCreated() error {
	done := map[string]bool{}
	for _, c := range r.view.created {
		if c.Status != model.StepConfirmed || r.view.deletedCreated[c.Name] || done[c.Name] {
			continue
		}
		done[c.Name] = true
		if _, err := r.kit.life.DeleteFunction(r.work, lifecycle.DeleteInput{
			Name: c.Name, Alias: r.in.aliasName(), Mode: lifecycle.DeleteCreated, CreatedInOp: r.state.ActiveOperationID,
		}); err != nil {
			return err
		}
		r.res.Deleted = append(r.res.Deleted, c.Name)
	}
	return nil
}

// --- 6. $LATEST --------------------------------------------------------------

// checkLatest refuses to close when the deploy applied code or configuration to
// $LATEST (not reverted) and an event source mapping delivers to $LATEST (its
// FunctionArn has no qualifier): restoring the aliases would leave those events on
// the code of the failed deploy. It reads the REAL mappings of the functions that
// remain, as G1 does; a list that cannot be read counts as "yes". Residual limits
// (not covered): EventBridge rules, direct invocations by ARN without qualifier,
// S3, SNS and other sources, and the routes of the HTTP API.
func (r *rollbacker) checkLatest() error {
	if !r.view.latestTouched {
		return nil
	}
	lister := r.d.Clients.Lifecycle
	if lister == nil {
		return fmt.Errorf("%w: the deploy changed $LATEST and rollback cannot read the event source mappings to know whether one delivers to it", errManual)
	}
	for _, name := range r.remaining() {
		var marker *string
		for {
			out, err := lister.ListEventSourceMappings(r.work, &lambda.ListEventSourceMappingsInput{FunctionName: aws.String(name), Marker: marker})
			if err != nil {
				return fmt.Errorf("%w: the event source mappings of %s cannot be read: %v", errManual, name, err)
			}
			for _, m := range out.EventSourceMappings {
				// arn:aws:lambda:region:account:function:name has 6 colons: no qualifier.
				if arn := aws.ToString(m.FunctionArn); arn != "" && strings.Count(arn, ":") < 7 {
					return fmt.Errorf("%w: an event source mapping delivers to $LATEST of %s, which keeps the code or configuration of the failed deploy", errManual, name)
				}
			}
			if marker = out.NextMarker; marker == nil || *marker == "" {
				break
			}
		}
	}
	return nil
}

// remaining lists the baseline functions that still exist after the rollback.
func (r *rollbacker) remaining() []string {
	var out []string
	for _, fs := range r.doc.Snapshot.Functions {
		if fs.Name != "" && fs.Exists && !slices.Contains(r.view.deleted, fs.Name) {
			out = append(out, fs.Name)
		}
	}
	slices.Sort(out)
	return out
}

// addWarnings says what rollback leaves, for the operator (SPEC).
func (r *rollbacker) addWarnings() {
	if len(r.view.deleted) > 0 {
		r.warn("functions deleted by the deploy cannot come back: %s", joinNames(r.view.deleted))
	}
	if r.view.syncApply {
		r.warn("the deploy applied a trigger synchronization: new sources, filters and batch sizes are not undone (CH-08.4)")
	}
	for _, s := range r.view.steps {
		if s.Kind == model.StepEnsureIAM && s.Status == model.StepConfirmed {
			r.warn("the IAM permissions the deploy added stay (the previous code does not use them); a later deploy removes them")
			break
		}
	}
	if r.view.latestTouched {
		r.warn("$LATEST may keep the code or configuration of the failed deploy; it does not receive traffic and the next deploy corrects it before publishing")
	}
}

func equalInt32Ptr(a, b *int32) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

// describeLimit says a reserved concurrency in words (nil is no limit).
func describeLimit(v *int32) string {
	if v == nil {
		return "no limit"
	}
	return fmt.Sprint(*v)
}

// provisionedBack reads the provisioned concurrency of the alias ONCE: it is back when
// there is none and the baseline had none, or it is the baseline value and READY.
func (r *rollbacker) provisionedBack(name, aliasName string, want *int32) bool {
	out, err := r.d.Clients.reader().GetProvisionedConcurrencyConfig(r.work, &lambda.GetProvisionedConcurrencyConfigInput{FunctionName: aws.String(name), Qualifier: aws.String(aliasName)})
	var none *lambdatypes.ProvisionedConcurrencyConfigNotFoundException
	switch {
	case errors.As(err, &none):
		return want == nil
	case err != nil || want == nil:
		return false
	}
	return aws.ToInt32(out.RequestedProvisionedConcurrentExecutions) == *want && out.Status == lambdatypes.ProvisionedConcurrencyStatusEnumReady
}
