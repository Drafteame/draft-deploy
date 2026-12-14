package recover

// T1d (DEV-852), chaos annex "4. Races on STATE", rows CH-04.3 to CH-04.6 at the
// command level (Takeover, Block, the status reader). The store-level halves of
// the same rows live in internal/recovery/store/race_test.go (S7) and
// internal/recovery/run/chaos_state_races_test.go (CH-04.1, .2, .7 to .10).
//
// Every test makes the processes collide for real: they run in their own
// goroutines, read, stop at a gate and are released together (or in a chosen
// order), and the test asserts the outcome of the annex: a single winner, the
// lease epoch, no half-written rows. Nothing sleeps; time moves with the clock.

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"

	"github.com/Drafteame/draft-deploy/internal/recovery/awsapi"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/store"
	"github.com/Drafteame/draft-deploy/internal/recovery/testkit/fakes"
	"github.com/Drafteame/draft-deploy/internal/recovery/testkit/fault"
)

const chaosWait = 20 * time.Second

// chaosRecv waits for a channel with a watchdog so a bug fails instead of hanging.
func chaosRecv(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(chaosWait):
		t.Fatalf("timed out waiting for %s", what)
	}
}

// chaosOwner is a distinct process (another run) for every n.
func chaosOwner(t *testing.T, n int) store.Owner {
	t.Helper()
	o, err := store.NewOwner(int64(4900+n), 1, "chaos-exec-"+string(rune('a'+n)))
	if err != nil {
		t.Fatal(err)
	}
	return o
}

// chaosBusyFixture is newTakeoverFixture without the block: the service is BUSY
// with OP op-X RUNNING, held by exec-1 (run 4821/1, which GitHub says ended) at
// epoch 1, and the lease has expired.
func chaosBusyFixture(t *testing.T) *takeoverFixture {
	t.Helper()
	clock := &takeoverClock{t: time.UnixMilli(1_700_000_000_000)}
	db := &countingDB{DynamoDB: fault.NewDynamoDB(testTable)}
	st, err := store.New(db, testTable, store.WithClock(clock.Now))
	if err != nil {
		t.Fatal(err)
	}
	f := &takeoverFixture{st: st, db: db, clock: clock, gh: &countingGitHub{GitHub: fakes.NewGitHub()}}
	ctx := t.Context()
	if err := st.Do(ctx, store.Create(model.State{Key: model.Key{PK: testPK, SK: model.SKState}, Availability: model.AvailabilityAvailable, Generation: 3})); err != nil {
		t.Fatal(err)
	}
	if f.old, err = st.Acquire(ctx, testPK, chaosOwner(t, 0), 3, testOpID); err != nil {
		t.Fatal(err)
	}
	if err := f.old.Transact(ctx,
		store.Create(model.Op{Key: model.Key{PK: testPK, SK: model.OpSK(testOpID)}, Kind: model.OpKindDeploy, Status: model.OpRunning,
			Phase: model.PhaseUpdatingPublishedConfig, Direction: model.DirectionForward, Revision: 1, BaseGeneration: 3, ReleaseSHA: releaseSHAForTests}),
		store.Create(model.Step{Key: model.Key{PK: testPK, SK: model.StepSK(testOpID, 1)}, Kind: model.StepUpdateCode, Status: model.StepConfirmed, LeaseEpoch: 1}),
	); err != nil {
		t.Fatal(err)
	}
	clock.Advance(store.LeaseDuration + time.Second)
	// The run of the old process is 4900/1 (chaosOwner 0).
	f.gh.SetRun(takeoverRepo, 4900, 1, awsapi.RunCompleted)
	f.in = TakeoverInput{PK: testPK, Repo: takeoverRepo, Owner: chaosOwner(t, 1), PollEvery: time.Second, WaitMax: 3 * time.Second,
		Sleep: func(context.Context, time.Duration) error { return nil }}
	f.db.writes.Store(0)
	return f
}

// gatedStore holds a Takeover after its read of STATE until the test lets it go.
// arrived is closed when the takeover holds what it read.
type gatedStore struct {
	*store.Store
	arrived chan struct{}
	release <-chan struct{}
	once    sync.Once
}

func (g *gatedStore) GetState(ctx context.Context, pk string) (model.State, error) {
	s, err := g.Store.GetState(ctx, pk)
	if err != nil {
		return s, err
	}
	g.once.Do(func() {
		close(g.arrived)
		select {
		case <-g.release:
		case <-ctx.Done():
		}
	})
	return s, nil
}

func chaosSteps(t *testing.T, f *takeoverFixture) []model.Step {
	t.Helper()
	rows, err := f.st.ListSteps(t.Context(), testPK, testOpID)
	if err != nil {
		t.Fatal(err)
	}
	return rows
}

func countKind(rows []model.Step, k model.StepKind) int {
	n := 0
	for _, r := range rows {
		if r.Kind == k {
			n++
		}
	}
	return n
}

// CH-04.3: two takeovers read turn 1 at the same time and both write "turn 2 if
// it is still turn 1": exactly one gets in; the other is told the state changed.
func TestChaos_CH04_3_two_takeovers_at_once(t *testing.T) {
	t.Parallel()
	for i := range 10 { // the scheduler picks the order: repeat to cover both
		f := chaosBusyFixture(t)
		owners := []store.Owner{chaosOwner(t, 1), chaosOwner(t, 2)}
		release := make(chan struct{})
		gs := make([]*gatedStore, 2)
		errs := make([]error, 2)
		results := make([]TakeoverResult, 2)
		var wg sync.WaitGroup
		for j := range gs {
			gs[j] = &gatedStore{Store: f.st, arrived: make(chan struct{}), release: release}
			wg.Add(1)
			go func() {
				defer wg.Done()
				in := f.in
				in.Owner = owners[j]
				results[j], errs[j] = Takeover(t.Context(), gs[j], f.gh, in)
			}()
		}
		for j := range gs {
			chaosRecv(t, gs[j].arrived, "a takeover to read STATE") // both decided from the same photograph
		}
		close(release)
		wg.Wait()

		win, wins := -1, 0
		for j, err := range errs {
			if err == nil {
				win, wins = j, wins+1
			}
		}
		if wins != 1 {
			t.Fatalf("iteration %d: %d takeovers won, want exactly 1 (%v)", i, wins, errs)
		}
		if lose := 1 - win; !errors.Is(errs[lose], ErrTakeoverConflict) {
			t.Fatalf("iteration %d: loser err = %v, want ErrTakeoverConflict (stopped by the write, not by a pre-check)", i, errs[lose])
		}
		st := f.state(t)
		if st.LeaseOwner != owners[win].Name || st.LeaseEpoch != 2 || results[win].Lease.Epoch != 2 {
			t.Fatalf("iteration %d: STATE = %+v, want the winner at epoch 2 (once)", i, st)
		}
		steps := chaosSteps(t, f)
		if got := countKind(steps, model.StepTakeover); got != 1 || len(steps) != 2 {
			t.Fatalf("iteration %d: %d TAKEOVER steps among %d, want 1 among 2", i, got, len(steps))
		}
		op, err := f.st.GetOp(t.Context(), testPK, testOpID)
		if err != nil || op.Phase != model.PhaseReconciling || op.Revision != 2 {
			t.Fatalf("iteration %d: OP = %+v (%v), want RECONCILING at revision 2 (written once)", i, op, err)
		}
	}
}

// CH-04.4: the old process renews just when another takes over. Whoever enters
// first wins: if the takeover did, the renewal fails and the old process stops;
// if the renewal did, the takeover fails and writes nothing.
func TestChaos_CH04_4_renewal_vs_takeover(t *testing.T) {
	t.Parallel()

	// requireStopped: the old process knows it lost: it cannot renew, write or touch AWS any more.
	requireStopped := func(t *testing.T, f *takeoverFixture) {
		t.Helper()
		if err := f.old.Guard(); !errors.Is(err, store.ErrLeaseLost) {
			t.Fatalf("old Guard (the gate before every AWS call) = %v, want ErrLeaseLost", err)
		}
		if err := f.old.GuardWrite(); !errors.Is(err, store.ErrLeaseLost) {
			t.Fatalf("old GuardWrite = %v, want ErrLeaseLost", err)
		}
		if err := f.old.Renew(t.Context()); !errors.Is(err, store.ErrLeaseLost) {
			t.Fatalf("old Renew = %v, want ErrLeaseLost", err)
		}
	}

	t.Run("the takeover entered first: the renewal fails and the old process stops", func(t *testing.T) {
		t.Parallel()
		f := chaosBusyFixture(t)
		res, err := Takeover(t.Context(), f.st, f.gh, f.in)
		if err != nil {
			t.Fatal(err)
		}
		if err := f.old.Renew(t.Context()); !errors.Is(err, store.ErrLeaseLost) {
			t.Fatalf("renew after the takeover = %v, want ErrLeaseLost", err)
		}
		requireStopped(t, f)
		if st := f.state(t); st.LeaseOwner != f.in.Owner.Name || st.LeaseEpoch != 2 || res.Lease.Epoch != 2 {
			t.Fatalf("STATE = %+v: the failed renewal must not touch the takeover's lease", st)
		}
		// The fence also stops every other write of the old process.
		if err := f.old.Transact(t.Context(), store.Create(model.Step{Key: model.Key{PK: testPK, SK: model.StepSK(testOpID, 9)}, Kind: model.StepUpdateCode, Status: model.StepIntent, LeaseEpoch: 1})); err == nil {
			t.Fatal("the old process wrote a step after losing the lease")
		}
		if got := len(chaosSteps(t, f)); got != 2 {
			t.Fatalf("%d steps, want 2 (the confirmed one and TAKEOVER)", got)
		}
	})

	t.Run("the renewal entered first: the takeover fails and writes nothing", func(t *testing.T) {
		t.Parallel()
		f := chaosBusyFixture(t)
		h := &hookStore{Store: f.st}
		h.afterGetState = func() {
			h.afterGetState = nil
			if err := f.old.Renew(t.Context()); err != nil {
				t.Errorf("renew: %v", err)
			}
		}
		if _, err := Takeover(t.Context(), h, f.gh, f.in); !errors.Is(err, ErrTakeoverConflict) {
			t.Fatalf("err = %v, want ErrTakeoverConflict", err)
		}
		if st := f.state(t); st.LeaseOwner != f.old.Owner || st.LeaseEpoch != 1 || st.LeaseExpiresAt <= f.clock.Now().UnixMilli() {
			t.Fatalf("STATE = %+v, want the old owner at epoch 1 with a renewed lease", st)
		}
		if err := f.old.Guard(); err != nil {
			t.Fatalf("the old process lost nothing and must go on: %v", err)
		}
		if got := len(chaosSteps(t, f)); got != 1 {
			t.Fatalf("%d steps, want 1: the losing takeover wrote none", got)
		}
		if op, _ := f.st.GetOp(t.Context(), testPK, testOpID); op.Phase != model.PhaseUpdatingPublishedConfig || op.Revision != 1 {
			t.Fatalf("OP = %+v: the losing takeover changed it", op)
		}
	})

	t.Run("both at the same instant: exactly one enters", func(t *testing.T) {
		t.Parallel()
		for i := range 20 {
			f := chaosBusyFixture(t)
			release := make(chan struct{})
			g := &gatedStore{Store: f.st, arrived: make(chan struct{}), release: release}
			var (
				takeErr, renewErr error
				wg                sync.WaitGroup
			)
			wg.Add(1)
			go func() {
				defer wg.Done()
				_, takeErr = Takeover(t.Context(), g, f.gh, f.in)
			}()
			chaosRecv(t, g.arrived, "the takeover to read STATE")
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-release
				renewErr = f.old.Renew(t.Context())
			}()
			close(release)
			wg.Wait()

			tookOver, renewed := takeErr == nil, renewErr == nil
			if tookOver == renewed {
				t.Fatalf("iteration %d: takeover err = %v, renew err = %v: exactly one must enter", i, takeErr, renewErr)
			}
			st := f.state(t)
			if tookOver {
				if !errors.Is(renewErr, store.ErrLeaseLost) || st.LeaseOwner != f.in.Owner.Name || st.LeaseEpoch != 2 {
					t.Fatalf("iteration %d: renew err = %v, STATE = %+v", i, renewErr, st)
				}
				requireStopped(t, f)
			} else {
				if !errors.Is(takeErr, ErrTakeoverConflict) || st.LeaseOwner != f.old.Owner || st.LeaseEpoch != 1 {
					t.Fatalf("iteration %d: takeover err = %v, STATE = %+v", i, takeErr, st)
				}
				if got := len(chaosSteps(t, f)); got != 1 {
					t.Fatalf("iteration %d: %d steps, want 1", i, got)
				}
			}
		}
	})
}

// CH-04.5: blocking (OP and STATE) and a takeover (STATE, OP and a step) each
// write all their rows in one transaction: whichever way they collide, every row
// of each is applied or none.
func TestChaos_CH04_5_block_vs_takeover_all_rows_or_none(t *testing.T) {
	t.Parallel()
	for _, ord := range []string{"block first", "takeover first", "together"} {
		t.Run(ord, func(t *testing.T) {
			t.Parallel()
			for i := range 10 {
				f := chaosBusyFixture(t)
				release := make(chan struct{})
				g := &gatedStore{Store: f.st, arrived: make(chan struct{}), release: release}
				var (
					takeErr, blockErr error
					wg                sync.WaitGroup
				)
				block := func() {
					blockErr = Block(t.Context(), f.st, f.old, BlockInput{OpID: testOpID, Reason: model.BlockCheckFailed, Step: 1})
				}
				wg.Add(1)
				go func() {
					defer wg.Done()
					_, takeErr = Takeover(t.Context(), g, f.gh, f.in)
				}()
				chaosRecv(t, g.arrived, "the takeover to read STATE")
				switch ord {
				case "block first":
					block() // done before the takeover is allowed to read the OP and write
					close(release)
				case "takeover first":
					close(release)
					wg.Wait()
					block()
				default:
					wg.Add(1)
					go func() {
						defer wg.Done()
						<-release
						block()
					}()
					close(release)
				}
				wg.Wait()

				st := f.state(t)
				op, err := f.st.GetOp(t.Context(), testPK, testOpID)
				if err != nil {
					t.Fatal(err)
				}
				steps := chaosSteps(t, f)

				// The block: STATE and OP move together (a cut between them is impossible).
				blocked := blockErr == nil
				if blocked != (st.Availability == model.AvailabilityBlocked) || blocked != (op.Status == model.OpBlocked) {
					t.Fatalf("%s #%d: STATE and OP disagree: block err %v, state %+v, op %+v", ord, i, blockErr, st, op)
				}
				if blocked && (op.BlockReason != model.BlockCheckFailed || op.BlockedStep != 1) {
					t.Fatalf("%s #%d: the block is half written: %+v", ord, i, op)
				}
				if !blocked && (op.BlockReason != "" || op.BlockedStep != 0) {
					t.Fatalf("%s #%d: a rejected block left residue in OP: %+v", ord, i, op)
				}
				// The takeover: lease, OP phase and the TAKEOVER step move together.
				tookOver := takeErr == nil
				hasStep := countKind(steps, model.StepTakeover) == 1
				if tookOver != hasStep || tookOver != (st.LeaseEpoch == 2 && st.LeaseOwner == f.in.Owner.Name) || tookOver != (op.Phase == model.PhaseReconciling) {
					t.Fatalf("%s #%d: the takeover is half written: err %v, state %+v, op %+v, steps %d", ord, i, takeErr, st, op, len(steps))
				}
				switch ord {
				case "takeover first":
					if !tookOver || blocked || !errors.Is(blockErr, store.ErrLeaseLost) {
						t.Fatalf("takeover first: takeover err %v, block err %v; want the block refused by the fence", takeErr, blockErr)
					}
				case "block first":
					// The block does not change the fence: the takeover then enters on top of the blocked service.
					if !blocked || !tookOver {
						t.Fatalf("block first: block err %v, takeover err %v", blockErr, takeErr)
					}
				default:
					if !blocked && !tookOver {
						t.Fatalf("together: both lost (block %v, takeover %v): the fence must let one in", blockErr, takeErr)
					}
				}
			}
		})
	}
}

// readAudit records every read that reaches DynamoDB and the ones that did not
// ask for a consistent read.
type readAudit struct {
	awsapi.DynamoDB
	reads, weak atomic.Int64
}

func (a *readAudit) GetItem(ctx context.Context, in *dynamodb.GetItemInput, o ...func(*dynamodb.Options)) (*dynamodb.GetItemOutput, error) {
	a.reads.Add(1)
	if !aws.ToBool(in.ConsistentRead) {
		a.weak.Add(1)
	}
	return a.DynamoDB.GetItem(ctx, in, o...)
}

func (a *readAudit) Query(ctx context.Context, in *dynamodb.QueryInput, o ...func(*dynamodb.Options)) (*dynamodb.QueryOutput, error) {
	a.reads.Add(1)
	if !aws.ToBool(in.ConsistentRead) {
		a.weak.Add(1)
	}
	return a.DynamoDB.Query(ctx, in, o...)
}

// CH-04.6: every read of STATE or OP that decides something is consistent, and
// a decision taken from an old read is stopped by the conditional write.
func TestChaos_CH04_6_decision_from_a_stale_read(t *testing.T) {
	t.Parallel()

	t.Run("takeover and status read consistently", func(t *testing.T) {
		t.Parallel()
		f := chaosBusyFixture(t)
		audit := &readAudit{DynamoDB: f.db}
		st, err := store.New(audit, testTable, store.WithClock(f.clock.Now))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := Takeover(t.Context(), st, f.gh, f.in); err != nil {
			t.Fatal(err)
		}
		afterTakeover := audit.reads.Load()
		if afterTakeover == 0 {
			t.Fatal("the takeover read nothing")
		}
		rd := NewStatusReader(st, nil, testTable, f.clock.Now)
		if _, err := rd.Service(t.Context(), StatusRequest{Account: "123456789012", Region: "us-east-1", Service: "svc", Stage: "dev"}); err != nil {
			t.Fatal(err)
		}
		if audit.reads.Load() <= afterTakeover {
			t.Fatal("status read nothing")
		}
		if n := audit.weak.Load(); n != 0 {
			t.Fatalf("%d of %d reads were eventually consistent: a decision could be taken from an old row", n, audit.reads.Load())
		}
	})

	t.Run("the old read slips through and the conditional write stops it", func(t *testing.T) {
		t.Parallel()
		f := chaosBusyFixture(t)
		stale := f.state(t) // a photograph of "exec-1, epoch 1, expired"
		other := chaosOwner(t, 2)
		if _, err := f.st.TakeOver(t.Context(), testPK, other); err != nil { // the table moves on
			t.Fatal(err)
		}
		h := &staleStore{Store: f.st, state: stale}
		if _, err := Takeover(t.Context(), h, f.gh, f.in); !errors.Is(err, ErrTakeoverConflict) {
			t.Fatalf("err = %v, want ErrTakeoverConflict", err)
		}
		st := f.state(t)
		if st.LeaseOwner != other.Name || st.LeaseEpoch != 2 {
			t.Fatalf("STATE = %+v: the decision from an old read changed the table", st)
		}
		if got := countKind(chaosSteps(t, f), model.StepTakeover); got != 0 {
			t.Fatalf("%d TAKEOVER steps written by a stopped decision", got)
		}
	})
}
