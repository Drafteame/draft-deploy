package run

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/lambda"

	"github.com/Drafteame/draft-deploy/internal/recovery/awsapi"
	"github.com/Drafteame/draft-deploy/internal/recovery/baseline"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/observe"
	"github.com/Drafteame/draft-deploy/internal/recovery/planner"
	"github.com/Drafteame/draft-deploy/internal/recovery/steps/alias"
	"github.com/Drafteame/draft-deploy/internal/recovery/steps/runtime"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry"
)

// resumePlan rebuilds the plan of the operation.
//
// The plan of a deploy is a function of the package and of the state of AWS BEFORE the deploy.
// After a cut that state is partly gone, so planning against AWS as it is now would drop work
// that is not finished (a function whose alias is split 50/50 reads as "unchanged": its
// published version is the green one) and would never validate it. The state before is rebuilt
// from what the operation recorded:
//
//   - a function the plan CREATED reads as absent (its FUNCTION row says CREATE);
//   - a function whose alias existed reads as its alias at BlueVersion, the version persisted
//     in its FUNCTION row (contract-11), by reading that published version, which is immutable;
//   - a function the plan DELETES that is already gone is taken from the baseline;
//   - everything else (fields outside the version, concurrency, tags) is read as it is now:
//     what is already applied is not work left to do.
//
// Drift is NOT checked again: the operation itself changed AWS, and the checks that protect
// against someone else's change are the ones of the steps (X3 compares $LATEST with the full
// expected state before publishing, X6 refuses an alias that is not where the baseline says,
// X7 sends the RevisionId).
func (r *runner) resumePlan(s *Session) error {
	d, in := r.d, r.in
	rows, err := d.Store.ListFunctions(r.ctx, r.pk, r.opID)
	if err != nil {
		return fmt.Errorf("resume: read the FUNCTION rows: %w", err)
	}
	byKey := make(map[string]model.FunctionRow, len(rows))
	for _, row := range rows {
		byKey[functionKeyOf(row.SK, r.opID)] = row
	}
	// A function whose alias moved in the ledger and whose baseline was not recorded cannot be planned: the state before the deploy
	// is gone, and reading the alias now would take the new version for the old one (the function would read as unchanged and never
	// be validated). Refused before anything else.
	steps, err := d.Store.ListSteps(r.ctx, r.pk, r.opID)
	if err != nil {
		return fmt.Errorf("resume: read the ledger: %w", err)
	}
	// The ledger attributes every step to a function through STEP.function (contract-14), never through Desired: a row of a
	// function kind that does not name it cannot be attributed, so the operation cannot be continued.
	if err := requireStepFunctions(steps); err != nil {
		var nf *StepWithoutFunctionError
		errors.As(err, &nf)
		return r.blockAt(model.BlockManualIntervention, nf.Step, err)
	}
	for key, row := range byKey {
		if row.BlueVersion != "" || row.Classification == model.ClassCreate {
			continue
		}
		for _, st := range steps {
			if st.Kind == model.StepUpdateAlias && st.Function == s.Manifest.Functions[key].Name {
				return r.blockAt(model.BlockManualIntervention, stepSeq(st), &BaselineLostError{Function: key})
			}
		}
	}
	doc, err := d.Baseline.Get(r.ctx, in.Service, in.Stage, baseline.Ref{URI: s.State.BaselineRef, SHA256: s.State.BaselineSHA256})
	if err == nil && doc.Generation != s.State.Generation {
		err = fmt.Errorf("%w: the baseline STATE points at is generation %d, STATE is at %d", baseline.ErrIntegrity, doc.Generation, s.State.Generation)
	}
	if err != nil {
		return r.blockAt(model.BlockCheckFailed, 0, fmt.Errorf("baseline of generation %d: %w", s.State.Generation, err))
	}
	doc.Snapshot = scopedBaseline(s.Manifest, doc.Snapshot)
	s.Baseline = doc.Snapshot
	resolved, err := r.resolved(s.Manifest)
	if err != nil {
		return r.blockAt(model.BlockCheckFailed, 0, err)
	}
	manifest := resolved
	targets := targetsFor(s.Manifest, &doc.Snapshot)

	var (
		pre   model.Snapshot
		class planner.ClassifyResult
		cerr  error
	)
	for try := 1; ; try++ {
		obs, oerr := r.observe(targets)
		if oerr != nil {
			return r.blockAt(model.BlockAWSError, 0, oerr)
		}
		if pre, oerr = r.preState(obs, byKey, doc.Snapshot, s.Manifest); oerr != nil {
			return r.blockAt(model.BlockAWSError, 0, oerr)
		}
		manifest = keepDeployedReleaseMetadata(resolved, pre)
		class, cerr = planner.Classify(planner.ClassifyInput{Manifest: manifest, Snapshot: pre})
		if !errors.Is(cerr, planner.ErrClassifyPending) || try >= stableTries {
			break
		}
		if err := r.clk.Sleep(r.ctx, stableWait); err != nil {
			return err
		}
		telemetry.ObserveRetry(r.ctx, stableWait)
	}
	if cerr != nil {
		return r.blockAt(model.BlockCheckFailed, 0, cerr)
	}
	s.Observed = pre
	s.Manifest = keepDeployedReleaseMetadata(s.Manifest, pre)
	if err := resumeDrift(doc.Snapshot, pre, byKey, steps, s.Manifest); err != nil {
		return r.blockAt(model.BlockDrift, 0, err)
	}

	pctx, end := telemetry.Start(r.ctx, telemetry.SpanPlan)
	info := planner.ClassifyTraceInfo(class)
	reason, err := r.evaluateResume(pctx, s, manifest, pre, class, &info)
	telemetry.Annotate(pctx, info)
	end(err)
	if err != nil {
		return r.blockAt(reason, 0, err)
	}
	return nil
}

// evaluateResume is evaluate of G1-A without the drift gate and without writing the FUNCTION rows
// (they exist): it checks IAM, builds the steps and the Kit.
func (r *runner) evaluateResume(ctx context.Context, s *Session, manifest model.Manifest, pre model.Snapshot,
	class planner.ClassifyResult, info *telemetry.PlanInfo) (model.BlockReason, error) {
	d, in := r.d, r.in
	plan := &Plan{Functions: class.Functions}
	if in.IAM != nil {
		if d.Clients.IAM == nil {
			return model.BlockCheckFailed, fmt.Errorf("%w: the service has a managed role and no IAM client was given", ErrInvalidInput)
		}
		dec, iinfo, err := checkIAM(ctx, d.Clients.IAM, *in.IAM, in, class)
		*info = planner.MergeTraceInfo(*info, iinfo)
		if err != nil {
			reason := model.BlockUnsupportedChange
			if !isIAMRule(err) {
				reason = model.BlockCheckFailed
			}
			return reason, err
		}
		plan.IAM = dec
	}
	cleared, err := clearedTriggers(ctx, d.Store, r.pk, s.State.Generation, manifest)
	if err != nil {
		return model.BlockAWSError, fmt.Errorf("run: read the ledger of the previous generation: %w", err)
	}
	steps, err := buildPlan(planInput{in: in, d: d, manifest: manifest, pkg: s.Package, observed: pre, cleared: cleared, class: class, rt: &runtime.Steps{Lambda: d.Clients.Lambda, Clock: r.clk, Guard: s.guardCall}})
	if err != nil {
		return model.BlockCheckFailed, err
	}
	if err := requireClients(steps, in, d.Clients); err != nil {
		return model.BlockCheckFailed, err
	}
	plan.Steps, plan.Info = steps, *info
	s.Plan = plan
	if err := r.rebuildKit(s); err != nil {
		return model.BlockCheckFailed, err
	}
	return "", nil
}

// rebuildKit wires the steps of the operation over a fresh engine, which reads the ledger as it is.
func (r *runner) rebuildKit(s *Session) error {
	kit, err := newKit(r.ctx, kitInput{pk: r.pk, opID: r.opID, execID: r.in.Owner.Name, lease: r.lease, store: r.d.Store, clients: r.d.Clients,
		clock: r.clk, observed: s.Observed, rollout: r.in.rolloutPolicy(), retryFailed: true})
	if err != nil {
		return err
	}
	s.Kit = kit
	return nil
}

// preState is the observation of AWS as it was before the deploy (see resumePlan).
func (r *runner) preState(obs model.Snapshot, rows map[string]model.FunctionRow, base model.Snapshot, m model.Manifest) (model.Snapshot, error) {
	out := model.Snapshot{Functions: make(map[string]model.FunctionSnapshot, len(obs.Functions))}
	maps.Copy(out.Functions, obs.Functions)
	for key, row := range rows {
		fs, seen := obs.Functions[key]
		switch {
		case row.Classification == model.ClassCreate:
			out.Functions[key] = model.FunctionSnapshot{Name: m.Functions[key].Name} // absent before the deploy
		case row.Classification == model.ClassDelete && (!seen || !fs.Exists):
			if bf, ok := base.Functions[key]; ok {
				out.Functions[key] = bf // already deleted: its name comes from the baseline
			}
		case row.BlueVersion != "" && seen && fs.Exists && !servesOnly(fs, row.BlueVersion):
			blue, err := r.blueView(key, fs.Name, row.BlueVersion)
			if err != nil {
				return model.Snapshot{}, err
			}
			fs.Published, fs.PublishedCodeSHA256, fs.AliasRouting = blue.Published, blue.PublishedCodeSHA256, blue.AliasRouting
			out.Functions[key] = fs
		}
	}
	return out, nil
}

// servesOnly reports whether the alias of the snapshot serves only version v.
func servesOnly(fs model.FunctionSnapshot, v string) bool {
	w, ok := fs.AliasRouting[v]
	return ok && w == 1 && len(fs.AliasRouting) == 1
}

// blueView reads the function as if its alias still served the version it had before the deploy: the
// real alias is read by L1 and its version replaced by the blue one. A published version is immutable,
// so what L1 reads from it is what the function was.
func (r *runner) blueView(key, name, blue string) (model.FunctionSnapshot, error) {
	snap, err := observe.Observe(r.ctx, pinnedAlias{LambdaReader: r.d.Clients.reader(), name: name, version: blue}, r.in.Alias, []observe.Target{{Key: key, Name: name}})
	if err != nil {
		return model.FunctionSnapshot{}, fmt.Errorf("resume: read the version %s of %q (the alias before the deploy): %w", blue, name, err)
	}
	return snap.Functions[key], nil
}

// pinnedAlias is a reader that answers GetAlias of one function with the alias at a fixed version,
// everything else as it is.
type pinnedAlias struct {
	awsapi.LambdaReader
	name, version string
}

func (p pinnedAlias) GetAlias(ctx context.Context, in *lambda.GetAliasInput, opts ...func(*lambda.Options)) (*lambda.GetAliasOutput, error) {
	out, err := p.LambdaReader.GetAlias(ctx, in, opts...)
	if err != nil || aws.ToString(in.FunctionName) != p.name {
		return out, err
	}
	cp := *out
	cp.FunctionVersion, cp.RoutingConfig = aws.String(p.version), nil
	return &cp, nil
}

// functionKeyOf is the function key of a FUNCTION row (OP#<id>#FUNCTION#<key>).
func functionKeyOf(sk, opID string) string {
	return sk[len(model.FunctionSK(opID, "")):]
}

// resumeDrift re-checks, against the baseline (L3), what the operation did not touch. The state before the deploy (pre) equals the
// baseline in everything the operation changes inside a version, so any difference there is somebody else's change, made between the
// block and the resume: it is blocked as DRIFT, never adopted by finishing the deploy. What the ledger shows the operation touched is
// left out: the fields outside the version (tags, async invoke; concurrency is info, never drift) of a function with an UPDATE_UNPUBLISHED_FIELD row, the
// alias of a function with an UPDATE_ALIAS row, and the functions the plan creates or deletes. The error names function and field, never a value.
func resumeDrift(base, pre model.Snapshot, rows map[string]model.FunctionRow, steps []model.Step, m model.Manifest) error {
	touched := func(key string, kind model.StepKind) bool {
		for _, st := range steps {
			if st.Kind == kind && st.Function == m.Functions[key].Name {
				return true
			}
		}
		return false
	}
	var found []string
	for _, d := range planner.DetectDrift(&base, pre).Drifts {
		switch rows[d.Function].Classification {
		case model.ClassCreate, model.ClassDelete:
			continue
		}
		outside := strings.HasPrefix(d.Field, "asyncInvoke") || strings.HasPrefix(d.Field, "tags")
		switch {
		case outside && touched(d.Function, model.StepUpdateUnpublishedField):
			continue
		case strings.HasPrefix(d.Field, "alias") && touched(d.Function, model.StepUpdateAlias):
			continue
		}
		found = append(found, d.Function+"."+d.Field)
	}
	if len(found) > 0 {
		return fmt.Errorf("%w: %d field(s) changed outside draft-deploy since the last good state: %s. Resume does not adopt a drift: "+
			"use `adopt` with a reason, or run the deploy with --adopt-drift --reason", alias.ErrAliasDrift, len(found), strings.Join(found, ", "))
	}
	return nil
}
