package run

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/lambda"
	lambdatypes "github.com/aws/aws-sdk-go-v2/service/lambda/types"

	"github.com/Drafteame/draft-deploy/internal/recovery/awsapi"
	"github.com/Drafteame/draft-deploy/internal/recovery/baseline"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/observe"
	"github.com/Drafteame/draft-deploy/internal/recovery/store"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry"
)

// ErrOnboardBusy is matched with errors.Is when the STATE of the service already
// exists because another process is onboarding it (or onboarded it a moment
// ago). The caller re-runs: a service that is already onboarded takes the normal
// deploy path.
var ErrOnboardBusy = errors.New("onboarding: the service is already being onboarded by another run")

func init() {
	telemetry.RegisterClassifier(func(err error) (string, bool) {
		if errors.Is(err, ErrOnboardBusy) {
			return telemetry.ClassConflict, true
		}
		return "", false
	})
}

// OnboardBusyError carries who holds the reservation, when it could be read.
type OnboardBusyError struct {
	Owner string
	RunID string
}

// Error implements error.
func (e *OnboardBusyError) Error() string {
	if e.Owner == "" {
		return ErrOnboardBusy.Error()
	}
	return fmt.Sprintf("%v (lease owner %s, run %s)", ErrOnboardBusy, e.Owner, e.RunID)
}

// Is makes errors.Is(err, ErrOnboardBusy) true.
func (e *OnboardBusyError) Is(target error) bool { return target == ErrOnboardBusy }

// OnboardDeps are the clients the onboarding uses.
type OnboardDeps struct {
	Store    *store.Store
	Lambda   awsapi.Lambda
	CFN      awsapi.CloudFormation
	Baseline baseline.Baseline
}

// OnboardInput describes the service to onboard.
type OnboardInput struct {
	// PK is model.PartitionKey of the service and stage.
	PK      string
	Service string
	Stage   string
	// StackName is the explicit CloudFormation stack name from the service
	// config. Empty falls back to StackName(Service, Stage), which fails open for
	// a custom provider.stackName: the function tags check runs either way.
	StackName string
	// Alias is the production alias (live).
	Alias string
	// Functions are the functions of the service in this stage.
	Functions []observe.Target
	// Owner is the unique lease owner of this run (run id, attempt and an
	// execution id); RunID is "<github run>/<attempt>".
	Owner string
	RunID string
	// ReleaseSHA is the GITHUB_SHA of this process; OP#op-0 records it once
	// (contract-14, model.Op.ReleaseSHA). Validated before anything is reserved.
	ReleaseSHA string
}

// OnboardResult says what Onboard did.
type OnboardResult struct {
	// Onboarded is false when the service already had a STATE (not a first
	// deploy): nothing was read from or written to AWS.
	Onboarded bool
	// Generation is the generation after the onboarding (1).
	Generation int64
	// Baseline is the photo stored as baseline 1.
	Baseline baseline.Ref
}

// maxUnknownRetries bounds the re-sends of an onboarding write whose result is unknown (the other writes go through
// retryWrite, with a backoff).
const maxUnknownRetries = 3

// Onboard registers a service on its first deploy (SPEC, alta). Order (safe):
//
//  1. refuse if the Serverless stack still exists (M1), before touching anything;
//  2. create STATE already reserved, with a conditional write: of two first
//     deploys only one gets past here, the other gets ErrOnboardBusy;
//  3. publish a version and create the alias live where they are missing, with
//     the code that already runs;
//  4. take the photo of AWS and store it as baseline 1;
//  5. one transaction: OP#op-0 (ONBOARD, ADOPTED, generation 1) and STATE
//     released (AVAILABLE, generation 1, baseline 1).
//
// If STATE already exists it returns Onboarded=false without a span and without
// touching AWS. A failure after step 2 leaves the STATE reserved: another run is
// refused until the reservation is resolved with takeover (R3).
//
// Interrupted onboarding: after step 2 and before step 5 the STATE is BUSY,
// activeOperationId=op-0, generation 0 and there is no OP#op-0. Nothing is
// compensated (the STATE is not deleted: decision of the orchestrator, pending
// review by the owner); resume/takeover (R3) resolves it, and it must adopt an
// existing baseline 1 (contract-13: R3 re-puts it; STATE has no baselineRef yet).
//
// OP#op-0.observedRef points to baseline 1 (the same photo): an explicit
// decision, accepted instead of a separate observed-op-0.json unless the G1
// review asks otherwise. The lease epoch left is 1.
//
// The span recovery.onboard exists only when an onboarding is attempted.
func Onboard(ctx context.Context, d OnboardDeps, in OnboardInput) (res OnboardResult, err error) {
	if err := in.validate(d); err != nil {
		return OnboardResult{}, err
	}
	seen, gerr := d.Store.GetStateRaw(ctx, in.PK)
	switch {
	case gerr == nil && !seen.Exited:
		return OnboardResult{}, nil
	case gerr != nil && !errors.Is(gerr, store.ErrNotFound):
		return OnboardResult{}, fmt.Errorf("onboard: read STATE: %w", gerr)
	}
	// An exited service (DEV-964) is onboarded again: same checks, new photo, generation exitedGeneration+1.
	reonboard := gerr == nil
	generation := model.OnboardGeneration
	if reonboard {
		generation = seen.ExitedGeneration + 1
		if seen.Availability != model.AvailabilityAvailable && seen.LeaseExpiresAt > d.Store.NowMillis() {
			return OnboardResult{}, &OnboardBusyError{Owner: seen.LeaseOwner, RunID: seen.LeaseRunID}
		}
	}

	ctx, end := telemetry.Start(ctx, telemetry.SpanOnboard)
	defer telemetry.EndWith(end, &err)()

	if err := in.checkNoStack(ctx, d); err != nil {
		return OnboardResult{}, err
	}

	var db telemetry.DBInfo // db.* of the whole onboarding, see writeRetry
	// 1. STATE reserved.
	var (
		w           store.Write
		reservation store.OnboardReservation
	)
	if reonboard {
		w, reservation, err = d.Store.ReserveReonboardWrite(seen, in.Owner, in.RunID)
	} else {
		w, reservation, err = d.Store.ReserveOnboardWrite(in.PK, in.Owner, in.RunID)
	}
	if err != nil {
		return OnboardResult{}, err
	}
	if err := writeRetry(ctx, &db, func() (store.WriteInfo, error) { return d.Store.DoInfo(ctx, w) }); err != nil {
		var cf *store.ConditionFailedError
		if errors.As(err, &cf) {
			busy := &OnboardBusyError{}
			var st model.State
			if cf.Decode(&st) == nil {
				busy.Owner, busy.RunID = st.LeaseOwner, st.LeaseRunID
			}
			return OnboardResult{}, busy
		}
		return OnboardResult{}, fmt.Errorf("onboard: reserve STATE: %w", err)
	}

	// 2. Version and alias where missing.
	for _, t := range in.Functions {
		if err := ensureLive(ctx, d.Lambda, t.Name, in.Alias, d.reservationGuard(ctx, in.PK, reservation)); err != nil {
			return OnboardResult{}, err
		}
	}

	// 3. Baseline 1.
	snap, err := observe.Observe(ctx, d.Lambda, in.Alias, in.Functions)
	if err != nil {
		return OnboardResult{}, fmt.Errorf("onboard: observe: %w", err)
	}
	ref, err := d.Baseline.Put(ctx, in.Service, in.Stage, generation, snap)
	if err != nil {
		return OnboardResult{}, fmt.Errorf("onboard: store baseline %d: %w", generation, err)
	}

	// 4. OP#op-0 and STATE released, in one transaction.
	var ws []store.Write
	if reonboard {
		ws, err = store.FinishReonboardWrites(seen, reservation, ref, in.ReleaseSHA)
	} else {
		ws, err = store.FinishOnboardWrites(in.PK, reservation, ref, ref.URI, in.ReleaseSHA)
	}
	if err != nil {
		return OnboardResult{}, fmt.Errorf("onboard: close onboarding: %w", err)
	}
	if err := writeRetry(ctx, &db, func() (store.WriteInfo, error) { return d.Store.TransactInfo(ctx, ws...) }); err != nil {
		return OnboardResult{}, fmt.Errorf("onboard: close onboarding: %w", err)
	}
	return OnboardResult{Onboarded: true, Generation: generation, Baseline: ref}, nil
}

func (in OnboardInput) validate(d OnboardDeps) error {
	switch {
	case d.Store == nil || d.Lambda == nil || d.CFN == nil || d.Baseline == nil:
		return errors.New("onboard: store, lambda, cloudformation and baseline are required")
	case in.PK == "" || in.Service == "" || in.Stage == "" || in.Alias == "" || in.Owner == "":
		return errors.New("onboard: partition key, service, stage, alias and lease owner are required")
	case len(in.Functions) == 0:
		return errors.New("onboard: at least one function is required")
	case store.ValidateReleaseSHA(in.ReleaseSHA) != nil:
		return fmt.Errorf("%w: onboard: a release SHA is required (GITHUB_SHA: 40 or 64 lowercase hex characters)", ErrInvalidInput)
	}
	return nil
}

// checkNoStack runs both stack defenses and annotates the span (OnboardInfo).
func (in OnboardInput) checkNoStack(ctx context.Context, d OnboardDeps) error {
	name := in.StackName
	if strings.TrimSpace(name) == "" {
		name = StackName(in.Service, in.Stage)
	}
	err := CheckNoStack(ctx, d.CFN, name)
	if err == nil {
		names := make([]string, len(in.Functions))
		for i, t := range in.Functions {
			names[i] = t.Name
		}
		err = CheckFunctionsNotManagedByStack(ctx, d.Lambda, d.CFN, names)
	}
	info := telemetry.OnboardInfo{StackChecked: true, StackState: telemetry.StackAbsent}
	switch {
	case err == nil:
		telemetry.Event(ctx, telemetry.EventOnboardStackGone)
	case errors.Is(err, ErrStackExists):
		info.StackState = telemetry.StackPresent
	default:
		info.StackState = telemetry.StackUnverified
	}
	telemetry.Annotate(ctx, info)
	return err
}

// writeRetry runs a write and retries it when the result is unknown (the
// own-write check of the store resolves an applied one), then annotates the
// span with what the last attempt did.
//
// The span has one set of db.* attributes for the whole onboarding, so the
// attempts are combined in acc: condition_failed and own_write are ORed and the
// transaction items are summed. An own write of the reservation is not lost when
// the closing transaction runs.
func writeRetry(ctx context.Context, acc *telemetry.DBInfo, do func() (store.WriteInfo, error)) error {
	var (
		info store.WriteInfo
		err  error
	)
	for range maxUnknownRetries {
		info, err = do()
		if !errors.Is(err, store.ErrResultUnknown) {
			break
		}
	}
	failed := errors.Is(err, store.ErrConditionFailed) || errors.Is(err, store.ErrTransactionCanceled)
	acc.ConditionFailed = acc.ConditionFailed || failed || info.OwnReplay
	acc.OwnWrite = acc.OwnWrite || info.OwnReplay
	acc.TransactionItems += int64(info.Items)
	telemetry.Annotate(ctx, *acc)
	return err
}

// reservationGuard is Lease.Guard for an onboarding, which holds only the reservation it wrote
// (there is no *store.Lease and nobody renews it). It is the same rule 5 applied to the STATE as
// it is NOW: still held by this owner at this epoch, with at least store.StopWritingUnder left.
// It reads DynamoDB, so it is called immediately before each mutating call and nothing runs between
// them. A STATE that cannot be read is not a lease that can be trusted: it refuses.
func (d OnboardDeps) reservationGuard(ctx context.Context, pk string, res store.OnboardReservation) func() error {
	return func() error {
		st, err := d.Store.GetState(ctx, pk)
		switch {
		case err != nil:
			return fmt.Errorf("%w: the reservation could not be read: %v", store.ErrLeaseExpired, err)
		case st.LeaseOwner != res.Owner || st.LeaseEpoch != res.Epoch:
			return fmt.Errorf("%w (epoch %d): the reservation is held by %q at epoch %d", store.ErrLeaseLost, res.Epoch, st.LeaseOwner, st.LeaseEpoch)
		}
		left := time.Duration(st.LeaseExpiresAt-d.Store.NowMillis()) * time.Millisecond
		switch {
		case left <= 0:
			return fmt.Errorf("%w: the reservation expired %s ago", store.ErrLeaseExpired, -left)
		case left < store.StopWritingUnder:
			return fmt.Errorf("%w: %s left, the minimum to write is %s", store.ErrLeaseTooShort, left, store.StopWritingUnder)
		}
		return nil
	}
}

// ensureLive makes sure the function has the alias, pointing to a published
// version of the code that runs now ($LATEST). A function that does not exist
// is skipped: a new service has nothing in AWS and its photo says so.
//
// guard is Lease.Guard (rule 5): it runs immediately before each mutating call (PublishVersion,
// CreateAlias) with nothing in between, and a lost or expired lease sends neither.
func ensureLive(ctx context.Context, l awsapi.Lambda, name, aliasName string, guard func() error) error {
	_, err := l.GetAlias(ctx, &lambda.GetAliasInput{FunctionName: aws.String(name), Name: aws.String(aliasName)})
	if err == nil {
		return nil
	}
	var nf *lambdatypes.ResourceNotFoundException
	if !errors.As(err, &nf) {
		return fmt.Errorf("onboard %s: get alias: %w", name, err)
	}
	fn, err := l.GetFunction(ctx, &lambda.GetFunctionInput{FunctionName: aws.String(name)})
	if err != nil {
		if errors.As(err, &nf) {
			return nil // the function does not exist: new service
		}
		return fmt.Errorf("onboard %s: get function: %w", name, err)
	}
	if fn.Configuration == nil {
		return fmt.Errorf("onboard %s: get function returned no configuration", name)
	}
	// Guarded by the revision and the code hash read just now: if someone
	// changes the function in between, AWS refuses instead of publishing what
	// we did not read.
	// AWS publishes WITHOUT the guard when either value is empty: fail closed.
	if aws.ToString(fn.Configuration.RevisionId) == "" || aws.ToString(fn.Configuration.CodeSha256) == "" {
		return fmt.Errorf("onboard %s: get function returned no RevisionId or CodeSha256; refusing to publish a version without a guard", name)
	}
	if gerr := guard(); gerr != nil {
		return fmt.Errorf("onboard %s: publish version: %w", name, gerr)
	}
	pub, err := l.PublishVersion(ctx, &lambda.PublishVersionInput{
		FunctionName: aws.String(name),
		RevisionId:   fn.Configuration.RevisionId,
		CodeSha256:   fn.Configuration.CodeSha256,
	})
	if err != nil {
		return fmt.Errorf("onboard %s: publish version: %w", name, err)
	}
	if gerr := guard(); gerr != nil {
		return fmt.Errorf("onboard %s: create alias %s: %w", name, aliasName, gerr)
	}
	_, err = l.CreateAlias(ctx, &lambda.CreateAliasInput{
		FunctionName:    aws.String(name),
		Name:            aws.String(aliasName),
		FunctionVersion: pub.Version,
	})
	if err != nil {
		var conflict *lambdatypes.ResourceConflictException
		if errors.As(err, &conflict) {
			// Someone created the alias meanwhile: fine if it exists.
			if _, gerr := l.GetAlias(ctx, &lambda.GetAliasInput{FunctionName: aws.String(name), Name: aws.String(aliasName)}); gerr == nil {
				return nil
			}
		}
		return fmt.Errorf("onboard %s: create alias %s: %w", name, aliasName, err)
	}
	return nil
}
