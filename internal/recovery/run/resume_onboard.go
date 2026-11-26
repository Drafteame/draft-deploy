package run

import (
	"context"
	"errors"
	"fmt"

	"github.com/Drafteame/draft-deploy/internal/recovery/baseline"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/observe"
	"github.com/Drafteame/draft-deploy/internal/recovery/recover"
	"github.com/Drafteame/draft-deploy/internal/recovery/store"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry"
)

// resumeOnboarding finishes an onboarding that died after reserving the service (CONTRACTS,
// "Onboarding interrumpido", row CH-04.10 of the plan): STATE BUSY, activeOperationId=op-0,
// generation 0, and no OP#op-0.
//
// It takes the turn (R2's proof: the lease expired and GitHub says the run ended; there is no OP
// to move to RECONCILING and no step to write), then does what Onboard does after the
// reservation, each part idempotent:
//
//  1. the live alias and its version, where they are missing (ensureLive reads first);
//  2. the baseline 1: when one is already stored it is ADOPTED (read, with its hash checked), never
//     written again (baseline.Put is write-once); otherwise AWS is observed and it is written;
//  3. one transaction with the NEW fence (the owner and epoch of the takeover): OP#op-0 ONBOARD
//     ADOPTED and STATE released at generation 1 with that baseline.
//
// The functions come from the baseline when it exists and from the package (in.PackageHash,
// verified by P2) otherwise. The service is not deployed by this: its package was never applied, so
// the exit code is "not deployed" and the deploy is run again, which now takes the normal path.
func resumeOnboarding(ctx context.Context, d Deps, in ResumeInput, state model.State, pk string) (sess *Session, res *Result, err error) {
	if d.Clients.Lambda == nil {
		return nil, nil, fmt.Errorf("%w: a Lambda client is required", ErrInvalidInput)
	}
	// The functions: the existing baseline 1 names them; without one the package does.
	adopted, found, err := adoptBaseline(ctx, d, in, model.OnboardGeneration)
	if err != nil {
		return nil, nil, err
	}
	var targets []observe.Target
	switch {
	case found:
		targets = targetsFor(model.Manifest{}, &adopted.snap)
	case in.PackageHash == "":
		return nil, nil, fmt.Errorf("%w: the baseline 1 of the service was never written, so the functions to register are unknown: pass the package hash of the deploy that died", ErrInvalidInput)
	default:
		pkg, perr := d.Packages.Verify(ctx, in.Service, in.Stage, in.Account, in.Region, in.PackageHash)
		if perr != nil {
			return nil, nil, &PackageError{Reason: packageReason(perr), Cause: perr}
		}
		targets = targetsFor(pkg.Manifest, nil)
	}

	clk := storeClock{s: d.Store, sleep: d.Sleep}
	rctx, endRun := telemetry.StartRun(ctx, telemetry.RunInfo{
		Command: telemetry.CommandResume, Service: in.Service, Stage: in.Stage, ReleaseID: in.ReleaseID, RunAttempt: in.RunAttempt,
		OpID: state.ActiveOperationID, OpKind: model.OpKindOnboard, Direction: model.DirectionForward, Resolution: telemetry.ResolutionResume,
	}, "")
	wctx, cancel := context.WithCancelCause(rctx)
	r := &runner{clk: clk, d: d, in: in.Input, pk: pk, ctx: wctx, rctx: rctx, cancel: cancel, opID: state.ActiveOperationID}
	s := &Session{Ctx: wctx, PK: pk, cancel: cancel, endRun: endRun, r: r, State: state}
	defer func() {
		if err != nil {
			telemetry.FinishRun(rctx, resumeOutcomeOf(err))
			if r.renewer != nil {
				r.renewer.Stop()
			}
		}
	}()

	take, err := recover.ResumeTakeover(wctx, d.Store, in.GitHub, recover.TakeoverInput{
		PK: pk, Repo: in.Repo, Owner: in.Owner, PollEvery: in.PollEvery, WaitMax: in.WaitMax, Sleep: d.Sleep,
	}, true)
	if err != nil {
		return s, nil, err
	}
	r.lease, s.Lease = take.Lease, take.Lease
	r.renewer = startRenewer(r.ctx, take.Lease, clk, cancel)
	s.renewer = r.renewer
	telemetry.UpdateRun(rctx, telemetry.RunInfo{LeaseEpoch: take.Lease.Epoch})

	res, err = r.finishOnboarding(targets, adopted, found, state)
	if err == nil {
		telemetry.FinishRun(rctx, telemetry.RunResult{Outcome: telemetry.OutcomeClosed})
	}
	return s, res, err
}

// adoptedBaseline is a baseline 1 that was already stored.
type adoptedBaseline struct {
	snap model.Snapshot
	ref  baseline.Ref
}

// adoptBaseline reads the baseline of a generation if it exists, and proves its hash: the hash of its
// canonical encoding is passed back to Get, which refuses a document that does not have it. It never
// writes.
func adoptBaseline(ctx context.Context, d Deps, in ResumeInput, generation int64) (adoptedBaseline, bool, error) {
	doc, err := d.Baseline.Get(ctx, in.Service, in.Stage, generation, "")
	switch {
	case errors.Is(err, baseline.ErrNotFound):
		return adoptedBaseline{}, false, nil
	case err != nil:
		return adoptedBaseline{}, false, fmt.Errorf("resume: read the baseline %d: %w", generation, err)
	}
	_, sum, err := baseline.Encode(doc)
	if err != nil {
		return adoptedBaseline{}, false, err
	}
	if _, err := d.Baseline.Get(ctx, in.Service, in.Stage, generation, sum); err != nil {
		return adoptedBaseline{}, false, fmt.Errorf("resume: the baseline %d does not match its own hash: %w", generation, err)
	}
	return adoptedBaseline{snap: doc.Snapshot, ref: baseline.Ref{URI: "s3://" + d.Bucket + "/" + baseline.Key(in.Service, in.Stage, generation), SHA256: sum}}, true, nil
}

// finishOnboarding is steps 1 to 3 of resumeOnboarding, under the new lease.
func (r *runner) finishOnboarding(targets []observe.Target, adopted adoptedBaseline, found bool, state model.State) (res *Result, err error) {
	d, in := r.d, r.in
	ctx, end := telemetry.Start(r.ctx, telemetry.SpanOnboard)
	defer telemetry.EndWith(end, &err)()
	oin := OnboardInput{PK: r.pk, Service: in.Service, Stage: in.Stage, StackName: in.StackName, Alias: in.Alias, Functions: targets, Owner: in.Owner.Name, RunID: in.Owner.RunID}
	if d.CFN != nil {
		if err := oin.checkNoStack(ctx, OnboardDeps{Store: d.Store, Lambda: d.Clients.Lambda, CFN: d.CFN, Baseline: d.Baseline}); err != nil {
			return nil, err
		}
	}
	var db telemetry.DBInfo
	if state.Availability == model.AvailabilityBlocked {
		// An onboarding has no OP to block, but a STATE that says BLOCKED must be BUSY for the closing write.
		if err := writeRetry(ctx, &db, func() (store.WriteInfo, error) {
			return r.lease.TransactStateInfo(ctx, []store.Change{store.Set("availability", model.AvailabilityBusy)},
				[]store.Cond{store.Eq("availability", model.AvailabilityBlocked), store.Eq("activeOperationId", store.OnboardOpID)})
		}); err != nil {
			return nil, fmt.Errorf("resume: free the service: %w", err)
		}
	}
	// 1. Version and alias where missing.
	for _, t := range targets {
		if err := ensureLive(ctx, d.Clients.Lambda, t.Name, in.Alias); err != nil {
			return nil, err
		}
	}
	// 2. Baseline 1: the stored one is adopted; otherwise it is written.
	ref := adopted.ref
	if !found {
		snap, oerr := observe.Observe(ctx, d.Clients.reader(), in.Alias, targets)
		if oerr != nil {
			return nil, fmt.Errorf("resume: observe: %w", oerr)
		}
		if ref, err = d.Baseline.Put(ctx, in.Service, in.Stage, model.OnboardGeneration, snap); err != nil {
			return nil, fmt.Errorf("resume: store baseline 1: %w", err)
		}
	}
	// 3. OP#op-0 and STATE released, with the fence of this lease.
	if r.renewer != nil {
		r.renewer.Stop() // the closing write releases the lease
	}
	ws := store.FinishOnboardWrites(r.pk, store.OnboardReservation{Owner: r.lease.Owner, Epoch: r.lease.Epoch}, ref.URI, ref.SHA256, ref.URI)
	if err := writeRetry(ctx, &db, func() (store.WriteInfo, error) { return d.Store.TransactInfo(ctx, ws...) }); err != nil {
		return nil, fmt.Errorf("resume: close the onboarding: %w", err)
	}
	return &Result{OpID: store.OnboardOpID, Status: model.OpAdopted, ClosedGeneration: model.OnboardGeneration}, nil
}
