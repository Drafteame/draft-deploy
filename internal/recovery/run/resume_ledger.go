package run

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"runtime"
	"sync"
	"sync/atomic"

	"github.com/Drafteame/draft-deploy/internal/recovery/engine"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/observe"
	lambdasteps "github.com/Drafteame/draft-deploy/internal/recovery/steps/lambda"
)

// resolvePending closes the ledger step a cut process left INTENT or UNKNOWN, by reading AWS. It
// reports whether there was one.
//
// The engine of the Kit closes it (engine.Resolve: CONFIRMED when AWS has the change, FAILED with
// ErrNotApplied when it does not, untouched when AWS cannot say): R2's TAKEOVER row, written after the
// pending step, is not a step for the engine (X1), so the pending row is still the last one it knows.
// The Kit is rebuilt afterwards (Resume), so its steps start from the ledger as it is now; a step closed
// FAILED is retried by the first step that runs (retryRunner).
//
// What reads AWS depends on the kind (CONTRACTS, "Obligaciones de G1/R3/R4"):
//
//   - CREATE_FUNCTION: X5's strict verifier (VerifyCreate), never X2's lenient one.
//   - UPDATE_CODE, UPDATE_PUBLISHED_CONFIG, PUBLISH_VERSION: the verifier of X3, found by the step's
//     kind, function (STEP.function, contract-14) and canonical Desired: the plan is asked what each of
//     its steps would write.
//   - UPDATE_UNPUBLISHED_FIELD: the verifier of the matching X4 spec (same function and Desired); with
//     none, the plan no longer needs the field (AWS already has it) and the step is confirmed.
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
	if len(pending) == 0 {
		return false, nil
	}
	// contract-15: at most one pending step per lane (a lane is Step.function, "" is the global lane), and a global
	// one only alone. Two in the same lane, or a global with a lane step open, is a ledger a cut cannot leave.
	if err := checkPendingLanes(pending); err != nil {
		return true, r.blockAt(model.BlockManualIntervention, stepSeq(pending[1]), err)
	}
	// Each lane is resolved by its own Step.function with the engine of the lanes (LastOf / Open), in a bounded pool:
	// every X2 alias verify has a settle wait, so resolving C rows one by one would cost minutes.
	out := make([]*laneBlock, len(pending))
	died := boundedEach(r.resolveConcurrency(), len(pending), func(i int) { out[i] = r.resolveLane(s, pending[i]) })
	for i := range pending { // pending is in seq order: the lowest open step names the block, once, after the join
		switch {
		case out[i] != nil:
			return true, r.blockAt(out[i].reason, out[i].seq, out[i].err)
		case died[i] != nil:
			return true, r.blockAt(model.BlockManualIntervention, stepSeq(pending[i]), died[i])
		}
	}
	return true, nil
}

// laneBlock is why a lane could not be resolved.
type laneBlock struct {
	reason model.BlockReason
	seq    int64
	err    error
}

// resolveConcurrency bounds the pool that resolves the pending steps: the Input.Concurrency of the run (the same
// --concurrency / rollout.concurrency the deploy used), DefaultConcurrency when it was not set.
func (r *runner) resolveConcurrency() int {
	if n := r.in.Concurrency; n > 0 {
		return min(n, MaxConcurrency)
	}
	return DefaultConcurrency
}

// checkPendingLanes is the block rule of contract-15 for resume: distinct lanes, and the global lane only alone.
func checkPendingLanes(pending []model.Step) error {
	seen := map[string]bool{}
	for _, p := range pending {
		if seen[p.Function] {
			return fmt.Errorf("resume: %d steps are pending (INTENT or UNKNOWN) and two are in the same lane (%q): the ledger is not one a cut can leave", len(pending), p.Function)
		}
		seen[p.Function] = true
	}
	if len(pending) > 1 && seen[""] {
		return fmt.Errorf("resume: %d steps are pending and one is global (no function): the ledger is not one a cut can leave", len(pending))
	}
	return nil
}

// resolveLane closes the pending step p of its lane; nil when it is closed (CONFIRMED, or FAILED to run again).
func (r *runner) resolveLane(s *Session, p model.Step) *laneBlock {
	seq := stepSeq(p)
	verify, fn, err := r.verifierFor(s, p)
	if err != nil {
		return &laneBlock{model.BlockManualIntervention, seq, err}
	}
	// Resolve closes the last step of the lane: it must be the pending one.
	if last, ok := s.Kit.Engine.LastOf(p.Function); !ok || last.SK != p.SK {
		return &laneBlock{model.BlockManualIntervention, seq, fmt.Errorf("resume: the pending step %d is not the last step of its lane", seq)}
	}
	_, err = s.Kit.Engine.Resolve(r.ctx, engine.ResolveSpec{Function: fn, Verify: verify})
	var failed *engine.StepFailedError
	switch {
	case err == nil:
		return nil
	case errors.As(err, &failed) && errors.Is(err, engine.ErrNotApplied):
		return nil // closed FAILED: the step runs again, as a new one
	}
	reason := blockReasonOf(err)
	var un *engine.UnknownError
	if errors.As(err, &un) || errors.Is(err, engine.ErrIndeterminate) {
		reason = model.BlockAWSResultUnknown
	}
	return &laneBlock{reason, seq, err}
}

// errWorkerDied: a resolve worker ended without finishing (panic or Goexit): the step is never read as closed.
var errWorkerDied = errors.New("resume: a resolve worker ended without finishing")

// boundedEach runs fn(0..n-1) with at most `workers` at a time and waits for all. A worker that does not return
// (panic: recovered into an error; runtime.Goexit, the process-kill of the cut tests: the caller goes with it after
// the join) is reported at its index.
func boundedEach(workers, n int, fn func(i int)) []error {
	if workers < 1 {
		workers = 1
	}
	died := make([]error, n)
	var exited atomic.Bool
	var wg sync.WaitGroup
	sem := make(chan struct{}, workers)
	for i := range n {
		sem <- struct{}{}
		wg.Add(1)
		go func() {
			finished := false
			defer func() {
				if rec := recover(); rec != nil {
					died[i] = fmt.Errorf("%w: %v", errWorkerDied, rec)
				} else if !finished {
					died[i] = errWorkerDied
					exited.Store(true)
				}
				<-sem
				wg.Done()
			}()
			fn(i)
			finished = true
		}()
	}
	wg.Wait()
	if exited.Load() {
		runtime.Goexit()
	}
	return died
}

// supersede closes a step FAILED without reading AWS (see resolvePending).
func supersede(context.Context) (bool, string, error) { return false, "", nil }

// verifierFor builds the VerifyFunc of a pending row and the function it is about. The function is the
// one the row names (STEP.function, contract-14), never one read out of Desired; the rows of the
// operation were checked by requireStepFunctions, so a function kind has it here.
func (r *runner) verifierFor(s *Session, p model.Step) (engine.VerifyFunc, string, error) {
	if stepNeedsFunction(p.Kind) && p.Function == "" {
		return nil, "", fmt.Errorf("resume: the pending %s names no function (STEP.function is empty): it cannot be resolved", p.Kind)
	}
	switch p.Kind {
	case model.StepPreflight, model.StepValidateStage, model.StepValidateService,
		model.StepEnsureIAM, model.StepReconcileHTTPAPI, model.StepSyncTriggers:
		return supersede, p.Function, nil
	case model.StepSyncSecrets:
		// The plan has the step (SecretsDesired.ForceStep puts it there for an operation that synced): its Verify reads
		// the secret and confirms a step whose write landed before the cut. Without it nothing can be said.
		for _, ps := range s.Plan.Steps {
			if ps.Kind == model.StepSyncSecrets && ps.Spec.Secrets != nil && s.Kit.Secrets != nil {
				return s.Kit.Secrets.Verify(*ps.Spec.Secrets), p.Function, nil
			}
		}
		return nil, "", fmt.Errorf("resume: the pending SYNC_SECRETS is not in the plan (the service declares no secrets, or the operation has no secretsSyncName), so it cannot be verified")
	case model.StepCreateFunction:
		for _, ps := range s.Plan.Steps {
			if ps.Kind == model.StepCreateFunction && ps.Spec.Create != nil && ps.Spec.Create.Name == p.Function {
				return s.Kit.Lifecycle.VerifyCreate(*ps.Spec.Create), p.Function, nil
			}
		}
		return nil, "", fmt.Errorf("resume: the pending CREATE_FUNCTION of %q is not in the plan, so it cannot be verified", p.Function)
	case model.StepDeleteFunction:
		return s.Kit.Lifecycle.VerifyDelete(p.Function), p.Function, nil
	case model.StepUpdateAlias:
		return r.aliasVerifier(s, p)
	case model.StepUpdateUnpublishedField:
		for _, ps := range s.Plan.Steps {
			for _, sp := range ps.Spec.Runtime {
				if sp.Function == p.Function && sp.Desired == p.Desired {
					return sp.Verify, p.Function, nil
				}
			}
		}
		// The plan no longer asks for it: AWS already has the field the step wanted.
		return func(context.Context) (bool, string, error) { return true, "", nil }, p.Function, nil
	case model.StepUpdateCode, model.StepUpdatePublishedConfig, model.StepPublishVersion:
		specs, err := r.probeSpecs(s, stepSeq(p))
		if err != nil {
			return nil, "", err
		}
		for _, sp := range specs {
			if sp.Kind == p.Kind && sp.Function == p.Function && sp.Desired == p.Desired {
				return sp.Verify, p.Function, nil
			}
		}
		return nil, "", fmt.Errorf("resume: the pending %s of %q is not any step of the plan, so it cannot be verified", p.Kind, p.Function)
	}
	return nil, "", fmt.Errorf("resume: a pending %s step cannot be resumed", p.Kind)
}

// stepNeedsFunction says whether the rows of a kind name the function they touch (CONTRACTS, "Step function").
// The others are global (ENSURE_IAM, RECONCILE_HTTP_API) or not steps of a deploy (TAKEOVER, ADOPT).
func stepNeedsFunction(k model.StepKind) bool {
	switch k {
	case model.StepCreateFunction, model.StepUpdateCode, model.StepUpdatePublishedConfig, model.StepPublishVersion,
		model.StepUpdateUnpublishedField, model.StepPreflight, model.StepUpdateAlias, model.StepValidateStage,
		model.StepValidateService, model.StepSyncTriggers, model.StepDeleteFunction:
		return true
	}
	return false
}

// requireStepFunctions refuses a ledger with a row of a function kind that does not name its function (a row
// written before contract-14, or by a writer that left it out): R3 attributes steps to functions only through
// STEP.function and never derives it from Desired, so it cannot go on. It returns the first such row.
func requireStepFunctions(steps []model.Step) error {
	for _, st := range steps {
		if stepNeedsFunction(st.Kind) && st.Function == "" {
			return &StepWithoutFunctionError{Step: stepSeq(st), Kind: st.Kind}
		}
	}
	return nil
}

// StepWithoutFunctionError: a ledger row of a function kind has an empty STEP.function.
type StepWithoutFunctionError struct {
	Step int64
	Kind model.StepKind
}

func (e *StepWithoutFunctionError) Error() string {
	return fmt.Sprintf("run: step %d (%s) of the ledger does not name the function it touches (STEP.function is empty), "+
		"so resume cannot tell which function it belongs to. Use `rollback`, or `adopt` after checking AWS", e.Step, e.Kind)
}

// aliasVerifier reads the alias with X2's verifier, for the routing the pending UPDATE_ALIAS asked.
func (r *runner) aliasVerifier(s *Session, p model.Step) (engine.VerifyFunc, string, error) {
	var d struct {
		Blue         string `json:"blue"`
		Function     string `json:"function"`
		GreenPercent int    `json:"greenPercent"`
		Version      string `json:"version"`
	}
	if err := json.Unmarshal([]byte(p.Desired), &d); err != nil || d.Version == "" {
		return nil, "", fmt.Errorf("resume: the pending UPDATE_ALIAS has no readable desired state")
	}
	// The function is the row's; the Desired only has to agree with it.
	if d.Function != p.Function {
		return nil, "", fmt.Errorf("resume: the pending UPDATE_ALIAS is about %q but its desired state says %q", p.Function, d.Function)
	}
	routing := map[string]float64{d.Version: 1}
	if d.GreenPercent < 100 {
		blue := float64(100-d.GreenPercent) / 100
		routing = map[string]float64{d.Blue: blue, d.Version: 1 - blue}
	}
	key := ""
	for _, f := range s.Plan.Functions {
		if f.Name == p.Function {
			key = f.Key
		}
	}
	if key == "" {
		return nil, "", fmt.Errorf("resume: the pending UPDATE_ALIAS is about %q, which is not a function of the plan", p.Function)
	}
	v := engine.NewVerifier(r.d.Clients.reader(), r.in.Alias, engine.WithGuard(r.lease.Guard), engine.WithSettle(engine.DefaultSettle, r.clk.Sleep))
	return v.UpdateAlias(observe.Target{Key: key, Name: p.Function}, routing), p.Function, nil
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
