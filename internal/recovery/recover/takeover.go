package recover

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/Drafteame/draft-deploy/internal/recovery/awsapi"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/store"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry"
)

// Takeover errors. All work with errors.Is.
var (
	// ErrTakeoverInput: missing partition, repository or owner. Class validation.
	ErrTakeoverInput = errors.New("recover: invalid takeover input")
	// ErrNothingToTakeOver: STATE has no lease owner or no active operation (a
	// free service is acquired by a deploy, not taken over). Class conflict.
	ErrNothingToTakeOver = errors.New("recover: nothing to take over")
	// ErrLeaseNotExpired: the lease still has time left. Takeover never takes a
	// live lease (S2 condition, leaseExpiresAt < now): wait for it to expire.
	ErrLeaseNotExpired = errors.New("recover: lease has not expired yet")
	// ErrCannotConfirm: GitHub did not answer (or the lease run id is not a
	// GitHub run). An expired lease alone proves nothing about the previous
	// process, so nothing is taken. Wraps the cause.
	ErrCannotConfirm = errors.New("recover: cannot confirm that the previous run ended")
	// ErrRunStillActive: GitHub says the previous run attempt is still running
	// (also after asking GitHub to cancel it and waiting). Nothing is taken.
	ErrRunStillActive = errors.New("recover: the previous run attempt is still running")
	// ErrTakeoverConflict: STATE, OP or the step numbering changed between the
	// read and the write (another takeover, a renewal that got in first, a close).
	// Nothing was written; read again and decide. Class conflict.
	ErrTakeoverConflict = errors.New("recover: state changed during takeover")
	// ErrMalformedRunRef: STATE.leaseRunId is not "<run>/<attempt>" (also
	// ErrCannotConfirm). Class validation.
	ErrMalformedRunRef = errors.New("recover: malformed lease run id")
	// ErrTakeoverOwnRun: the lease run id is the run attempt of this very process
	// (an earlier process of the same job). GitHub cannot say that process ended,
	// and takeover would end up asking GitHub to cancel itself: refused.
	// Run takeover from another run or attempt. Class conflict.
	ErrTakeoverOwnRun = errors.New("recover: the lease belongs to this same run attempt")
	// ErrNotTakeable: the active operation is already final. Class conflict.
	ErrNotTakeable = errors.New("recover: operation cannot be taken over")
)

// Defaults for waiting for a canceled run to end.
const (
	DefaultTakeoverPoll = 5 * time.Second
	DefaultTakeoverWait = 2 * time.Minute
)

// TakeoverStore is what Takeover needs from the store; *store.Store fits.
type TakeoverStore interface {
	GetState(ctx context.Context, pk string) (model.State, error)
	GetOp(ctx context.Context, pk, opID string) (model.Op, error)
	ListSteps(ctx context.Context, pk, opID string) ([]model.Step, error)
	TakeOverWrite(seen model.State, owner store.Owner) (store.Write, *store.Lease, error)
	TakeTurnWrite(seen model.State, owner store.Owner) (store.Write, *store.Lease, error)
	TakeOver(ctx context.Context, pk string, owner store.Owner) (*store.Lease, error)
	TransactInfo(ctx context.Context, ws ...store.Write) (store.WriteInfo, error)
	NowMillis() int64
}

// TakeoverInput is the request of the `takeover` command.
type TakeoverInput struct {
	PK string // SERVICE#<acct>#<region>#<service>#<stage>
	// Repo is "owner/name", the GitHub repository whose run holds the lease.
	Repo string
	// Owner is the new holder (store.NewOwner with this process's run).
	Owner store.Owner
	// PollEvery and WaitMax bound the wait for a canceled run to end (defaults
	// above). Sleep waits PollEvery between polls (nil: a timer that respects
	// ctx); tests inject it so nothing sleeps.
	PollEvery, WaitMax time.Duration
	Sleep              func(ctx context.Context, d time.Duration) error
}

// TakeoverResult says what happened.
type TakeoverResult struct {
	// Lease is the new lease (epoch +1). Resume and rollback run under it.
	Lease         *store.Lease
	PreviousOwner string // STATE.leaseOwner that lost the lease
	PreviousRunID string // STATE.leaseRunId that GitHub confirmed (the proof)
	ConfirmedBy   string // what the TAKEOVER step records: "run 4821/1 completed"
	OpID          string
	StepSeq       int64 // the TAKEOVER step written; 0 on a replay
	Canceled      bool  // takeover asked GitHub to cancel the previous run
	Replayed      bool  // STATE already named this owner: an earlier attempt whose answer was lost
}

// Takeover is the logic of the `takeover` command (SPEC #caos CH-01, CH-04.3 and
// CH-04.4). It takes the lease of a stopped process, and only when GitHub proves
// that process ended:
//
//  1. Read STATE consistently. No owner or no active op: ErrNothingToTakeOver.
//     If it already names this owner, it is a replay of an earlier attempt: the
//     lease is returned and nothing is written.
//  2. The lease must be expired (ErrLeaseNotExpired). Checked before touching
//     GitHub, so a live process is never canceled.
//  3. The lease run must not be this process's own run attempt (ErrTakeoverOwnRun:
//     takeover never cancels itself).
//  4. Ask GitHub about STATE.leaseRunId. Any error, or a value that is not a
//     run attempt, is ErrCannotConfirm: nothing is taken. queued or in_progress:
//     ask GitHub to cancel and poll until completed, at most WaitMax; if it is
//     still running, ErrRunStillActive.
//  5. One Transact: store.TakeOverWrite (fence {owner, epoch} + expired lease,
//     epoch+1), OP.phase = RECONCILING (revision as read) and a Create of the
//     TAKEOVER step (previousOwner, confirmedBy). Of two takeovers only one
//     writes; a renewal that got in first makes the takeover fail
//     (ErrTakeoverConflict). The proof (4) is for the run in the STATE read in (1);
//     if STATE moved, the fence refuses.
//
// It reads AWS never and writes nothing else: what the previous process left in
// AWS is resolved afterwards by resume or rollback, under the new lease.
// It opens no span: recovery.takeover and the `takeover` event belong to R3
// (CONTRACTS, telemetry owners); the result carries what they need.
func Takeover(ctx context.Context, st TakeoverStore, gh awsapi.GitHub, in TakeoverInput) (TakeoverResult, error) {
	if err := validateTakeover(in); err != nil {
		return TakeoverResult{}, err
	}
	seen, err := st.GetState(ctx, in.PK)
	if err != nil {
		return TakeoverResult{}, fmt.Errorf("takeover: read state: %w", err)
	}
	if seen.LeaseOwner == in.Owner.Name && seen.LeaseRunID == in.Owner.RunID {
		l, err := st.TakeOver(ctx, in.PK, in.Owner)
		if err != nil {
			return TakeoverResult{}, fmt.Errorf("takeover: %w", err)
		}
		return TakeoverResult{Lease: l, OpID: seen.ActiveOperationID, Replayed: true}, nil
	}
	released := seen.LeaseOwner == "" && seen.ActiveOperationID != "" && seen.Availability == model.AvailabilityBusy
	if (seen.LeaseOwner == "" && !released) || seen.ActiveOperationID == "" {
		return TakeoverResult{}, fmt.Errorf("%w: service is %s with no lease owner or active operation", ErrNothingToTakeOver, seen.Availability)
	}
	// A BUSY service with an open operation and no owner is one whose run yielded the reservation after a
	// clean interrupt (run: yieldOnInterrupt): its process ended by itself, so there is no lease to wait for
	// and no run to ask GitHub about.
	confirmedBy, canceled := "run "+seen.LeaseRunID+" completed", false
	op, err := st.GetOp(ctx, in.PK, seen.ActiveOperationID)
	if err != nil {
		return TakeoverResult{}, fmt.Errorf("takeover: read op: %w", err)
	}
	if op.Status.IsFinal() {
		return TakeoverResult{}, fmt.Errorf("%w: %s is %s", ErrNotTakeable, seen.ActiveOperationID, op.Status)
	}
	if released {
		confirmedBy = "the previous run released the reservation when it was interrupted"
	} else {
		if left := seen.LeaseExpiresAt - st.NowMillis(); left >= 0 {
			return TakeoverResult{}, fmt.Errorf("%w: %s holds it for %s more", ErrLeaseNotExpired, seen.LeaseRunID, time.Duration(left)*time.Millisecond)
		}
		if seen.LeaseRunID == in.Owner.RunID {
			return TakeoverResult{}, fmt.Errorf("%w: %s", ErrTakeoverOwnRun, seen.LeaseRunID)
		}
		canceled, err = confirmEnded(ctx, gh, in, seen.LeaseRunID)
		if err != nil {
			return TakeoverResult{}, err
		}
	}
	steps, err := st.ListSteps(ctx, in.PK, seen.ActiveOperationID)
	if err != nil {
		return TakeoverResult{}, fmt.Errorf("takeover: list steps: %w", err)
	}
	seq := nextStepSeq(steps)
	takeWrite := st.TakeOverWrite
	if released {
		takeWrite = st.TakeTurnWrite // no owner to fence: the same turn write `cancel` uses, which keeps the conditions on STATE
	}
	take, lease, err := takeWrite(seen, in.Owner)
	if err != nil {
		return TakeoverResult{}, fmt.Errorf("takeover: %w", err)
	}
	opID := seen.ActiveOperationID
	info, err := st.TransactInfo(ctx,
		take,
		store.UpdateRow(model.Key{PK: in.PK, SK: model.OpSK(opID)}, op.Revision, []store.Change{
			store.Set("phase", model.PhaseReconciling),
		}),
		store.Create(model.Step{
			Key:           model.Key{PK: in.PK, SK: model.StepSK(opID, seq)},
			Kind:          model.StepTakeover,
			Status:        model.StepConfirmed,
			ExecutionID:   strings.TrimPrefix(in.Owner.Name, in.Owner.RunID+"/"),
			LeaseEpoch:    lease.Epoch,
			PreviousOwner: seen.LeaseOwner,
			ConfirmedBy:   confirmedBy,
		}),
	)
	annotateTakeoverDB(ctx, info, err)
	if err != nil {
		if errors.Is(err, store.ErrTransactionCanceled) || errors.Is(err, store.ErrConditionFailed) {
			return TakeoverResult{}, fmt.Errorf("%w: %w", ErrTakeoverConflict, err)
		}
		return TakeoverResult{}, fmt.Errorf("takeover: %w", err)
	}
	return TakeoverResult{
		Lease: lease, PreviousOwner: seen.LeaseOwner, PreviousRunID: seen.LeaseRunID,
		ConfirmedBy: confirmedBy, OpID: opID, StepSeq: seq, Canceled: canceled,
	}, nil
}

func validateTakeover(in TakeoverInput) error {
	switch {
	case strings.TrimSpace(in.PK) == "":
		return fmt.Errorf("%w: %w: takeover needs the service partition", ErrTakeoverInput, store.ErrInvalidInput)
	case !ValidRepo(in.Repo):
		return fmt.Errorf("%w: %w: takeover needs the GitHub repository as owner/name", ErrTakeoverInput, store.ErrInvalidInput)
	case in.Owner.Name == "" || in.Owner.RunID == "":
		return fmt.Errorf("%w: %w: takeover needs the new owner (store.NewOwner)", ErrTakeoverInput, store.ErrInvalidInput)
	}
	return nil
}

var repoRE = regexp.MustCompile(`^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$`)

// ValidRepo reports whether repo is exactly "owner/name" with GitHub's name
// characters: no extra slashes and no "." or ".." component, so it can be put
// in a URL path.
func ValidRepo(repo string) bool {
	if !repoRE.MatchString(repo) {
		return false
	}
	owner, name, _ := strings.Cut(repo, "/")
	return owner != "." && owner != ".." && name != "." && name != ".."
}

// ParseRunRef splits STATE.leaseRunId ("<run>/<attempt>").
func ParseRunRef(ref string) (runID int64, attempt int, err error) {
	run, att, ok := strings.Cut(ref, "/")
	if ok {
		runID, err = strconv.ParseInt(run, 10, 64)
		if err == nil {
			attempt, err = strconv.Atoi(att)
		}
	}
	if !ok || err != nil || runID < 1 || attempt < 1 {
		return 0, 0, fmt.Errorf("%w: %w: lease run id %q is not <run>/<attempt>", ErrCannotConfirm, ErrMalformedRunRef, ref)
	}
	return runID, attempt, nil
}

// confirmEnded returns nil only when GitHub says the run attempt is completed,
// after cancelling it and waiting if it was still running.
func confirmEnded(ctx context.Context, gh awsapi.GitHub, in TakeoverInput, ref string) (canceled bool, err error) {
	runID, attempt, err := ParseRunRef(ref)
	if err != nil {
		return false, err
	}
	status, err := gh.RunAttemptStatus(ctx, in.Repo, runID, attempt)
	if err != nil {
		return false, fmt.Errorf("%w: %w", ErrCannotConfirm, err)
	}
	if status == awsapi.RunCompleted {
		return false, nil
	}
	poll, wait, sleep := in.PollEvery, in.WaitMax, in.Sleep
	if poll <= 0 {
		poll = DefaultTakeoverPoll
	}
	if wait <= 0 {
		wait = DefaultTakeoverWait
	}
	if sleep == nil {
		sleep = sleepCtx
	}
	// WaitMax is real time (it also bounds slow GitHub calls), and the loop is
	// bounded by iterations too, for an injected Sleep that does not wait.
	wctx, stop := context.WithTimeout(ctx, wait)
	defer stop()
	timedOut := func() bool { return wctx.Err() != nil && ctx.Err() == nil }
	stillActive := func(st awsapi.RunStatus) error {
		return fmt.Errorf("%w: run %s is %s after cancel and %s of waiting", ErrRunStillActive, ref, st, wait)
	}
	if err := gh.CancelRunAttempt(wctx, in.Repo, runID, attempt); err != nil {
		// GitHub refuses to cancel a run that has just ended (409): the status decides.
		st, serr := gh.RunAttemptStatus(wctx, in.Repo, runID, attempt)
		switch {
		case serr == nil && st == awsapi.RunCompleted:
			return true, nil
		case timedOut():
			return true, stillActive(status)
		}
		return true, fmt.Errorf("%w: cancel: %w", ErrCannotConfirm, err)
	}
	for waited := time.Duration(0); waited < wait; waited += poll {
		if err := sleep(wctx, poll); err != nil {
			if timedOut() {
				return true, stillActive(status)
			}
			return true, err
		}
		status, err = gh.RunAttemptStatus(wctx, in.Repo, runID, attempt)
		if err != nil {
			if timedOut() {
				return true, stillActive(status)
			}
			return true, fmt.Errorf("%w: %w", ErrCannotConfirm, err)
		}
		if status == awsapi.RunCompleted {
			return true, nil
		}
	}
	return true, stillActive(status)
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// nextStepSeq is one past the highest step number (steps are never reused; two
// takeovers that pick the same number collide on the Create and one loses).
func nextStepSeq(steps []model.Step) int64 {
	var highest int64
	for _, s := range steps {
		i := strings.LastIndex(s.SK, "#STEP#")
		if i < 0 {
			continue
		}
		if n, err := strconv.ParseInt(s.SK[i+len("#STEP#"):], 10, 64); err == nil && n > highest {
			highest = n
		}
	}
	return highest + 1
}

// annotateTakeoverDB writes DBInfo on the span in ctx (the deploy of the
// command) for a write that was sent. db.own_write implies db.condition_failed.
func annotateTakeoverDB(ctx context.Context, info store.WriteInfo, err error) {
	if info.Items == 0 {
		return
	}
	failed := errors.Is(err, store.ErrConditionFailed) || errors.Is(err, store.ErrTransactionCanceled) || info.OwnReplay
	telemetry.Annotate(ctx, telemetry.DBInfo{ConditionFailed: failed, OwnWrite: info.OwnReplay, TransactionItems: int64(info.Items)})
}

func init() {
	telemetry.RegisterClassifier(func(err error) (string, bool) {
		var he *HTTPError
		switch {
		case errors.Is(err, ErrTakeoverInput), errors.Is(err, ErrMalformedRunRef):
			return telemetry.ClassValidation, true
		case errors.Is(err, ErrCannotConfirm) && errors.As(err, &he):
			return "", false // the HTTP status of GitHub says more (403, 429, 5xx)
		case errors.Is(err, ErrCannotConfirm):
			return telemetry.ClassConflict, true
		case errors.Is(err, ErrNothingToTakeOver), errors.Is(err, ErrLeaseNotExpired), errors.Is(err, ErrRunStillActive),
			errors.Is(err, ErrTakeoverConflict), errors.Is(err, ErrNotTakeable), errors.Is(err, ErrTakeoverOwnRun):
			return telemetry.ClassConflict, true
		}
		return "", false
	})
}
