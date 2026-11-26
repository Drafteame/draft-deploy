package run

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/Drafteame/draft-deploy/internal/recovery/engine"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/observe"
	lambdasteps "github.com/Drafteame/draft-deploy/internal/recovery/steps/lambda"
)

// resolvePending closes the ledger step a cut process left INTENT or UNKNOWN, by reading AWS. It
// reports whether there was one.
//
// The engine of the Kit cannot do it: after R2's takeover the last row of the ledger is the TAKEOVER
// step, so engine.Resolve (which resolves the LAST row) would find nothing, and the pending row
// would stay INTENT for ever. A temporary engine over a ledger that ends at the pending row closes
// it (engine.Resolve: CONFIRMED when AWS has the change, FAILED with ErrNotApplied when it does not,
// untouched when AWS cannot say); the real engine reads the ledger afterwards.
//
// What reads AWS depends on the kind (CONTRACTS, "Obligaciones de G1/R3/R4"):
//
//   - CREATE_FUNCTION: X5's strict verifier (VerifyCreate), never X2's lenient one.
//   - UPDATE_CODE, UPDATE_PUBLISHED_CONFIG, PUBLISH_VERSION: the verifier of X3, found by the step's
//     own canonical Desired (the ledger has no function column, so the plan is asked what each of
//     its steps would write).
//   - UPDATE_UNPUBLISHED_FIELD: the verifier of the matching X4 spec; with none, the plan no longer
//     needs the field (AWS already has it) and the step is confirmed.
//   - UPDATE_ALIAS: X2's alias verifier (lease Guard, double photo, settle wait), with the routing the
//     step asked for. DELETE_FUNCTION: X5's.
//   - PREFLIGHT, VALIDATE_STAGE, VALIDATE_SERVICE and the repeatable steps (ENSURE_IAM,
//     RECONCILE_HTTP_API, SYNC_TRIGGERS) are NOT verified: they are closed FAILED, which here means
//     "superseded, it runs again", never "AWS refused". A validation is a decision, not a fact AWS
//     can confirm, and nobody synthesizes a passed healthcheck.
//
// When AWS cannot say (a function updating, a photo that moved) the step stays as it was and the
// operation BLOCKS with AWS_RESULT_UNKNOWN naming it: resume can be run again.
func (r *runner) resolvePending(s *Session) (bool, error) {
	steps, err := r.d.Store.ListSteps(r.ctx, r.pk, r.opID)
	if err != nil {
		return false, fmt.Errorf("resume: read the ledger: %w", err)
	}
	var pending []model.Step
	for _, st := range steps {
		if st.Status == model.StepIntent || st.Status == model.StepUnknown {
			pending = append(pending, st)
		}
	}
	switch len(pending) {
	case 0:
		return false, nil
	case 1:
	default:
		return true, r.blockAt(model.BlockManualIntervention, stepSeq(pending[1]), fmt.Errorf("resume: %d steps are pending (INTENT or UNKNOWN): the ledger is not one a cut can leave", len(pending)))
	}
	p := pending[0]
	seq := stepSeq(p)
	verify, fn, err := r.verifierFor(s, p)
	if err != nil {
		return true, r.blockAt(model.BlockManualIntervention, seq, err)
	}
	eng, err := engine.New(r.ctx, engine.Config{PK: r.pk, OpID: r.opID, ExecutionID: r.in.Owner.Name, Lease: r.lease, Steps: ledgerUpTo{src: r.d.Store, max: seq}, Clock: r.clk})
	if err != nil {
		return true, err
	}
	_, err = eng.Resolve(r.ctx, engine.ResolveSpec{Function: fn, Verify: verify})
	var failed *engine.StepFailedError
	switch {
	case err == nil:
		return true, nil
	case errors.As(err, &failed) && errors.Is(err, engine.ErrNotApplied):
		return true, nil // closed FAILED: the step runs again, as a new one
	}
	reason := blockReasonOf(err)
	var un *engine.UnknownError
	if errors.As(err, &un) || errors.Is(err, engine.ErrIndeterminate) {
		reason = model.BlockAWSResultUnknown
	}
	return true, r.blockAt(reason, seq, err)
}

// ledgerUpTo is a view of the ledger that ends at step max.
type ledgerUpTo struct {
	src interface {
		ListSteps(ctx context.Context, pk, opID string) ([]model.Step, error)
	}
	max int64
}

func (l ledgerUpTo) ListSteps(ctx context.Context, pk, opID string) ([]model.Step, error) {
	all, err := l.src.ListSteps(ctx, pk, opID)
	if err != nil {
		return nil, err
	}
	var out []model.Step
	for _, st := range all {
		if stepSeq(st) <= l.max {
			out = append(out, st)
		}
	}
	return out, nil
}

// supersede closes a step FAILED without reading AWS (see resolvePending).
func supersede(context.Context) (bool, string, error) { return false, "", nil }

// verifierFor builds the VerifyFunc of a pending row and the function it is about.
func (r *runner) verifierFor(s *Session, p model.Step) (engine.VerifyFunc, string, error) {
	switch p.Kind {
	case model.StepPreflight, model.StepValidateStage, model.StepValidateService,
		model.StepEnsureIAM, model.StepReconcileHTTPAPI, model.StepSyncTriggers:
		return supersede, "", nil
	case model.StepCreateFunction:
		name := desiredString(p.Desired, "function")
		for _, ps := range s.Plan.Steps {
			if ps.Kind == model.StepCreateFunction && ps.Spec.Create != nil && ps.Spec.Create.Name == name {
				return s.Kit.Lifecycle.VerifyCreate(*ps.Spec.Create), name, nil
			}
		}
		return nil, "", fmt.Errorf("resume: the pending CREATE_FUNCTION of %q is not in the plan, so it cannot be verified", name)
	case model.StepDeleteFunction:
		name := desiredString(p.Desired, "function")
		return s.Kit.Lifecycle.VerifyDelete(name), name, nil
	case model.StepUpdateAlias:
		return r.aliasVerifier(s, p)
	case model.StepUpdateUnpublishedField:
		for _, ps := range s.Plan.Steps {
			for _, sp := range ps.Spec.Runtime {
				if sp.Desired == p.Desired {
					return sp.Verify, sp.Function, nil
				}
			}
		}
		// The plan no longer asks for it: AWS already has the field the step wanted.
		return func(context.Context) (bool, string, error) { return true, "", nil }, "", nil
	case model.StepUpdateCode, model.StepUpdatePublishedConfig, model.StepPublishVersion:
		specs, err := r.probeSpecs(s, stepSeq(p))
		if err != nil {
			return nil, "", err
		}
		for _, sp := range specs {
			if sp.Kind == p.Kind && sp.Desired == p.Desired {
				return sp.Verify, sp.Function, nil
			}
		}
		return nil, "", fmt.Errorf("resume: the pending %s is not any step of the plan, so it cannot be verified", p.Kind)
	}
	return nil, "", fmt.Errorf("resume: a pending %s step cannot be resumed", p.Kind)
}

// aliasVerifier reads the alias with X2's verifier, for the routing the pending UPDATE_ALIAS asked.
func (r *runner) aliasVerifier(s *Session, p model.Step) (engine.VerifyFunc, string, error) {
	var d struct {
		Blue         string `json:"blue"`
		Function     string `json:"function"`
		GreenPercent int    `json:"greenPercent"`
		Version      string `json:"version"`
	}
	if err := json.Unmarshal([]byte(p.Desired), &d); err != nil || d.Function == "" || d.Version == "" {
		return nil, "", fmt.Errorf("resume: the pending UPDATE_ALIAS has no readable desired state")
	}
	routing := map[string]float64{d.Version: 1}
	if d.GreenPercent < 100 {
		blue := float64(100-d.GreenPercent) / 100
		routing = map[string]float64{d.Blue: blue, d.Version: 1 - blue}
	}
	key := ""
	for _, f := range s.Plan.Functions {
		if f.Name == d.Function {
			key = f.Key
		}
	}
	if key == "" {
		return nil, "", fmt.Errorf("resume: the pending UPDATE_ALIAS is about %q, which is not a function of the plan", d.Function)
	}
	v := engine.NewVerifier(r.d.Clients.reader(), r.in.Alias, engine.WithGuard(r.lease.Guard), engine.WithSettle(engine.DefaultSettle, r.clk.Sleep))
	return v.UpdateAlias(observe.Target{Key: key, Name: d.Function}, routing), d.Function, nil
}

// desiredString reads a top-level string of STEP.desired.
func desiredString(desired, field string) string {
	var m map[string]any
	if json.Unmarshal([]byte(desired), &m) != nil {
		return ""
	}
	v, _ := m[field].(string)
	return v
}

// specProbe is the Runner of an X3 step builder that records the spec it was asked to run and runs
// nothing: it gives the exact Desired and Verify of a step without calling AWS.
type specProbe struct {
	next int64
	got  *engine.Spec
}

var errProbe = errors.New("resume: probe")

func (p *specProbe) Next() int64 { return p.next }

func (p *specProbe) Run(_ context.Context, sp engine.Spec) (engine.Result, error) {
	p.got = &sp
	return engine.Result{}, errProbe
}

// probeSpecs lists what each X3 step of the plan would write (Kind, Desired) and how it is verified.
// seq is the number of the pending step: PUBLISH_VERSION writes it in the description of the version.
func (r *runner) probeSpecs(s *Session, seq int64) ([]engine.Spec, error) {
	pr := &specProbe{next: seq}
	st, err := lambdasteps.New(lambdasteps.Config{Engine: pr, Lambda: r.d.Clients.Lambda, OpID: r.opID, Guard: r.lease.Guard, Clock: r.clk})
	if err != nil {
		return nil, err
	}
	var out []engine.Spec
	for _, ps := range s.Plan.Steps {
		pr.got = nil
		switch {
		case ps.Kind == model.StepUpdateCode && ps.Spec.Code != nil:
			_, _ = st.UpdateCode(r.ctx, *ps.Spec.Code)
		case ps.Kind == model.StepUpdatePublishedConfig && ps.Spec.Settings != nil:
			_, _ = st.UpdateSettings(r.ctx, *ps.Spec.Settings)
		case ps.Kind == model.StepPublishVersion && ps.Spec.Publish != nil:
			_, _ = st.Publish(r.ctx, *ps.Spec.Publish)
		default:
			continue
		}
		if pr.got != nil {
			out = append(out, *pr.got)
		}
	}
	return out, nil
}
