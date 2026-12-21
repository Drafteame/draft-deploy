package recover_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"go.opentelemetry.io/otel/codes"

	"github.com/Drafteame/draft-deploy/internal/recovery/awsapi"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/recover"
	"github.com/Drafteame/draft-deploy/internal/recovery/store"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry/telemetrytest"
	fakeddb "github.com/Drafteame/draft-deploy/internal/recovery/testkit/fault"
)

const (
	table = "recovery-test"
	opID  = "op-1"
)

var pk = model.PartitionKey("123456789012", "us-east-1", "svc", "dev")

type clock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *clock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

// resendDB applies a TransactWriteItems and, once armed, sends it a second
// time: the SDK retry after a lost response. The second answer is the failed
// condition of a write that had already been applied.
type resendDB struct {
	awsapi.DynamoDB
	mu     sync.Mutex
	armed  bool
	before func() // runs once, before the next TransactWriteItems (a concurrent writer)
}

func (r *resendDB) arm() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.armed = true
}

func (r *resendDB) TransactWriteItems(ctx context.Context, in *dynamodb.TransactWriteItemsInput, o ...func(*dynamodb.Options)) (*dynamodb.TransactWriteItemsOutput, error) {
	r.mu.Lock()
	hook := r.before
	r.before = nil
	r.mu.Unlock()
	if hook != nil {
		hook()
	}
	out, err := r.DynamoDB.TransactWriteItems(ctx, in, o...)
	r.mu.Lock()
	again := r.armed && err == nil
	r.armed = false
	r.mu.Unlock()
	if again {
		return r.DynamoDB.TransactWriteItems(ctx, in, o...)
	}
	return out, err
}

type env struct {
	t     *testing.T
	clock *clock
	ddb   *fakeddb.DynamoDB
	db    *resendDB
	store *store.Store
	lease *store.Lease
}

// newEnv: a service with a held lease and op-1 RUNNING (revision 1).
func newEnv(t *testing.T, opStatus model.OpStatus) *env {
	t.Helper()
	e := newBareEnv(t, opID)
	if err := e.store.Do(t.Context(), store.Create(model.Op{
		Key: model.Key{PK: pk, SK: model.OpSK(opID)}, Kind: model.OpKindDeploy, Status: opStatus,
		Direction: model.DirectionForward, Revision: 1, BaseGeneration: 12,
	})); err != nil {
		t.Fatal(err)
	}
	return e
}

// newBareEnv: a service BUSY with a held lease for activeOp and no OP row.
func newBareEnv(t *testing.T, activeOp string) *env {
	t.Helper()
	e := &env{t: t, clock: &clock{now: time.Date(2026, 1, 1, 10, 0, 0, 123_000_000, time.UTC)}, ddb: fakeddb.NewDynamoDB(table)}
	e.ddb.Now = e.clock.Now
	e.db = &resendDB{DynamoDB: e.ddb}
	s, err := store.New(e.db, table, store.WithClock(e.clock.Now))
	if err != nil {
		t.Fatal(err)
	}
	e.store = s
	ctx := t.Context()
	if err := s.Do(ctx, store.Create(model.State{Key: model.Key{PK: pk, SK: model.SKState}, Availability: model.AvailabilityAvailable, Generation: 12, LeaseEpoch: 3})); err != nil {
		t.Fatal(err)
	}
	e.lease = e.acquire(1, activeOp)
	return e
}

func (e *env) acquire(n int, op string) *store.Lease {
	e.t.Helper()
	o, err := store.NewOwner(int64(4800+n), 1, "exec-"+string(rune('a'+n)))
	if err != nil {
		e.t.Fatal(err)
	}
	l, err := e.store.Acquire(e.t.Context(), pk, o, 12, op)
	if err != nil {
		e.t.Fatal(err)
	}
	return l
}

func (e *env) state() model.State {
	e.t.Helper()
	st, err := e.store.GetState(e.t.Context(), pk)
	if err != nil {
		e.t.Fatal(err)
	}
	return st
}

func (e *env) op() model.Op {
	e.t.Helper()
	op, err := e.store.GetOp(e.t.Context(), pk, opID)
	if err != nil {
		e.t.Fatal(err)
	}
	return op
}

func (e *env) block(ctx context.Context, l *store.Lease, reason model.BlockReason, step int64) error {
	return recover.Block(ctx, e.store, l, recover.BlockInput{OpID: opID, Reason: reason, Step: step})
}

// BLOCKED: one transaction moves STATE and OP together.
func TestBlockMovesStateAndOpInOneTransaction(t *testing.T) {
	t.Parallel()
	e := newEnv(t, model.OpRunning)
	if err := e.block(t.Context(), e.lease, model.BlockAWSResultUnknown, 2); err != nil {
		t.Fatal(err)
	}
	st, op := e.state(), e.op()
	if st.Availability != model.AvailabilityBlocked || st.ActiveOperationID != opID {
		t.Fatalf("STATE = %+v: BLOCKED and still owned by the op", st)
	}
	if op.Status != model.OpBlocked || op.BlockReason != model.BlockAWSResultUnknown || op.BlockedStep != 2 || op.Revision != 2 {
		t.Fatalf("OP = %+v", op)
	}
	if want := e.clock.Now().UnixMilli(); op.BlockedAt != want {
		t.Fatalf("BlockedAt = %d, want %d (epoch ms from the store clock)", op.BlockedAt, want)
	}
}

// The block does not change the fence nor the expiry: a legitimate takeover
// enters over a BLOCKED service.
func TestBlockKeepsFenceAndLeaseExpiry(t *testing.T) {
	t.Parallel()
	e := newEnv(t, model.OpRunning)
	before := e.state()
	if err := e.block(t.Context(), e.lease, model.BlockCheckFailed, 4); err != nil {
		t.Fatal(err)
	}
	after := e.state()
	if after.LeaseOwner != before.LeaseOwner || after.LeaseEpoch != before.LeaseEpoch ||
		after.LeaseExpiresAt != before.LeaseExpiresAt || after.LeaseRunID != before.LeaseRunID || after.Generation != before.Generation {
		t.Fatalf("the block touched the lease or the generation:\nbefore %+v\nafter  %+v", before, after)
	}
}

func TestTakeoverEntersOverABlockedService(t *testing.T) {
	t.Parallel()
	e := newEnv(t, model.OpRunning)
	if err := e.block(t.Context(), e.lease, model.BlockAWSResultUnknown, 2); err != nil {
		t.Fatal(err)
	}
	e.clock.Advance(store.LeaseDuration + time.Second)
	o, err := store.NewOwner(4900, 1, "exec-z")
	if err != nil {
		t.Fatal(err)
	}
	l2, err := e.store.TakeOver(t.Context(), pk, o)
	if err != nil {
		t.Fatalf("takeover over a BLOCKED service: %v", err)
	}
	if st := e.state(); st.Availability != model.AvailabilityBlocked || st.LeaseEpoch != l2.Epoch {
		t.Fatalf("STATE after takeover = %+v", st)
	}
}

func TestBlockedServiceRefusesANewDeploy(t *testing.T) {
	t.Parallel()
	e := newEnv(t, model.OpRunning)
	if err := e.block(t.Context(), e.lease, model.BlockDrift, 0); err != nil {
		t.Fatal(err)
	}
	o, err := store.NewOwner(4950, 1, "exec-n")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.store.Acquire(t.Context(), pk, o, 12, "op-2"); err == nil {
		t.Fatal("a BLOCKED service must refuse a new deploy")
	}
}

// A process that lost the lease cannot block: the fence rejects the whole write.
func TestBlockWithLostLeaseWritesNothing(t *testing.T) {
	t.Parallel()
	e := newEnv(t, model.OpRunning)
	e.clock.Advance(store.LeaseDuration + time.Second)
	o, _ := store.NewOwner(4900, 1, "exec-z")
	if _, err := e.store.TakeOver(t.Context(), pk, o); err != nil {
		t.Fatal(err)
	}
	err := e.block(t.Context(), e.lease, model.BlockAWSError, 1)
	if !errors.Is(err, store.ErrLeaseLost) {
		t.Fatalf("err = %v, want ErrLeaseLost", err)
	}
	if st, op := e.state(), e.op(); st.Availability != model.AvailabilityBusy || op.Status != model.OpRunning || op.BlockReason != "" {
		t.Fatalf("nothing may change: %+v %+v", st, op)
	}
}

// A short lease still blocks: recording the block is a DynamoDB write, the 30 s
// margin protects AWS calls only.
func TestBlockWorksWithAShortLease(t *testing.T) {
	t.Parallel()
	e := newEnv(t, model.OpRunning)
	e.clock.Advance(store.LeaseDuration - 10*time.Second)
	if err := e.block(t.Context(), e.lease, model.BlockLeaseLost, 3); err != nil {
		t.Fatalf("block with 10 s left: %v", err)
	}
}

func TestBlockStatusRules(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		status model.OpStatus
		ok     bool
	}{
		{model.OpPending, true},
		{model.OpRunning, true},
		{model.OpRollingBack, true},
		{model.OpBlocked, false},
		{model.OpSucceeded, false},
		{model.OpRolledBack, false},
		{model.OpCancelled, false},
		{model.OpAdopted, false},
	} {
		t.Run(string(tc.status), func(t *testing.T) {
			t.Parallel()
			e := newEnv(t, tc.status)
			err := e.block(t.Context(), e.lease, model.BlockAWSError, 1)
			if tc.ok && err != nil {
				t.Fatalf("err = %v", err)
			}
			if !tc.ok {
				var nb *recover.NotBlockableError
				if !errors.Is(err, recover.ErrNotBlockable) || !errors.As(err, &nb) || nb.Status != tc.status {
					t.Fatalf("err = %v, want ErrNotBlockable for %s", err, tc.status)
				}
				if st := e.state(); st.Availability != model.AvailabilityBusy {
					t.Fatalf("STATE changed: %+v", st)
				}
			}
		})
	}
}

// A rollback that fails blocks too; the block does not touch the direction.
func TestBlockDuringRollbackKeepsDirection(t *testing.T) {
	t.Parallel()
	e := newEnv(t, model.OpRollingBack)
	if err := e.store.Do(t.Context(), store.UpdateRow(model.Key{PK: pk, SK: model.OpSK(opID)}, 1,
		[]store.Change{store.Set("direction", model.DirectionRollback)})); err != nil {
		t.Fatal(err)
	}
	if err := e.block(t.Context(), e.lease, model.BlockAWSError, 5); err != nil {
		t.Fatal(err)
	}
	if op := e.op(); op.Status != model.OpBlocked || op.Direction != model.DirectionRollback {
		t.Fatalf("OP = %+v: BLOCKED and still ROLLBACK", op)
	}
}

func TestBlockRejectsInvalidInput(t *testing.T) {
	t.Parallel()
	e := newEnv(t, model.OpRunning)
	for name, in := range map[string]recover.BlockInput{
		"unknown reason": {OpID: opID, Reason: "NOPE", Step: 1},
		"no reason":      {OpID: opID, Step: 1},
		"no op":          {Reason: model.BlockDrift},
		"negative step":  {OpID: opID, Reason: model.BlockDrift, Step: -1},
	} {
		if err := recover.Block(t.Context(), e.store, e.lease, in); !errors.Is(err, recover.ErrInvalidBlock) {
			t.Fatalf("%s: err = %v, want ErrInvalidBlock", name, err)
		}
	}
	// The op of the lease: blocking another op would leave STATE pointing at a different one.
	if err := recover.Block(t.Context(), e.store, e.lease, recover.BlockInput{OpID: "op-other", Reason: model.BlockDrift}); err == nil {
		t.Fatal("an op that is not the active one must be refused")
	}
	if st := e.state(); st.Availability != model.AvailabilityBusy {
		t.Fatalf("STATE changed: %+v", st)
	}
}

// Step 0 (blocked before any step: DRIFT, UNSUPPORTED_CHANGE) stores no step and
// clears a stale one from an earlier block of the same op (resumed, then blocked again).
func TestBlockWithoutStepStoresNoStep(t *testing.T) {
	t.Parallel()
	e := newEnv(t, model.OpRunning)
	if err := e.block(t.Context(), e.lease, model.BlockAWSResultUnknown, 3); err != nil {
		t.Fatal(err)
	}
	// What resume does (R3): back to RUNNING and BUSY under the same fence.
	if err := e.lease.TransactState(t.Context(), []store.Change{store.Set("availability", model.AvailabilityBusy)}, nil,
		store.UpdateRow(model.Key{PK: pk, SK: model.OpSK(opID)}, 2, []store.Change{store.Set("status", model.OpRunning)})); err != nil {
		t.Fatal(err)
	}
	if err := e.block(t.Context(), e.lease, model.BlockDrift, 0); err != nil {
		t.Fatal(err)
	}
	if op := e.op(); op.BlockedStep != 0 || op.BlockReason != model.BlockDrift {
		t.Fatalf("OP = %+v: the stale step 3 must be gone", op)
	}
}

// The answer of the block is lost and the retry finds our own write: success.
func TestBlockOwnReplayIsSuccess(t *testing.T) {
	t.Parallel()
	rec, ctx := telemetrytest.NewRecorder(t)
	e := newEnv(t, model.OpRunning)
	e.db.arm()
	ctx, end := telemetry.Start(ctx, telemetry.SpanRun)
	var err error
	func() {
		defer telemetry.EndWith(end, &err)()
		err = e.block(ctx, e.lease, model.BlockAWSResultUnknown, 2)
	}()
	if err != nil {
		t.Fatalf("own replay must succeed: %v", err)
	}
	if op := e.op(); op.Status != model.OpBlocked || op.Revision != 2 {
		t.Fatalf("OP = %+v", op)
	}
	sp := rec.One(t, telemetry.SpanRun)
	sp.RequireAttr(t, "db.own_write", true)
	sp.RequireAttr(t, "db.condition_failed", true) // own_write implies condition_failed
}

// Telemetry: Block opens no span of its own (G1 owns deploy and the event
// blocked); it annotates the db attributes on the span in the context.
func TestBlockAnnotatesDBInfoOnTheCallerSpan(t *testing.T) {
	t.Parallel()
	rec, ctx := telemetrytest.NewRecorder(t)
	e := newEnv(t, model.OpRunning)
	ctx, end := telemetry.Start(ctx, telemetry.SpanRun)
	var err error
	func() {
		defer telemetry.EndWith(end, &err)()
		err = e.block(ctx, e.lease, model.BlockCheckFailed, 3)
	}()
	if err != nil {
		t.Fatal(err)
	}
	sp := rec.One(t, telemetry.SpanRun)
	sp.RequireAttr(t, "db.transaction.items", int64(2)) // STATE + OP
	sp.RequireAttr(t, "db.own_write", false)
	sp.RequireAttr(t, "db.condition_failed", false)
	if got := len(rec.Spans()); got != 1 {
		t.Fatalf("spans = %d, want only the caller's: Block must not open spans", got)
	}
	telemetrytest.AssertNoValue(t, rec, "s3cr3t-sentinel")
}

func TestBlockErrorPathsCarryAClass(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		prep  func(e *env)
		in    recover.BlockInput
		class string
	}{
		"final op":       {func(*env) {}, recover.BlockInput{OpID: opID, Reason: model.BlockAWSError}, telemetry.ClassConflict},
		"invalid reason": {func(*env) {}, recover.BlockInput{OpID: opID, Reason: "NOPE"}, telemetry.ClassValidation},
		"lost lease": {func(e *env) {
			e.clock.Advance(store.LeaseDuration + time.Second)
			o, _ := store.NewOwner(4900, 1, "exec-z")
			if _, err := e.store.TakeOver(t.Context(), pk, o); err != nil {
				t.Fatal(err)
			}
		}, recover.BlockInput{OpID: opID, Reason: model.BlockAWSError, Step: 1}, telemetry.ClassConditionalFailed},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			rec, ctx := telemetrytest.NewRecorder(t)
			status := model.OpRunning
			if name == "final op" {
				status = model.OpSucceeded
			}
			e := newEnv(t, status)
			tc.prep(e)
			ctx, end := telemetry.Start(ctx, telemetry.SpanRun)
			var err error
			func() {
				defer telemetry.EndWith(end, &err)()
				err = recover.Block(ctx, e.store, e.lease, tc.in)
			}()
			if err == nil {
				t.Fatal("want an error")
			}
			sp := rec.One(t, telemetry.SpanRun)
			if sp.StatusCode != codes.Error {
				t.Fatal("the span must fail")
			}
			sp.RequireError(t, tc.class)
		})
	}
}

// status shows the reason in words and the suggested command, for each reason.
func TestDescribeEveryBlockReasonHasWords(t *testing.T) {
	t.Parallel()
	seen := map[string]model.BlockReason{}
	for _, r := range allReasons {
		d, ok := recover.Describe(r)
		if !ok {
			t.Fatalf("%s: no description", r)
		}
		if d.Reason != r || len(strings.Fields(d.Words)) < 4 || strings.Contains(d.Words, string(r)) {
			t.Fatalf("%s: words must be a sentence, not the code: %q", r, d.Words)
		}
		if other, dup := seen[d.Words]; dup {
			t.Fatalf("%s and %s share words", r, other)
		}
		seen[d.Words] = r
	}
	if _, ok := recover.Describe("NOPE"); ok {
		t.Fatal("an unknown reason has no description")
	}
	if _, ok := recover.Describe(""); ok {
		t.Fatal("an empty reason has no description")
	}
}

// allReasons enumerates the blockReason constants of model/enums.go (model has no
// list). Add a new constant here when the model gets one: the tests below then
// force Describe to cover it.
var allReasons = []model.BlockReason{
	model.BlockDrift, model.BlockUnsupportedChange, model.BlockAWSResultUnknown, model.BlockAWSError,
	model.BlockCheckFailed, model.BlockLeaseLost, model.BlockArtifactUnavailable, model.BlockIncompatibleExecutor,
	model.BlockCodeStorageQuota, model.BlockManualIntervention,
}

// The command per reason is the deliverable of R1. The SPEC fixes only
// ARTIFACT_UNAVAILABLE -> rollback, DRIFT -> adopt, AWS_ERROR and
// AWS_RESULT_UNKNOWN -> resume or rollback, UNSUPPORTED_CHANGE -> cancel; the
// rest is the author's decision, not fixed by the SPEC.
func TestDescribeCommandsTable(t *testing.T) {
	t.Parallel()
	const dd = "draft-deploy "
	for _, tc := range []struct {
		reason  model.BlockReason
		command string
		alts    []string
	}{
		{model.BlockDrift, dd + "adopt", []string{dd + "cancel"}},
		{model.BlockUnsupportedChange, dd + "cancel", nil},
		{model.BlockAWSResultUnknown, dd + "resume", []string{dd + "rollback"}},
		{model.BlockAWSError, dd + "resume", []string{dd + "rollback"}},
		{model.BlockCheckFailed, dd + "rollback", []string{dd + "resume"}},
		{model.BlockLeaseLost, dd + "resume", []string{dd + "rollback"}},
		{model.BlockArtifactUnavailable, dd + "rollback", []string{dd + "adopt"}},
		{model.BlockIncompatibleExecutor, dd + "resume", []string{dd + "rollback"}},
		{model.BlockCodeStorageQuota, dd + "resume", []string{dd + "rollback"}},
		{model.BlockManualIntervention, dd + "resume", []string{dd + "rollback", dd + "adopt"}},
	} {
		d, ok := recover.Describe(tc.reason)
		if !ok {
			t.Fatalf("%s: no description", tc.reason)
		}
		if d.Command != tc.command || !slices.Equal(d.Alternatives, tc.alts) {
			t.Errorf("%s: command %q alternatives %q, want %q %q", tc.reason, d.Command, d.Alternatives, tc.command, tc.alts)
		}
	}
}

// Describe covers exactly the reasons of the model: no missing and no extra.
func TestDescribeCoversTheWholeEnum(t *testing.T) {
	t.Parallel()
	got := recover.DescribedReasons()
	if len(got) != len(allReasons) {
		t.Fatalf("described %d reasons, model has %d", len(got), len(allReasons))
	}
	for _, r := range allReasons {
		if !slices.Contains(got, r) {
			t.Errorf("%s is not described", r)
		}
	}
}

// Block refuses unless STATE is BUSY for this op: nothing is written.
func TestBlockRefusesWhenStateIsNotBusy(t *testing.T) {
	t.Parallel()
	for _, av := range []model.Availability{model.AvailabilityAvailable, model.AvailabilityBlocked} {
		t.Run(string(av), func(t *testing.T) {
			t.Parallel()
			e := newEnv(t, model.OpRunning)
			if err := e.lease.TransactState(t.Context(), []store.Change{store.Set("availability", av)}, nil); err != nil {
				t.Fatal(err)
			}
			err := e.block(t.Context(), e.lease, model.BlockAWSError, 1)
			if !errors.Is(err, store.ErrTransactionCanceled) {
				t.Fatalf("err = %v, want ErrTransactionCanceled", err)
			}
			if st, op := e.state(), e.op(); st.Availability != av || op.Status != model.OpRunning || op.Revision != 1 || op.BlockReason != "" {
				t.Fatalf("nothing may change: %+v %+v", st, op)
			}
		})
	}
}

// The OP changes between the read and the write: the revision is stale, the
// condition fails and neither row is written.
func TestBlockWithAStaleOpRevisionWritesNothing(t *testing.T) {
	t.Parallel()
	e := newEnv(t, model.OpRunning)
	e.db.before = func() {
		// another process: a second Store (one write gate each), as it is in production
		other, err := store.New(e.ddb, table, store.WithClock(e.clock.Now))
		if err != nil {
			t.Error(err)
			return
		}
		err = other.Do(context.Background(), store.UpdateRow(model.Key{PK: pk, SK: model.OpSK(opID)}, 1,
			[]store.Change{store.Set("phase", model.PhaseReconciling)}))
		if err != nil {
			t.Error(err)
		}
	}
	err := e.block(t.Context(), e.lease, model.BlockAWSError, 1)
	if !errors.Is(err, store.ErrTransactionCanceled) {
		t.Fatalf("err = %v, want ErrTransactionCanceled", err)
	}
	if st, op := e.state(), e.op(); st.Availability != model.AvailabilityBusy || op.Status != model.OpRunning || op.Revision != 2 || op.BlockReason != "" || op.BlockedAt != 0 {
		t.Fatalf("nothing of the block may be written: %+v %+v", st, op)
	}
}

// STATE reserved by an onboarding that died (op-0) has no OP row: a clear error,
// nothing written, class not_found.
func TestBlockOnAnInterruptedOnboardingExplainsItself(t *testing.T) {
	t.Parallel()
	rec, ctx := telemetrytest.NewRecorder(t)
	e := newBareEnv(t, "op-0")
	ctx, end := telemetry.Start(ctx, telemetry.SpanRun)
	var err error
	func() {
		defer telemetry.EndWith(end, &err)()
		err = recover.Block(ctx, e.store, e.lease, recover.BlockInput{OpID: "op-0", Reason: model.BlockManualIntervention})
	}()
	if !errors.Is(err, store.ErrNotFound) || !strings.Contains(err.Error(), "op-0 has no OP row (onboarding interrupted?); nothing to block") {
		t.Fatalf("err = %v", err)
	}
	if st := e.state(); st.Availability != model.AvailabilityBusy || st.ActiveOperationID != "op-0" {
		t.Fatalf("STATE changed: %+v", st)
	}
	rec.One(t, telemetry.SpanRun).RequireError(t, telemetry.ClassNotFound)
}

// The detail of the block (for a drift: function, field, old and new value) is written with the reason, bounded, and a block without
// one leaves none behind.
func TestBlockWritesTheBoundedDetail(t *testing.T) {
	t.Parallel()
	e := newEnv(t, model.OpRunning)
	long := strings.Repeat("x", recover.MaxBlockDetail+100)
	if err := recover.Block(t.Context(), e.store, e.lease, recover.BlockInput{OpID: opID, Reason: model.BlockDrift, Detail: long}); err != nil {
		t.Fatal(err)
	}
	if got := e.op().BlockDetail; got != long[:recover.MaxBlockDetail] {
		t.Fatalf("BlockDetail has %d bytes, want %d", len(got), recover.MaxBlockDetail)
	}
	e2 := newEnv(t, model.OpRunning)
	if err := e2.block(t.Context(), e2.lease, model.BlockDrift, 0); err != nil {
		t.Fatal(err)
	}
	if got := e2.op().BlockDetail; got != "" {
		t.Fatalf("BlockDetail = %q, want none", got)
	}
}
