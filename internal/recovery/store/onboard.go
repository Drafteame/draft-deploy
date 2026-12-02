package store

import (
	"context"
	"fmt"
	"time"

	"github.com/Drafteame/draft-deploy/internal/recovery/baseline"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
)

// OnboardOpID is the id of the operation that records the registration of a
// service: OP#op-0, kind ONBOARD, status ADOPTED.
const OnboardOpID = "op-0"

// onboardLeaseTTL is how long the reservation of an onboarding lasts. The
// onboarding is short and does not renew; a process that dies leaves a
// reserved STATE that takeover (R3) resolves.
const onboardLeaseTTL = 5 * time.Minute

// OnboardReservation is the lease identity of the process that reserved the
// STATE of a service to onboard it.
type OnboardReservation struct {
	Owner string
	Epoch int64
}

// Fence returns the identity to pass to the write that finishes the onboarding.
func (r OnboardReservation) Fence() Fence { return Fence{Owner: r.Owner, Epoch: r.Epoch} }

// ReserveOnboard is step 1 of the onboarding: it creates the STATE of the
// service already reserved (BUSY, generation 0, active operation op-0, lease
// epoch 1 held by owner), with a conditional create. Nobody else can start a
// deploy, and nobody else can onboard, from this moment on. Of two processes
// that call it for the same service only one succeeds; the other gets
// ErrConditionFailed with the STATE the winner wrote.
//
// State left behind: if the process dies after this write and before
// FinishOnboard, the service stays STATE BUSY, activeOperationId=op-0,
// generation 0, with no OP#op-0 row. That is the detectable interrupted-onboarding
// state; resuming it belongs to R3 (resume/takeover), not to S6. Resume must
// adopt the baseline 1 that may already exist (baseline.Put is write-once: use
// Get with the sha) instead of writing it again. The STATE is not deleted to
// compensate (decision of the orchestrator, pending review by the owner).
//
// The lease epoch after the onboarding is 1 (FinishOnboardWrites keeps it, as
// S2's ReleaseWrite does); the SPEC says 0 and is to be aligned to the code.
//
// To retry after an unknown result (ErrResultUnknown) use ReserveOnboardWrite and run the same
// Write again: the own-write check then recognises a Create that was applied.
func (s *Store) ReserveOnboard(ctx context.Context, pk, owner, runID string) (OnboardReservation, WriteInfo, error) {
	w, res, err := s.ReserveOnboardWrite(pk, owner, runID)
	if err != nil {
		return OnboardReservation{}, WriteInfo{}, err
	}
	info, err := s.DoInfo(ctx, w)
	return res, info, err
}

// ReserveOnboardWrite builds the conditional create of ReserveOnboard without
// running it, so the caller can run the same Write again after an unknown result.
func (s *Store) ReserveOnboardWrite(pk, owner, runID string) (Write, OnboardReservation, error) {
	if pk == "" || owner == "" {
		return Write{}, OnboardReservation{}, fmt.Errorf("%w: onboarding needs a partition key and a lease owner", ErrInvalidInput)
	}
	const epoch = 1
	st := model.State{
		Key:               model.Key{PK: pk, SK: model.SKState},
		Availability:      model.AvailabilityBusy,
		Generation:        0,
		ActiveOperationID: OnboardOpID,
		LeaseOwner:        owner,
		LeaseEpoch:        epoch,
		LeaseExpiresAt:    s.now().Add(onboardLeaseTTL).UnixMilli(),
		LeaseRunID:        runID,
	}
	return Create(st), OnboardReservation{Owner: owner, Epoch: epoch}, nil
}

// FinishOnboardWrites builds the last step of the onboarding as one transaction
// (race rule 2): it creates OP#op-0 (ONBOARD, ADOPTED, baseGeneration and
// closedGeneration model.OnboardGeneration, observedRef) and, under the reservation's fence, leaves
// the STATE AVAILABLE with generation 1, the baseline 1 and nobody holding the
// lease. The epoch stays: the next acquire (S2) makes it 2.
//
// contract-13: ref is what baseline.Put returned for baseline 1. It is checked
// with ValidateBaselineRef (content-addressed key of this service and stage,
// generation model.OnboardGeneration, key hash equal to ref.SHA256); an invalid
// one is ErrInvalidInput and nothing is built.
//
// contract-14: releaseSHA is the GITHUB_SHA of the process that creates OP#op-0
// (model.Op.ReleaseSHA). It is written here, once, and never modified; an invalid
// one (see ValidateReleaseSHA) is ErrInvalidInput and nothing is built.
func FinishOnboardWrites(pk string, res OnboardReservation, ref baseline.Ref, observedRef, releaseSHA string) ([]Write, error) {
	if err := ValidateBaselineRef(pk, ref, model.OnboardGeneration); err != nil {
		return nil, fmt.Errorf("%w: onboard: %v", ErrInvalidInput, err)
	}
	if err := ValidateReleaseSHA(releaseSHA); err != nil {
		return nil, err
	}
	op := model.Op{
		Key:              model.Key{PK: pk, SK: model.OpSK(OnboardOpID)},
		Kind:             model.OpKindOnboard,
		Status:           model.OpAdopted,
		Phase:            model.PhaseDone,
		Direction:        model.DirectionForward,
		Revision:         1,
		BaseGeneration:   model.OnboardGeneration,
		ClosedGeneration: model.OnboardGeneration,
		ObservedRef:      observedRef,
		ReleaseSHA:       releaseSHA,
		BaselineRef:      ref.URI,
		BaselineSHA256:   ref.SHA256,
	}
	return []Write{
		UpdateState(pk, res.Fence(), []Change{
			Set("generation", model.OnboardGeneration),
			Set("baselineRef", ref.URI),
			Set("baselineSha256", ref.SHA256),
			Set("availability", model.AvailabilityAvailable),
			Remove("activeOperationId"),
			Remove("leaseOwner"),
			Remove("leaseRunId"),
			Remove("leaseExpiresAt"),
		}, Eq("availability", model.AvailabilityBusy), Eq("activeOperationId", OnboardOpID), Eq("generation", int64(0))),
		Create(op),
	}, nil
}

// FinishOnboard runs FinishOnboardWrites as one transaction.
func (s *Store) FinishOnboard(ctx context.Context, pk string, res OnboardReservation, ref baseline.Ref, observedRef, releaseSHA string) (WriteInfo, error) {
	ws, err := FinishOnboardWrites(pk, res, ref, observedRef, releaseSHA)
	if err != nil {
		return WriteInfo{}, err
	}
	return s.TransactInfo(ctx, ws...)
}
