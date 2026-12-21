package run

import (
	"context"
	"errors"
	"fmt"

	"time"

	"github.com/Drafteame/draft-deploy/internal/recovery/awsapi"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/pkgstore"
	"github.com/Drafteame/draft-deploy/internal/recovery/recover"
	"github.com/Drafteame/draft-deploy/internal/recovery/store"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry"
)

// Resume (R3, DEV-836) continues an operation that stopped half way, with the package
// it started with. It lives here and not in package recover because it needs the plan
// and the steps of G1, and run imports recover (see recover/resume.go for the part
// that does not). Everything it adds is in the files run/resume*.go; no G1 file was
// changed.
//
// The order, fixed by the SPEC ("lee lo anotado, pregunta a AWS qué quedó realmente
// aplicado y sigue desde ahí con el mismo paquete") and by CONTRACTS:
//
//  1. read STATE and the operation. FAILED is final and is refused with a clear message
//     (the retry is a new request id); a rollback is R4's (recover.CheckResume);
//  2. the commit this process runs from must be the one that created the operation
//     (Op.ReleaseSHA, recover.CheckRelease), and the package of the operation is verified (P2),
//     both BEFORE taking anything: another commit, an operation with no recorded commit or a
//     package that no longer matches its hash is refused and nothing was written;
//  3. take the turn (R2: GitHub must say the previous run ended) under deploy and
//     recovery.takeover, and start the renewal;
//  4. free the operation (BLOCKED -> RUNNING, STATE BLOCKED -> BUSY);
//  5. rebuild the plan from the state BEFORE the deploy (see resumePlan) and close the
//     step a cut left INTENT or UNKNOWN by reading AWS with X2's verifiers (PREFLIGHT,
//     VALIDATE_* and the repeatable steps are not verified: they run again);
//  6. run the rest of the plan with G1-B's executor (resume-aware: see executeResume),
//     then prune, the new baseline and the close of S5, which releases the lease.
//
// A step that follows a FAILED row (the one resolvePending closed, or a failed preflight that blocked the operation) is
// the explicit retry of it and carries Spec.AfterFailed (retryRunner). The alias controller (X6) takes the engine and has no
// such flag: a PREFLIGHT, VALIDATE_STAGE or VALIDATE_SERVICE that runs first behind a FAILED row of the same kind is let through
// by engine.AllowAfterFailed (spent once, resume only). An UPDATE_ALIAS that would have to run first behind a FAILED row is
// still refused by the gate and the operation BLOCKS (CHECK_FAILED): it has effect, so it gets no exception.
//
// The Report is always filled; the error is nil only when the operation closed
// SUCCEEDED. An interrupted onboarding (CH-04.10) takes the same turn and is finished by
// resumeOnboarding.
type ResumeInput struct {
	// Input carries the same policy a deploy gets (alias, strategy, healthcheck, rollout,
	// IAM, HTTP API, owner, release). PackageHash is ignored: the operation names its own.
	// RequestID, when set, resolves the operation through its REQUEST row instead of STATE
	// (it is how a FAILED operation is found, and refused).
	Input
	// Repo is the GitHub repository (owner/name) that holds the run of the lease.
	Repo   string
	GitHub awsapi.GitHub
	// CheckoutSHA is the commit this process runs from (GITHUB_SHA). Resume refuses, before writing anything, an operation
	// whose Op.ReleaseSHA is another commit or empty (recover.CheckRelease).
	CheckoutSHA string
	// PollEvery and WaitMax bound the wait for a canceled previous run to end (zero: the
	// defaults of recover).
	PollEvery, WaitMax time.Duration
}

func (in ResumeInput) validate(d Deps) error {
	switch {
	case in.Service == "" || in.Stage == "" || in.Account == "" || in.Region == "":
		return fmt.Errorf("%w: service, stage, account and region are required", ErrInvalidInput)
	case in.Owner.Name == "" || in.Owner.RunID == "":
		return fmt.Errorf("%w: a lease owner is required (store.NewOwner)", ErrInvalidInput)
	case !recover.ValidRepo(in.Repo) || in.GitHub == nil:
		return fmt.Errorf("%w: resume takes the turn through GitHub: a repository (owner/name) and a GitHub client are required", ErrInvalidInput)
	case d.Store == nil || d.Packages == nil || d.Baseline == nil || d.Bucket == "":
		return fmt.Errorf("%w: store, package store, baseline and bucket are required", ErrInvalidInput)
	}
	return nil
}

// Resume runs R3. See ResumeInput.
func Resume(ctx context.Context, d Deps, in ResumeInput) (rep Report, err error) {
	traceID := telemetry.TraceID(ctx)
	s, res, err := resume(ctx, d, in)
	if s != nil {
		defer func() { s.Finish(err) }()
		if id := telemetry.TraceID(s.Ctx); id != "" {
			traceID = id
		}
	}
	if res != nil && res.Status == model.OpAdopted {
		// The interrupted onboarding was finished: OP#op-0 ADOPTED, generation 1. The package of the
		// request was NOT deployed (the deploy never started), so the exit code says so.
		return Report{SchemaVersion: 1, Result: string(model.OpAdopted), OperationID: res.OpID, TraceID: traceID,
			ClosedGeneration: res.ClosedGeneration, ExitCode: ExitNotDeployed, Warnings: res.Warnings, Measurements: res.Measurements}, err
	}
	return reportOfResumeError(err, res, traceID), err
}

// reportOfResumeError adds to reportOfError the refusals and the busy answers that only
// resume produces.
func reportOfResumeError(err error, res *Result, traceID string) Report {
	var refusal *recover.ResumeRefusalError
	switch {
	case errors.As(err, &refusal) && errors.Is(refusal, recover.ErrResumeOfFailedOp):
		return Report{SchemaVersion: 1, Result: string(model.OpFailed), FailReason: string(refusal.FailReason), FailedStep: refusal.FailedStep,
			OperationID: refusal.OpID, TraceID: traceID, ExitCode: ExitFailed}
	case errors.Is(err, recover.ErrLeaseNotExpired), errors.Is(err, recover.ErrRunStillActive), errors.Is(err, recover.ErrCannotConfirm),
		errors.Is(err, recover.ErrTakeoverConflict), errors.Is(err, recover.ErrTakeoverOwnRun):
		return Report{SchemaVersion: 1, Result: "BUSY", TraceID: traceID, ExitCode: ExitBusy}
	}
	return reportOfError(err, res, traceID)
}

// resume is Resume without the Report.
func resume(ctx context.Context, d Deps, in ResumeInput) (*Session, *Result, error) {
	if err := in.validate(d); err != nil {
		return nil, nil, err
	}
	if in.Alias == "" {
		in.Alias = "live"
	}
	pk := model.PartitionKey(in.Account, in.Region, in.Service, in.Stage)
	state, err := d.Store.GetState(ctx, pk)
	switch {
	case errors.Is(err, store.ErrNotFound):
		return nil, nil, fmt.Errorf("%w: the service has no STATE (nothing was ever deployed)", recover.ErrNothingToResume)
	case err != nil:
		return nil, nil, fmt.Errorf("resume: read STATE: %w", err)
	}
	onboarding, err := recover.IsInterruptedOnboarding(ctx, d.Store, state)
	if err != nil {
		return nil, nil, err
	}
	if onboarding {
		// There is no OP to compare with, but the OP#op-0 this resume creates records the commit of THIS process: it must be a valid one
		// (store.ValidateReleaseSHA) before anything is written or any AWS call is made, or the closing write would refuse it late, after
		// the alias, the baseline and the move of STATE.
		if err := store.ValidateReleaseSHA(in.CheckoutSHA); err != nil {
			return nil, nil, fmt.Errorf("%w: resume of an interrupted onboarding needs GITHUB_SHA (the commit of this process): %w", ErrInvalidInput, err)
		}
		in.ReleaseSHA = in.CheckoutSHA
		return resumeOnboarding(ctx, d, in, state, pk)
	}
	opID, err := resolveResumeOp(ctx, d, in, state, pk)
	if err != nil {
		return nil, nil, err
	}
	if opID == "" {
		return nil, nil, recover.CheckResume(state, model.Op{}) // a free service: nothing to resume
	}
	op, err := d.Store.GetOp(ctx, pk, opID)
	if err != nil {
		return nil, nil, fmt.Errorf("resume: read operation %s: %w", opID, err)
	}
	if opID != state.ActiveOperationID {
		return nil, nil, fmt.Errorf("%w: the request belongs to %s but the service is held by %q", recover.ErrNothingToResume, opID, state.ActiveOperationID)
	}
	if err := recover.CheckResume(state, op); err != nil {
		return nil, nil, err
	}
	// The release commit comes BEFORE anything else is read or written: no FUNCTION rows read, no package verified (S3), no lease
	// taken, no row written. The policy resume applies (IAM, HTTP API, healthchecks, rollout flags) comes from this checkout over
	// the package the operation pinned, so a checkout that is not the one that created the operation must not touch it
	// (CONTRACTS, "Op release SHA"). The interrupted onboarding has no OP, so it returned above and is outside this rule.
	if err := recover.CheckRelease(op, in.CheckoutSHA); err != nil {
		return nil, nil, err
	}

	// An operation that never wrote its FUNCTION rows stopped before its plan was complete (G1-A blocks a drift, an unsupported change
	// or a failed check before writing them): there is nothing to continue, and resuming it would plan from AWS as it is now, so
	// it would adopt what caused the block. Refused, keeping the block reason.
	if rows, ferr := d.Store.ListFunctions(ctx, pk, opID); ferr != nil {
		return nil, nil, fmt.Errorf("resume: read the FUNCTION rows: %w", ferr)
	} else if len(rows) == 0 {
		return nil, nil, recover.RefuseNoPlan(opID, op)
	}

	// 2. The package of the operation, verified before anything is taken.
	hash, err := recover.PackageHashOf(op.PackageRef)
	if err != nil {
		return nil, nil, err
	}
	pkg, err := d.Packages.Verify(ctx, in.Service, in.Stage, in.Account, in.Region, hash)
	if err != nil {
		return nil, nil, &PackageError{Reason: packageReason(err), Cause: err}
	}
	if want := d.Packages.URI(pkg.ManifestKey); op.PackageRef != want {
		return nil, nil, &PackageError{Reason: model.BlockArtifactUnavailable, Cause: fmt.Errorf("%w: the operation points at %s, the verified package is %s", pkgstore.ErrManifestTampered, op.PackageRef, want)}
	}
	in.PackageHash = hash
	return resumeOp(ctx, d, in, state, op, pk, pkg)
}

// resolveResumeOp is the operation to resume: the one STATE says, or the one the request
// id says. A request that belongs to a final operation is refused here (FAILED with its
// own message): STATE no longer points at it.
func resolveResumeOp(ctx context.Context, d Deps, in ResumeInput, state model.State, pk string) (string, error) {
	hash := store.RequestHash(in.RequestID)
	if hash == "" {
		return state.ActiveOperationID, nil
	}
	res, err := d.Store.ResolveRequest(ctx, pk, hash)
	if err != nil {
		return "", fmt.Errorf("resume: resolve request: %w", err)
	}
	switch res.Class {
	case store.RequestFailed, store.RequestDone:
		return "", recover.RefuseFinalOp(res.OperationID, res.Op)
	case store.RequestInProgress, store.RequestResume:
		return res.OperationID, nil
	case store.RequestNew, store.RequestOrphan:
		return "", fmt.Errorf("%w: the request id has no operation (the deploy never started: run it again)", recover.ErrNothingToResume)
	}
	return "", fmt.Errorf("%w: the request resolved to an unknown class %d", ErrInvalidInput, res.Class)
}

// resumeOp is the part of Resume that holds the lease.
func resumeOp(ctx context.Context, d Deps, in ResumeInput, state model.State, op model.Op, pk string, pkg *pkgstore.VerifiedPackage) (sess *Session, res *Result, err error) {
	opID := state.ActiveOperationID
	clk := storeClock{s: d.Store, sleep: d.Sleep}
	rctx, endRun := telemetry.StartRun(ctx, telemetry.RunInfo{
		Command: telemetry.CommandResume, Service: in.Service, Stage: in.Stage, ReleaseID: in.ReleaseID, RunAttempt: in.RunAttempt,
		OpID: opID, OpKind: op.Kind, Direction: op.Direction, Resolution: telemetry.ResolutionResume,
	}, op.TraceParent)
	wctx, cancel := context.WithCancelCause(rctx)
	d = d.withReadCache() // one read cache per deploy (see readcache)
	r := &runner{clk: clk, d: d, in: in.Input, pk: pk, expected: d.Packages.URI(pkg.ManifestKey), ctx: wctx, rctx: rctx, cancel: cancel, opID: opID}
	s := &Session{Ctx: wctx, PK: pk, cancel: cancel, endRun: endRun, r: r, Op: op, State: state, Package: pkg, Manifest: pkg.Manifest}
	// A resume has no --allow-iam-removal: the authorization is the one the deploy wrote in the OP before its first step.
	if op.IAMRemovalReason != "" {
		r.in.AllowIAMRemoval, r.in.IAMReason = true, op.IAMRemovalReason
	}
	// Same for --allow-route-removal: the OP holds the authorization when the deploy found routes to remove.
	r.in = withRecordedRouteRemoval(r.in, op)
	// The same for the secrets sync: the OP says the operation synced the secret, so the plan keeps the SYNC_SECRETS step
	// even when the write already landed and the preflight of this process finds nothing to change.
	if op.SecretsSyncName != "" && r.in.Secrets != nil && r.in.Secrets.Name == op.SecretsSyncName {
		sd := *r.in.Secrets
		sd.ForceStep = true
		r.in.Secrets = &sd
	}
	executed := false
	defer func() {
		if err != nil && !executed {
			telemetry.FinishRun(rctx, resumeOutcomeOf(err))
			if r.renewer != nil {
				r.renewer.Stop()
			}
		}
	}()

	// 3. The turn.
	take, err := recover.ResumeTakeover(wctx, d.Store, in.GitHub, recover.TakeoverInput{
		PK: pk, Repo: in.Repo, Owner: in.Owner, PollEvery: in.PollEvery, WaitMax: in.WaitMax, Sleep: d.Sleep,
	}, false)
	if err != nil {
		return s, nil, err
	}
	r.lease, s.Lease = take.Lease, take.Lease
	r.renewer = startRenewer(r.ctx, take.Lease, d.renewClock(), cancel)
	s.renewer = r.renewer
	telemetry.UpdateRun(rctx, telemetry.RunInfo{LeaseEpoch: take.Lease.Epoch})

	// 4. Free the operation.
	if state, err = d.Store.GetState(wctx, pk); err != nil {
		return s, nil, fmt.Errorf("resume: read STATE after the takeover: %w", err)
	}
	s.State = state
	if op, err = r.unblock(wctx, state); err != nil {
		return s, nil, err
	}
	s.Op = op

	// 5. The plan from the state before the deploy, and the step a cut left pending.
	if err = r.resumePlan(s); err != nil {
		return s, nil, err
	}
	pending, err := r.resolvePending(s)
	if err != nil {
		return s, nil, err
	}
	// The engine of the Kit read the ledger before the pending step was closed: it gets a fresh one.
	if pending {
		if err = r.rebuildKit(s); err != nil {
			return s, nil, err
		}
	}
	telemetry.UpdateRun(rctx, telemetry.RunInfo{FunctionsCount: int64(len(s.Plan.Functions)), StepsCount: int64(len(s.Plan.Steps))})

	// 6. The rest of the plan.
	if op, err = d.Store.GetOp(wctx, pk, opID); err != nil {
		return s, nil, fmt.Errorf("resume: read OP: %w", err)
	}
	s.Op = op
	executed = true
	res, err = newExecutor(s).executeResume()
	return s, res, err
}

// resumeOutcomeOf is deploy.outcome of a resume that ended before executing.
func resumeOutcomeOf(err error) telemetry.RunResult {
	if errors.Is(err, recover.ErrLeaseNotExpired) || errors.Is(err, recover.ErrRunStillActive) || errors.Is(err, recover.ErrCannotConfirm) ||
		errors.Is(err, recover.ErrTakeoverConflict) || errors.Is(err, recover.ErrTakeoverOwnRun) {
		return telemetry.RunResult{Outcome: telemetry.OutcomeBusy}
	}
	return outcomeOf(err)
}

// unblock frees the operation after the takeover: OP BLOCKED/PENDING/RUNNING -> RUNNING with
// the block's reason and step removed, and STATE BLOCKED -> BUSY, in one fenced transaction. A
// process that died (STATE already BUSY) only needs the OP. The write is conditional on the
// revision just read, so another writer is refused.
func (r *runner) unblock(ctx context.Context, state model.State) (model.Op, error) {
	op, err := r.d.Store.GetOp(ctx, r.pk, r.opID)
	if err != nil {
		return model.Op{}, fmt.Errorf("resume: read OP: %w", err)
	}
	if op.Status.IsFinal() || op.Direction != model.DirectionForward {
		return model.Op{}, fmt.Errorf("%w: operation %s is %s (%s)", recover.ErrNothingToResume, r.opID, op.Status, op.Direction)
	}
	opw := store.UpdateRow(model.Key{PK: r.pk, SK: model.OpSK(r.opID)}, op.Revision, []store.Change{
		store.Set("status", model.OpRunning), store.Remove("blockReason"), store.Remove("blockedStep"), store.Remove("blockedAt"),
	}, store.Eq("direction", model.DirectionForward), store.Or(store.Eq("status", model.OpPending), store.Eq("status", model.OpRunning), store.Eq("status", model.OpBlocked)))
	info, err := retryWrite(ctx, r.clk, func() (store.WriteInfo, error) {
		if state.Availability == model.AvailabilityBlocked {
			return r.lease.TransactStateInfo(ctx, []store.Change{store.Set("availability", model.AvailabilityBusy)},
				[]store.Cond{store.Eq("availability", model.AvailabilityBlocked), store.Eq("activeOperationId", r.opID)}, opw)
		}
		return r.lease.TransactInfo(ctx, opw)
	})
	telemetry.Annotate(ctx, dbInfo(info, err))
	if err != nil {
		return model.Op{}, fmt.Errorf("resume: free the operation: %w", err)
	}
	return r.d.Store.GetOp(ctx, r.pk, r.opID)
}

// blockAt is runner.block with the ledger step the block names (AWS_RESULT_UNKNOWN names the step
// that could not be resolved).
func (r *runner) blockAt(reason model.BlockReason, step int64, cause error) error {
	if r.ctx.Err() != nil || errors.Is(cause, context.Canceled) {
		return cause
	}
	bctx, cancel := context.WithTimeout(context.WithoutCancel(r.ctx), blockTimeout)
	defer cancel()
	if berr := recover.Block(bctx, r.d.Store, r.lease, recover.BlockInput{OpID: r.opID, Reason: reason, Step: step, Detail: blockDetailOf(cause)}); berr != nil {
		return errors.Join(cause, fmt.Errorf("run: could not write the block: %w", berr))
	}
	telemetry.Event(r.rctx, telemetry.EventBlocked)
	return &BlockedError{OpID: r.opID, Reason: reason, Cause: cause}
}

// withRecordedRouteRemoval gives a resumed deploy the --allow-route-removal authorization the OP holds (the deploy wrote it
// before its first step when the reimport had routes to remove), so the guard of RECONCILE_HTTP_API does not refuse them.
func withRecordedRouteRemoval(in Input, op model.Op) Input {
	if op.RouteRemovalReason == "" || in.HTTPAPI == nil {
		return in
	}
	withRemoval := *in.HTTPAPI
	withRemoval.Desired.AllowRouteRemoval = true
	in.HTTPAPI = &withRemoval
	in.RouteRemovalReason = op.RouteRemovalReason
	return in
}
