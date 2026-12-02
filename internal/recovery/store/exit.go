package store

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/Drafteame/draft-deploy/internal/recovery/baseline"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
)

// ErrServiceExited: the service left draft-deploy (`exit`); only the re-onboarding may touch it.
var ErrServiceExited = errors.New("store: service exited draft-deploy")

// ServiceExitedError is what GetState returns for an exited service (with the row). errors.Is(err, ErrServiceExited).
type ServiceExitedError struct {
	Service, Stage string
	At             time.Time
	StackID        string
}

func (e *ServiceExitedError) Error() string {
	return fmt.Sprintf("service %s/%s left draft-deploy on %s (stack %s): onboard it again to bring it back",
		e.Service, e.Stage, e.At.UTC().Format("2006-01-02"), e.StackID)
}

// Is implements errors.Is.
func (e *ServiceExitedError) Is(t error) bool { return t == ErrServiceExited }

// GetState reads the STATE row of a service/stage (PK as returned by model.PartitionKey).
// ErrNotFound when the service was never registered. An exited service (DEV-964) returns the row AND
// *ServiceExitedError, so every command that reads STATE refuses it; the readers that must see it
// (status, exit, the re-onboarding) use GetStateRaw.
func (s *Store) GetState(ctx context.Context, pk string) (model.State, error) {
	st, err := s.GetStateRaw(ctx, pk)
	if err == nil && st.Exited {
		parts := strings.Split(pk, "#") // SERVICE#account#region#service#stage
		e := &ServiceExitedError{At: time.UnixMilli(st.ExitedAt), StackID: st.ExitedStackID}
		if len(parts) == 5 {
			e.Service, e.Stage = parts[3], parts[4]
		}
		return st, e
	}
	return st, err
}

// GetStateRaw is GetState without the exited refusal.
func (s *Store) GetStateRaw(ctx context.Context, pk string) (model.State, error) {
	return getRow[model.State](ctx, s, model.Key{PK: pk, SK: model.SKState})
}

// ExitInput describes the EXIT of a service: it went back to Serverless.
type ExitInput struct {
	// State is the STATE row the caller read (raw): AVAILABLE, no active operation, not exited.
	State   model.State
	OpID    string
	Actor   string
	StackID string
}

// ExitWrites builds the exit as ONE transaction: OP (kind EXIT, SUCCEEDED, baseGeneration = the generation it
// left at) and STATE with the markers. Nothing is deleted; generation and baseline do not change. The fence is the
// STATE as read (nobody holds it) and leaseEpoch moves by one, so a deploy that read STATE before the exit and tries
// to reserve it afterwards fails its fence.
func ExitWrites(now time.Time, in ExitInput) ([]Write, error) {
	st := in.State
	switch {
	case st.PK == "" || in.OpID == "" || in.Actor == "" || in.StackID == "":
		return nil, fmt.Errorf("%w: exit needs the STATE, an operation id, the actor and the stack id", ErrInvalidInput)
	case st.Availability != model.AvailabilityAvailable || st.ActiveOperationID != "" || st.LeaseOwner != "" || st.Exited:
		return nil, fmt.Errorf("%w: exit needs an AVAILABLE service with no operation and not exited", ErrInvalidInput)
	}
	at := now.UnixMilli()
	op := model.Op{
		Key: model.Key{PK: st.PK, SK: model.OpSK(in.OpID)}, Kind: model.OpKindExit, Status: model.OpSucceeded, Phase: model.PhaseDone,
		Direction: model.DirectionForward, Revision: 1, BaseGeneration: st.Generation,
		Actor: in.Actor, At: at, StackID: in.StackID,
	}
	state := UpdateState(st.PK, Fence{Owner: st.LeaseOwner, Epoch: st.LeaseEpoch}, []Change{
		Set("exited", true), Set("exitedAt", at), Set("exitedGeneration", st.Generation),
		Set("exitedStackId", in.StackID), Set("exitOpId", in.OpID), Set("leaseEpoch", st.LeaseEpoch+1),
	}, Eq("availability", model.AvailabilityAvailable), Eq("generation", st.Generation), NotExists("exited"), NotExists("activeOperationId"))
	return []Write{state, Create(op)}, nil
}

// Exit runs ExitWrites. Re-sending the same input after ErrResultUnknown is safe (own-write check).
func (s *Store) Exit(ctx context.Context, in ExitInput) (WriteInfo, error) {
	ws, err := ExitWrites(s.Now(), in)
	if err != nil {
		return WriteInfo{}, err
	}
	return s.TransactInfo(ctx, ws...)
}

// ReonboardOpID is the id of the operation that records the re-onboarding that leaves generation gen.
func ReonboardOpID(gen int64) string { return fmt.Sprintf("op-reonboard-%d", gen) }

// ReserveReonboardWrite reserves an exited service to onboard it again: STATE becomes BUSY with the re-onboarding
// operation as active, under the fence of the row as read (so of two processes only one wins). `exited` stays set
// during the reservation. A process that died leaves it BUSY; once the lease is over the same call takes it again.
func (s *Store) ReserveReonboardWrite(seen model.State, owner, runID string) (Write, OnboardReservation, error) {
	if seen.PK == "" || owner == "" || !seen.Exited {
		return Write{}, OnboardReservation{}, fmt.Errorf("%w: re-onboarding needs the exited STATE and a lease owner", ErrInvalidInput)
	}
	res := OnboardReservation{Owner: owner, Epoch: seen.LeaseEpoch + 1}
	w := UpdateState(seen.PK, Fence{Owner: seen.LeaseOwner, Epoch: seen.LeaseEpoch}, []Change{
		Set("leaseOwner", owner), Set("leaseEpoch", res.Epoch), Set("availability", model.AvailabilityBusy),
		Set("leaseExpiresAt", s.now().Add(onboardLeaseTTL).UnixMilli()), Set("leaseRunId", runID),
		Set("activeOperationId", ReonboardOpID(seen.ExitedGeneration+1)),
	}, Eq("exited", true), Eq("generation", seen.Generation))
	return w, res, nil
}

// FinishReonboardWrites is FinishOnboardWrites for an exited service: in one transaction OP (ONBOARD, ADOPTED,
// linked to the EXIT op) and STATE released at generation exitedGeneration+1 with the photo as baseline and
// `exited` cleared. The history stays.
func FinishReonboardWrites(seen model.State, res OnboardReservation, ref baseline.Ref, releaseSHA string) ([]Write, error) {
	gen := seen.ExitedGeneration + 1
	if err := ValidateBaselineRef(seen.PK, ref, gen); err != nil {
		return nil, fmt.Errorf("%w: re-onboard: %v", ErrInvalidInput, err)
	}
	if err := ValidateReleaseSHA(releaseSHA); err != nil {
		return nil, err
	}
	opID := ReonboardOpID(gen)
	op := model.Op{
		Key: model.Key{PK: seen.PK, SK: model.OpSK(opID)}, Kind: model.OpKindOnboard, Status: model.OpAdopted, Phase: model.PhaseDone,
		Direction: model.DirectionForward, Revision: 1, BaseGeneration: gen, ClosedGeneration: gen,
		ObservedRef: ref.URI, ReleaseSHA: releaseSHA, LinkedOp: seen.ExitOpID,
	}
	return []Write{
		UpdateState(seen.PK, res.Fence(), []Change{
			Set("generation", gen), Set("baselineRef", ref.URI), Set("baselineSha256", ref.SHA256),
			Set("availability", model.AvailabilityAvailable),
			Remove("exited"), Remove("activeOperationId"), Remove("leaseOwner"), Remove("leaseRunId"), Remove("leaseExpiresAt"),
		}, Eq("availability", model.AvailabilityBusy), Eq("activeOperationId", opID), Eq("generation", seen.Generation)),
		Create(op),
	}, nil
}

// FinishReonboard runs FinishReonboardWrites as one transaction.
func (s *Store) FinishReonboard(ctx context.Context, seen model.State, res OnboardReservation, ref baseline.Ref, releaseSHA string) (WriteInfo, error) {
	ws, err := FinishReonboardWrites(seen, res, ref, releaseSHA)
	if err != nil {
		return WriteInfo{}, err
	}
	return s.TransactInfo(ctx, ws...)
}
