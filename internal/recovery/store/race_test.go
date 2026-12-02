package store

// S7: one test per row of "4. Carreras sobre STATE" of the chaos annex (PLAN,
// Anexo A, CH-04.1 to CH-04.9). Every test makes two (or three) processes
// collide for real:
//
//   - each process runs the production code path in its own goroutine, reads
//     what it needs (consistently) and stops at a gate just before its first
//     write reaches DynamoDB;
//   - the test waits, with a channel, until every process is at its gate (so
//     all of them decided from the same photograph of the table) and then lets
//     the writes go: together (the fake serialises them, in whatever order the
//     scheduler picks) or one after the other in a chosen order, which pins
//     down which condition rejects the loser;
//   - nothing sleeps: processes are synchronised with channels and barriers, and
//     time moves only with the injected clock.
//
// Each process has its own telemetrytest recorder: the loser must end with
// error.class conditional_failed and db.condition_failed, the winner with none
// (or, when its write was answered by the own-write check, with db.own_write and
// db.condition_failed, CONTRACTS "DBInfo"), no span stays open, and no sentinel
// secret reaches a span.

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"go.opentelemetry.io/otel/codes"

	"github.com/Drafteame/draft-deploy/internal/recovery/awsapi"
	"github.com/Drafteame/draft-deploy/internal/recovery/baseline"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry/telemetrytest"
	fakeddb "github.com/Drafteame/draft-deploy/internal/recovery/testkit/fault"
)

// Sentinels that must never reach telemetry: the execution id inside every
// owner name and the request id behind REQUEST#<hash>.
const (
	raceSecretExec    = "SENTINEL-exec-s3cr3t"
	raceSecretRequest = "SENTINEL-request-s3cr3t"
)

type raceProcKey struct{}

// asProc names the process that owns ctx: the gate holds the writes of a named
// process only.
func asProc(ctx context.Context, name string) context.Context {
	return context.WithValue(ctx, raceProcKey{}, name)
}

// gate stops the first write of one process until the test lets it go.
type gate struct {
	arrived chan struct{} // closed when the process is about to write
	release chan struct{} // closed by the test to let the write go
	done    chan struct{} // closed when that write returned
	taken   atomic.Bool
}

// gateDB is the barrier: it holds the first write (PutItem, UpdateItem or
// TransactWriteItems) of every process registered with hold. Reads are never
// held, so a process always reads before it reaches its gate.
type gateDB struct {
	awsapi.DynamoDB
	mu    sync.Mutex
	gates map[string]*gate
}

func (d *gateDB) hold(name string) *gate {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.gates == nil {
		d.gates = map[string]*gate{}
	}
	g := &gate{arrived: make(chan struct{}), release: make(chan struct{}), done: make(chan struct{})}
	d.gates[name] = g
	return g
}

// enter blocks the first write of a held process and returns what to run when
// that write returned.
func (d *gateDB) enter(ctx context.Context) func() {
	name, _ := ctx.Value(raceProcKey{}).(string)
	d.mu.Lock()
	g := d.gates[name]
	d.mu.Unlock()
	if g == nil || !g.taken.CompareAndSwap(false, true) {
		return func() {}
	}
	close(g.arrived)
	select {
	case <-g.release:
	case <-ctx.Done():
	}
	return func() { close(g.done) }
}

func (d *gateDB) PutItem(ctx context.Context, in *dynamodb.PutItemInput, o ...func(*dynamodb.Options)) (*dynamodb.PutItemOutput, error) {
	defer d.enter(ctx)()
	return d.DynamoDB.PutItem(ctx, in, o...)
}

func (d *gateDB) UpdateItem(ctx context.Context, in *dynamodb.UpdateItemInput, o ...func(*dynamodb.Options)) (*dynamodb.UpdateItemOutput, error) {
	defer d.enter(ctx)()
	return d.DynamoDB.UpdateItem(ctx, in, o...)
}

func (d *gateDB) TransactWriteItems(ctx context.Context, in *dynamodb.TransactWriteItemsInput, o ...func(*dynamodb.Options)) (*dynamodb.TransactWriteItemsOutput, error) {
	defer d.enter(ctx)()
	return d.DynamoDB.TransactWriteItems(ctx, in, o...)
}

// retryAppliedDB emulates, for the named processes, the SDK retrying a request
// whose response was lost: the first write is applied, the answer is dropped
// and the same request is sent again, so the process sees the answer of the
// second attempt (a failed condition, because the first one was applied).
type retryAppliedDB struct {
	awsapi.DynamoDB
	procs map[string]bool
	mu    sync.Mutex
	used  map[string]bool
}

func (r *retryAppliedDB) first(ctx context.Context) bool {
	name, _ := ctx.Value(raceProcKey{}).(string)
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.procs[name] || r.used[name] {
		return false
	}
	if r.used == nil {
		r.used = map[string]bool{}
	}
	r.used[name] = true
	return true
}

func (r *retryAppliedDB) PutItem(ctx context.Context, in *dynamodb.PutItemInput, o ...func(*dynamodb.Options)) (*dynamodb.PutItemOutput, error) {
	out, err := r.DynamoDB.PutItem(ctx, in, o...)
	if err != nil || !r.first(ctx) {
		return out, err
	}
	return r.DynamoDB.PutItem(ctx, in, o...)
}

func (r *retryAppliedDB) UpdateItem(ctx context.Context, in *dynamodb.UpdateItemInput, o ...func(*dynamodb.Options)) (*dynamodb.UpdateItemOutput, error) {
	out, err := r.DynamoDB.UpdateItem(ctx, in, o...)
	if err != nil || !r.first(ctx) {
		return out, err
	}
	return r.DynamoDB.UpdateItem(ctx, in, o...)
}

func (r *retryAppliedDB) TransactWriteItems(ctx context.Context, in *dynamodb.TransactWriteItemsInput, o ...func(*dynamodb.Options)) (*dynamodb.TransactWriteItemsOutput, error) {
	out, err := r.DynamoDB.TransactWriteItems(ctx, in, o...)
	if err != nil || !r.first(ctx) {
		return out, err
	}
	return r.DynamoDB.TransactWriteItems(ctx, in, o...)
}

// raceEnv is a Store over fake -> guardDB (rules 1, 3 and 4 asserted on every
// request) -> retryAppliedDB -> gateDB.
type raceEnv struct {
	t     *testing.T
	s     *Store
	clock *leaseClock
	gate  *gateDB
	guard *guardDB
}

// newRaceEnv builds the store. retry names the processes whose first write is
// applied and then retried by the "SDK" (CH-04.7).
func newRaceEnv(t *testing.T, retry ...string) *raceEnv {
	t.Helper()
	clock := &leaseClock{t: testNow}
	guard := &guardDB{t: t, inner: fakeddb.NewDynamoDB(testTable)}
	procs := map[string]bool{}
	for _, n := range retry {
		procs[n] = true
	}
	gdb := &gateDB{DynamoDB: &retryAppliedDB{DynamoDB: guard, procs: procs}}
	s, err := New(gdb, testTable, WithClock(clock.Now))
	if err != nil {
		t.Fatal(err)
	}
	// One Store stands for several processes here, which hold their writes at the DynamoDB client to make
	// them collide: the in-process write gate belongs to ONE process, so it is off for this environment.
	s.writeGate = nil
	return &raceEnv{t: t, s: s, clock: clock, gate: gdb, guard: guard}
}

// raceProc is one process of a race: its context carries its name (for the gate)
// and its own recorder.
type raceProc struct {
	name string
	rec  *telemetrytest.Recorder
	ctx  context.Context
}

func (e *raceEnv) proc(name string) *raceProc {
	rec, ctx := telemetrytest.NewRecorder(e.t)
	return &raceProc{name: name, rec: rec, ctx: asProc(ctx, name)}
}

// recv waits for a channel with a watchdog, so a bug fails the test instead of
// hanging it (it is a deadline, not a pause: nothing waits for it to expire).
func recv(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(20 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
	}
}

// collide runs body(i) for every process at the same time and makes their first
// writes collide: all processes read, all stop at the gate, then the writes are
// released. first is the name of the process whose write goes first and fully
// completes before the others are released; "" releases every write at once.
func (e *raceEnv) collide(first string, ps []*raceProc, body func(i int)) {
	e.t.Helper()
	gates := make([]*gate, len(ps))
	for i, p := range ps {
		gates[i] = e.gate.hold(p.name)
	}
	var wg sync.WaitGroup
	for i := range ps {
		wg.Add(1)
		go func() {
			defer wg.Done()
			body(i)
		}()
	}
	for i, p := range ps {
		recv(e.t, gates[i].arrived, p.name+" to reach its write")
	}
	if first == "" {
		for _, g := range gates {
			close(g.release)
		}
	} else {
		for i, p := range ps {
			if p.name == first {
				close(gates[i].release)
				recv(e.t, gates[i].done, first+"'s write to return")
			}
		}
		for i, p := range ps {
			if p.name != first {
				close(gates[i].release)
			}
		}
	}
	wg.Wait()
}

// raceOrders are the ways the two writes of A and B can reach DynamoDB.
var raceOrders = []struct{ name, first string }{
	{"together", ""},
	{"A first", "A"},
	{"B first", "B"},
}

// raceOwner is a unique owner whose execution id is a secret sentinel.
func raceOwner(t *testing.T, n int) Owner {
	t.Helper()
	o, err := NewOwner(int64(5100+n), 1, raceSecretExec+"-"+string(rune('a'+n)))
	if err != nil {
		t.Fatal(err)
	}
	return o
}

// inSpan is what the owner of a span (G1, X1, R2...) does around a store write:
// open the span, run the write, annotate it with DBInfo and end it with the error.
func inSpan(p *raceProc, name telemetry.SpanName, write func(ctx context.Context) (WriteInfo, error)) (err error) {
	ctx, end := telemetry.Start(p.ctx, name)
	defer telemetry.EndWith(end, &err)()
	info, err := write(ctx)
	annotateDB(ctx, info, err)
	return err
}

// requireLoser: the loser's span carries conditional_failed and a refused write.
func requireLoser(t *testing.T, sp telemetrytest.Span) {
	t.Helper()
	sp.RequireError(t, telemetry.ClassConditionalFailed)
	sp.RequireAttr(t, "db.condition_failed", true)
	sp.RequireAttr(t, "db.own_write", false)
}

// requireWinner: the winner's span has no error and no failed condition.
func requireWinner(t *testing.T, sp telemetrytest.Span) {
	t.Helper()
	if sp.StatusCode == codes.Error {
		t.Fatalf("span %q failed although its write won", sp.Name)
	}
	sp.RequireAttr(t, "db.condition_failed", false)
	sp.RequireAttr(t, "db.own_write", false)
}

func requireNoLeak(t *testing.T, ps []*raceProc, secrets ...string) {
	t.Helper()
	secrets = append(secrets, raceSecretExec)
	for _, p := range ps {
		telemetrytest.AssertNoValue(t, p.rec, secrets...)
	}
}

// pickWinner returns the index of the only process whose err is nil and the
// index of the other one.
func pickWinner(t *testing.T, first string, ps []*raceProc, errs []error) (win, lose int) {
	t.Helper()
	n := 0
	for i, err := range errs {
		if err == nil {
			win, n = i, n+1
		}
	}
	if n != 1 {
		t.Fatalf("exactly one process must win, got %d (%v)", n, errs)
	}
	if first != "" && ps[win].name != first {
		t.Fatalf("%s went first and must win, but %s did (errors %v)", first, ps[win].name, errs)
	}
	return win, 1 - win
}

// CH-04.1 (rule 1): two deploys read AVAILABLE and write "BUSY if still
// AVAILABLE"; DynamoDB applies one and rejects the other. Rule 5: only the one
// that holds the lease touches AWS.
func TestRaceTwoDeploysReserveAtOnce(t *testing.T) {
	t.Parallel()
	for _, ord := range raceOrders {
		t.Run(ord.name, func(t *testing.T) {
			t.Parallel()
			e := newRaceEnv(t)
			seedAvailable(t, e.s, 12, 3)
			ps := []*raceProc{e.proc("A"), e.proc("B")}
			owners := []Owner{raceOwner(t, 1), raceOwner(t, 2)}
			var (
				leases [2]*Lease
				errs   [2]error
				aws    atomic.Int32
			)
			e.collide(ord.first, ps, func(i int) {
				leases[i], errs[i] = e.s.Acquire(ps[i].ctx, testPK, owners[i], 12, "op-"+ps[i].name)
				if errs[i] == nil {
					aws.Add(1) // rule 5: AWS only after the lease
				}
			})

			win, lose := pickWinner(t, ord.first, ps, errs[:])
			if !errors.Is(errs[lose], ErrConditionFailed) {
				t.Fatalf("loser err = %v, want ErrConditionFailed", errs[lose])
			}
			cur, ok := CurrentState(errs[lose])
			if !ok || cur.LeaseOwner != owners[win].Name || cur.Availability != model.AvailabilityBusy {
				t.Fatalf("the loser's error must carry the winner's row: %+v %v", cur, ok)
			}
			st := mustGetState(t, e.s)
			if st.LeaseOwner != owners[win].Name || st.LeaseEpoch != 4 || st.ActiveOperationID != "op-"+ps[win].name {
				t.Fatalf("state = %+v, want the winner's lease at epoch 4 (3+1, once)", st)
			}
			if got := aws.Load(); got != 1 {
				t.Fatalf("%d processes touched AWS, want only the winner", got)
			}
			if e.guard.Reads() == 0 {
				t.Fatal("no read reached DynamoDB")
			}

			w := ps[win].rec.One(t, telemetry.SpanLeaseAcquire)
			requireWinner(t, w)
			w.RequireAttr(t, "lease.outcome", "acquired")
			l := ps[lose].rec.One(t, telemetry.SpanLeaseAcquire)
			requireLoser(t, l)
			l.RequireAttr(t, "lease.outcome", "busy")
			l.RequireAttr(t, "lease.holder.run_id", owners[win].RunID)
			requireNoLeak(t, ps)
		})
	}
}

// CH-04.2 (rule 1): another deploy closes between the moment the plan was made
// and the reservation.
func TestRaceAnotherDeployClosesBetweenPlanAndReserve(t *testing.T) {
	t.Parallel()

	// Y planned against generation 12 and has already read STATE (AVAILABLE, 12,
	// epoch 3) when X reserves, deploys and closes (generation 13). Y's write
	// arrives afterwards and must be rejected without touching anything.
	t.Run("another deploy closes while the reservation is in flight", func(t *testing.T) {
		t.Parallel()
		e := newRaceEnv(t)
		seedAvailable(t, e.s, 12, 3)
		x, y := e.proc("X"), e.proc("Y")
		yo := raceOwner(t, 1)
		g := e.gate.hold("Y")
		var (
			yerr error
			done = make(chan struct{})
		)
		go func() {
			defer close(done)
			_, yerr = e.s.Acquire(y.ctx, testPK, yo, 12, "op-Y")
		}()
		recv(t, g.arrived, "Y to reach its write")

		xo := raceOwner(t, 2)
		xl, err := e.s.Acquire(x.ctx, testPK, xo, 12, "op-X")
		if err != nil {
			t.Fatalf("X acquire: %v", err)
		}
		if err := xl.Transact(x.ctx, Create(func() model.Op {
			op := testOp("op-X", 1, model.OpRunning)
			op.BaseGeneration = 12
			return op
		}())); err != nil {
			t.Fatalf("X op: %v", err)
		}
		if err := e.s.Close(x.ctx, CloseInput{
			PK: testPK, OpID: "op-X", OpRevision: 1, Fence: xl.Fence(), BaseGeneration: 12,
			// contract-13: a content-addressed key of generation 13 (S5 validates it).
			Baseline: baseline.Ref{URI: "s3://b/baselines/platform-test/dev/13-ebc513a46ac0cb2dcff613a5da6d863b365e594460b9709155e29becde04087f.json", SHA256: "ebc513a46ac0cb2dcff613a5da6d863b365e594460b9709155e29becde04087f"}, Direction: model.DirectionForward,
		}); err != nil {
			t.Fatalf("X close: %v", err)
		}
		close(g.release)
		recv(t, done, "Y to return")

		if !errors.Is(yerr, ErrConditionFailed) {
			t.Fatalf("Y err = %v, want ErrConditionFailed", yerr)
		}
		st := mustGetState(t, e.s)
		if st.Generation != 13 || st.Availability != model.AvailabilityAvailable || st.LeaseOwner != "" || st.LeaseEpoch != 4 || st.ActiveOperationID != "" {
			t.Fatalf("the rejected reservation changed STATE: %+v", st)
		}
		if _, err := e.s.GetOp(t.Context(), testPK, "op-Y"); !errors.Is(err, ErrNotFound) {
			t.Fatalf("op-Y exists: %v", err)
		}
		sp := y.rec.One(t, telemetry.SpanLeaseAcquire)
		requireLoser(t, sp)
		sp.RequireNoAttr(t, "lease.outcome") // a stale generation is not a busy service
		xs := x.rec.One(t, telemetry.SpanClose)
		requireWinner(t, xs)
		requireNoLeak(t, []*raceProc{x, y})
	})

	// The fence alone would let Y in (STATE is AVAILABLE and Y read it after the
	// close): only generation = baseGeneration rejects it, while W, whose plan
	// is current, reserves in the same race.
	t.Run("the plan is older than STATE", func(t *testing.T) {
		t.Parallel()
		for _, first := range []string{"", "Y", "W"} {
			t.Run("first="+first, func(t *testing.T) {
				t.Parallel()
				e := newRaceEnv(t)
				seedAvailable(t, e.s, 13, 4)
				ps := []*raceProc{e.proc("Y"), e.proc("W")}
				bases := []int64{12, 13} // Y planned before the close, W after
				var errs [2]error
				e.collide(first, ps, func(i int) {
					seen, err := e.s.GetState(ps[i].ctx, testPK)
					if err != nil {
						errs[i] = err
						return
					}
					errs[i] = inSpan(ps[i], telemetry.SpanLeaseAcquire, func(ctx context.Context) (WriteInfo, error) {
						w, _, err := e.s.AcquireWrite(seen, raceOwner(t, i+1), bases[i], "op-"+ps[i].name)
						if err != nil {
							return WriteInfo{}, err
						}
						return e.s.DoInfo(ctx, w)
					})
				})
				if errs[1] != nil {
					t.Fatalf("W (current plan) must win, got %v", errs[1])
				}
				if !errors.Is(errs[0], ErrConditionFailed) {
					t.Fatalf("Y err = %v, want ErrConditionFailed (stale base generation)", errs[0])
				}
				st := mustGetState(t, e.s)
				if st.ActiveOperationID != "op-W" || st.LeaseEpoch != 5 || st.Generation != 13 {
					t.Fatalf("state = %+v, want W's reservation only", st)
				}
				requireLoser(t, ps[0].rec.One(t, telemetry.SpanLeaseAcquire))
				requireWinner(t, ps[1].rec.One(t, telemetry.SpanLeaseAcquire))
				requireNoLeak(t, ps)
			})
		}
	})
}

// expiredHolder seeds a service held by a process whose lease has already
// expired by the time the race starts (epoch 4), the situation of a takeover.
func expiredHolder(t *testing.T, e *raceEnv) *Lease {
	t.Helper()
	seedAvailable(t, e.s, 12, 3)
	l, err := e.s.Acquire(t.Context(), testPK, raceOwner(t, 0), 12, "op-A")
	if err != nil {
		t.Fatalf("holder acquire: %v", err)
	}
	if err := l.Transact(t.Context(), Create(testOp("op-A", 1, model.OpRunning))); err != nil {
		t.Fatalf("holder op: %v", err)
	}
	e.clock.Advance(LeaseDuration + time.Second)
	return l
}

// takeOverIn is the takeover of R2 around the store: read, TakeOverWrite, write.
func takeOverIn(e *raceEnv, p *raceProc, owner Owner, extra ...Write) error {
	seen, err := e.s.GetState(p.ctx, testPK)
	if err != nil {
		return err
	}
	return inSpan(p, telemetry.SpanTakeover, func(ctx context.Context) (WriteInfo, error) {
		w, _, err := e.s.TakeOverWrite(seen, owner)
		if err != nil {
			return WriteInfo{}, err
		}
		if len(extra) == 0 {
			return e.s.DoInfo(ctx, w)
		}
		return e.s.TransactInfo(ctx, append([]Write{w}, extra...)...)
	})
}

// CH-04.3 (rule 1): two takeovers read turn 4 and write "turn 5 if still 4".
func TestRaceTwoTakeoversOneEnters(t *testing.T) {
	t.Parallel()
	for _, ord := range raceOrders {
		t.Run(ord.name, func(t *testing.T) {
			t.Parallel()
			e := newRaceEnv(t)
			old := expiredHolder(t, e)
			ps := []*raceProc{e.proc("A"), e.proc("B")}
			owners := []Owner{raceOwner(t, 1), raceOwner(t, 2)}
			var errs [2]error
			e.collide(ord.first, ps, func(i int) { errs[i] = takeOverIn(e, ps[i], owners[i]) })

			win, lose := pickWinner(t, ord.first, ps, errs[:])
			if !errors.Is(errs[lose], ErrConditionFailed) {
				t.Fatalf("loser err = %v, want ErrConditionFailed", errs[lose])
			}
			cur, ok := CurrentState(errs[lose])
			if !ok || cur.LeaseOwner != owners[win].Name || cur.LeaseEpoch != 5 {
				t.Fatalf("the loser's error must carry the winner's turn: %+v %v", cur, ok)
			}
			if st := mustGetState(t, e.s); st.LeaseOwner != owners[win].Name || st.LeaseEpoch != 5 {
				t.Fatalf("state = %+v, want the winner at epoch 5 (4+1, once)", st)
			}
			// The old process is out as well: its next write is rejected.
			if err := old.Renew(t.Context()); !errors.Is(err, ErrLeaseLost) {
				t.Fatalf("old holder renew = %v, want ErrLeaseLost", err)
			}
			requireWinner(t, ps[win].rec.One(t, telemetry.SpanTakeover))
			requireLoser(t, ps[lose].rec.One(t, telemetry.SpanTakeover))
			requireNoLeak(t, ps)
		})
	}
}

// CH-04.4 (rule 1): the old process renews just when another takes over. Whoever
// gets in first wins; the other one fails, and a refused renewal stops the
// holder.
func TestRaceRenewalVsTakeover(t *testing.T) {
	t.Parallel()
	for _, ord := range []struct{ name, first string }{
		{"together", ""}, {"renewal first", "H"}, {"takeover first", "T"},
	} {
		t.Run(ord.name, func(t *testing.T) {
			t.Parallel()
			e := newRaceEnv(t)
			holder := expiredHolder(t, e) // expired locally: Renew is still allowed
			ps := []*raceProc{e.proc("H"), e.proc("T")}
			newOwner := raceOwner(t, 1)
			var errs [2]error
			e.collide(ord.first, ps, func(i int) {
				if i == 0 {
					_, errs[0] = holder.RenewInfo(ps[0].ctx)
					return
				}
				errs[1] = takeOverIn(e, ps[1], newOwner)
			})

			renewed, tookOver := errs[0] == nil, errs[1] == nil
			if renewed == tookOver {
				t.Fatalf("exactly one of renewal and takeover must win: renewal %v, takeover %v", errs[0], errs[1])
			}
			switch ord.first {
			case "H":
				if !renewed {
					t.Fatalf("the renewal went first and must win: %v / %v", errs[0], errs[1])
				}
			case "T":
				if !tookOver {
					t.Fatalf("the takeover went first and must win: %v / %v", errs[0], errs[1])
				}
			}
			st := mustGetState(t, e.s)
			renew := ps[0].rec.One(t, telemetry.SpanLeaseRenew)
			take := ps[1].rec.One(t, telemetry.SpanTakeover)
			if renewed {
				// The takeover failed (and would retry): the lease is the holder's and live.
				if !errors.Is(errs[1], ErrConditionFailed) {
					t.Fatalf("takeover err = %v, want ErrConditionFailed", errs[1])
				}
				if st.LeaseEpoch != 4 || st.LeaseOwner != holder.Owner || st.LeaseExpiresAt != e.clock.Now().Add(LeaseDuration).UnixMilli() {
					t.Fatalf("state after the renewal = %+v", st)
				}
				if err := holder.Guard(); err != nil {
					t.Fatalf("Guard after a winning renewal: %v", err)
				}
				requireWinner(t, renew)
				renew.RequireAttr(t, "lease.outcome", "renewed")
				requireLoser(t, take)
			} else {
				// The renewal failed and the old process must stop.
				if !errors.Is(errs[0], ErrLeaseLost) || !errors.Is(errs[0], ErrConditionFailed) {
					t.Fatalf("renewal err = %v, want ErrLeaseLost wrapping ErrConditionFailed", errs[0])
				}
				if st.LeaseEpoch != 5 || st.LeaseOwner != newOwner.Name {
					t.Fatalf("state after the takeover = %+v", st)
				}
				if err := holder.Guard(); !errors.Is(err, ErrLeaseLost) {
					t.Fatalf("Guard after a lost renewal = %v, want ErrLeaseLost", err)
				}
				requireLoser(t, renew)
				renew.RequireAttr(t, "lease.outcome", "lost")
				if len(renew.EventsNamed(telemetry.EventLeaseLost)) != 1 || len(renew.EventsNamed(telemetry.EventLeaseRenewFailed)) != 1 {
					t.Fatalf("a lost renewal must record lease.renew_failed and lease.lost: %v", renew.Events)
				}
				requireWinner(t, take)
			}
			requireNoLeak(t, ps)
		})
	}
}

// CH-04.5 (rule 2): blocking (OP and STATE) and a takeover (STATE and a step)
// each write all their rows in one transaction, so whichever way they collide
// every row of each is applied or none is.
func TestRaceBlockVsTakeoverWritesAllRowsOrNone(t *testing.T) {
	t.Parallel()
	for _, ord := range []struct{ name, first string }{
		{"together", ""}, {"block first", "H"}, {"takeover first", "T"},
	} {
		t.Run(ord.name, func(t *testing.T) {
			t.Parallel()
			e := newRaceEnv(t)
			holder := expiredHolder(t, e)
			ps := []*raceProc{e.proc("H"), e.proc("T")}
			newOwner := raceOwner(t, 1)
			var errs [2]error
			e.collide(ord.first, ps, func(i int) {
				if i == 0 {
					errs[0] = inSpan(ps[0], telemetry.SpanStepConfirm, func(ctx context.Context) (WriteInfo, error) {
						return holder.TransactStateInfo(ctx,
							[]Change{Set(attrAvailability, model.AvailabilityBlocked)}, nil,
							UpdateRow(model.Key{PK: testPK, SK: model.OpSK("op-A")}, 1, []Change{
								Set("status", model.OpBlocked), Set("blockedStep", int64(1)),
							}))
					})
					return
				}
				errs[1] = takeOverIn(e, ps[1], newOwner, Create(testStep("op-A", 1, model.StepFailed)))
			})

			st := mustGetState(t, e.s)
			op := mustGetOp(t, e.s, "op-A")
			_, stepErr := e.s.GetStep(t.Context(), testPK, "op-A", 1)
			blocked := st.Availability == model.AvailabilityBlocked
			if blocked != (op.Status == model.OpBlocked) || blocked != (errs[0] == nil) {
				t.Fatalf("STATE and OP disagree (a cut between them): state %+v, op %+v, block err %v", st, op, errs[0])
			}
			tookOver := errs[1] == nil
			if tookOver != (stepErr == nil) || tookOver != (st.LeaseOwner == newOwner.Name && st.LeaseEpoch == 5) {
				t.Fatalf("STATE and the takeover step disagree: state %+v, step err %v, takeover err %v", st, stepErr, errs[1])
			}
			switch ord.first {
			case "T":
				// The takeover entered first: the blocker's transaction lost, all of it.
				if errs[0] == nil || !errors.Is(errs[0], ErrLeaseLost) || !tookOver {
					t.Fatalf("block err = %v, takeover err = %v; want the block rejected by the fence", errs[0], errs[1])
				}
				if op.Status != model.OpRunning || op.Revision != 1 || op.BlockedStep != 0 {
					t.Fatalf("a rejected block changed the OP: %+v", op)
				}
				requireLoser(t, ps[0].rec.One(t, telemetry.SpanStepConfirm))
				requireWinner(t, ps[1].rec.One(t, telemetry.SpanTakeover))
			case "H":
				// The block went first; it does not change the fence, so the takeover
				// then enters as well, on top of the blocked service.
				if errs[0] != nil || !tookOver || !blocked || op.Revision != 2 {
					t.Fatalf("block err = %v, takeover err = %v, state %+v, op %+v", errs[0], errs[1], st, op)
				}
				requireWinner(t, ps[0].rec.One(t, telemetry.SpanStepConfirm))
				requireWinner(t, ps[1].rec.One(t, telemetry.SpanTakeover))
			default:
				for i, name := range []telemetry.SpanName{telemetry.SpanStepConfirm, telemetry.SpanTakeover} {
					sp := ps[i].rec.One(t, name)
					if errs[i] != nil {
						requireLoser(t, sp)
					} else {
						requireWinner(t, sp)
					}
				}
			}
			requireNoLeak(t, ps)
		})
	}
}

// CH-04.6 (rule 3): every read that decides something is consistent, and a
// decision taken from an old read is stopped by the conditional write.
func TestRaceDecisionFromAStaleRead(t *testing.T) {
	t.Parallel()

	t.Run("the old read slips through and the write stops it", func(t *testing.T) {
		t.Parallel()
		e := newRaceEnv(t)
		seedAvailable(t, e.s, 12, 3)
		a, b := e.proc("A"), e.proc("B")
		ao, bo := raceOwner(t, 1), raceOwner(t, 2)
		g := e.gate.hold("A")
		var (
			aerr error
			done = make(chan struct{})
		)
		go func() {
			defer close(done)
			_, aerr = e.s.Acquire(a.ctx, testPK, ao, 12, "op-A") // decides from "AVAILABLE, epoch 3"
		}()
		recv(t, g.arrived, "A to reach its write")
		if _, err := e.s.Acquire(b.ctx, testPK, bo, 12, "op-B"); err != nil { // the table moves on
			t.Fatalf("B acquire: %v", err)
		}
		close(g.release)
		recv(t, done, "A to return")

		if !errors.Is(aerr, ErrConditionFailed) {
			t.Fatalf("A err = %v, want ErrConditionFailed (its read was old)", aerr)
		}
		if st := mustGetState(t, e.s); st.LeaseOwner != bo.Name || st.LeaseEpoch != 4 || st.ActiveOperationID != "op-B" {
			t.Fatalf("A's decision from an old read changed STATE: %+v", st)
		}
		requireLoser(t, a.rec.One(t, telemetry.SpanLeaseAcquire))
		requireWinner(t, b.rec.One(t, telemetry.SpanLeaseAcquire))
		requireNoLeak(t, []*raceProc{a, b})
	})

	// guardDB fails the test for any read without ConsistentRead; the counter
	// proves the reads really went through it.
	t.Run("every read that decides is ConsistentRead", func(t *testing.T) {
		t.Parallel()
		e := newRaceEnv(t)
		seedAvailable(t, e.s, 12, 3)
		l := mustAcquire(t, e.s, raceOwner(t, 1), 12, "op-A")
		if err := l.Transact(t.Context(), Create(testOp("op-A", 1, model.OpRunning)),
			Create(model.FunctionRow{Key: model.Key{PK: testPK, SK: model.FunctionSK("op-A", "api")}, Classification: model.ClassCodeOnly}),
			Create(testStep("op-A", 1, model.StepIntent))); err != nil {
			t.Fatal(err)
		}
		if _, _, err := e.s.RegisterRequest(t.Context(), testPK, RequestHash("r"), "op-A"); err != nil {
			t.Fatal(err)
		}
		before := e.guard.Reads()
		ctx := t.Context()
		reads := []func() error{
			func() error { _, err := e.s.GetState(ctx, testPK); return err },
			func() error { _, err := e.s.GetOp(ctx, testPK, "op-A"); return err },
			func() error { _, err := e.s.GetRequest(ctx, testPK, RequestHash("r")); return err },
			func() error { _, err := e.s.GetFunction(ctx, testPK, "op-A", "api"); return err },
			func() error { _, err := e.s.GetStep(ctx, testPK, "op-A", 1); return err },
			func() error { _, err := e.s.ListSteps(ctx, testPK, "op-A"); return err },
			func() error { _, err := e.s.ListFunctions(ctx, testPK, "op-A"); return err },
			func() error { _, err := e.s.ResolveRequest(ctx, testPK, RequestHash("r")); return err }, // 3 reads
			func() error { _, err := e.s.TakeOver(ctx, testPK, raceOwner(t, 2)); return err },        // read, then a write that fails
		}
		for i, read := range reads {
			if err := read(); err != nil && i != len(reads)-1 {
				t.Fatalf("read %d: %v", i, err)
			}
		}
		if got := e.guard.Reads() - before; got < len(reads) {
			t.Fatalf("only %d reads reached DynamoDB for %d calls", got, len(reads))
		}
	})
}

// CH-04.7 (rule 4): a conditional write was applied and its answer was lost; the
// retry sees the failed condition, and the returned row says it was ours.
func TestRaceLostResponseOfAWriteThatWasApplied(t *testing.T) {
	t.Parallel()
	for _, ord := range raceOrders {
		t.Run(ord.name, func(t *testing.T) {
			t.Parallel()
			e := newRaceEnv(t, "A") // A's first write is applied and sent again by the "SDK"
			seedAvailable(t, e.s, 12, 3)
			ps := []*raceProc{e.proc("A"), e.proc("B")}
			owners := []Owner{raceOwner(t, 1), raceOwner(t, 2)}
			var (
				leases [2]*Lease
				errs   [2]error
			)
			e.collide(ord.first, ps, func(i int) {
				leases[i], errs[i] = e.s.Acquire(ps[i].ctx, testPK, owners[i], 12, "op-"+ps[i].name)
			})

			win, lose := pickWinner(t, ord.first, ps, errs[:])
			if !errors.Is(errs[lose], ErrConditionFailed) {
				t.Fatalf("loser err = %v, want ErrConditionFailed", errs[lose])
			}
			if st := mustGetState(t, e.s); st.LeaseOwner != owners[win].Name || st.LeaseEpoch != 4 {
				t.Fatalf("state = %+v, want the winner at epoch 4, bumped once", st)
			}
			w := ps[win].rec.One(t, telemetry.SpanLeaseAcquire)
			if win == 0 {
				// A's write was applied and answered "condition failed": it must not
				// give up, it recognises its own write and keeps the lease.
				if err := leases[0].Guard(); err != nil {
					t.Fatalf("A must hold the lease: %v", err)
				}
				if w.StatusCode == codes.Error {
					t.Fatal("A's span failed although its write was applied")
				}
				w.RequireAttr(t, "db.own_write", true)
				w.RequireAttr(t, "db.condition_failed", true) // own_write implies condition_failed
				if len(w.EventsNamed(telemetry.EventOwnWriteRecognized)) != 1 {
					t.Fatalf("own_write_recognized events = %v", w.Events)
				}
			} else {
				// B got in first: A's write was a plain loss, not one of its own.
				requireWinner(t, w)
				requireLoser(t, ps[0].rec.One(t, telemetry.SpanLeaseAcquire))
			}
			requireLoser(t, ps[lose].rec.One(t, telemetry.SpanLeaseAcquire)) // db.own_write false: not ours
			requireNoLeak(t, ps)
		})
	}
}

// CH-04.8 (rules 1, 2 and 4): two re-runs of the same request create REQUEST,
// OP and the reservation in one transaction; one creates them, the other finds
// the deploy already running.
func TestRaceTwoRerunsOfTheSameRequest(t *testing.T) {
	t.Parallel()
	hash := RequestHash(raceSecretRequest)

	for _, ord := range raceOrders {
		t.Run("create in one transaction/"+ord.name, func(t *testing.T) {
			t.Parallel()
			e := newRaceEnv(t)
			seedAvailable(t, e.s, 12, 3)
			ps := []*raceProc{e.proc("A"), e.proc("B")}
			owners := []Owner{raceOwner(t, 1), raceOwner(t, 2)}
			var (
				errs [2]error
				res  [2]RequestResolution
			)
			e.collide(ord.first, ps, func(i int) {
				ctx, endRun := telemetry.StartRun(ps[i].ctx, telemetry.RunInfo{Command: telemetry.CommandDeploy}, "")
				defer endRun(nil)
				opID := "op-" + ps[i].name
				seen, err := e.s.GetState(ctx, testPK)
				if err != nil {
					errs[i] = err
					return
				}
				errs[i] = inSpan(&raceProc{name: ps[i].name, rec: ps[i].rec, ctx: ctx}, telemetry.SpanLeaseAcquire, func(ctx context.Context) (WriteInfo, error) {
					w, _, err := e.s.AcquireWrite(seen, owners[i], 12, opID)
					if err != nil {
						return WriteInfo{}, err
					}
					return e.s.TransactInfo(ctx, w, Create(testOp(opID, 1, model.OpPending)), CreateRequestWrite(testPK, hash, opID))
				})
				if errs[i] != nil {
					res[i], _ = e.s.ResolveRequest(ctx, testPK, hash)
				}
			})

			win, lose := pickWinner(t, ord.first, ps, errs[:])
			if !errors.Is(errs[lose], ErrTransactionCanceled) {
				t.Fatalf("loser err = %v, want ErrTransactionCanceled", errs[lose])
			}
			// Rule 2: the loser's OP does not exist, the winner's REQUEST points at the winner.
			if _, err := e.s.GetOp(t.Context(), testPK, "op-"+ps[lose].name); !errors.Is(err, ErrNotFound) {
				t.Fatalf("the loser's OP exists: %v", err)
			}
			rq, err := e.s.GetRequest(t.Context(), testPK, hash)
			if err != nil || rq.OperationID != "op-"+ps[win].name {
				t.Fatalf("REQUEST = %+v, %v; want it to point at the winner", rq, err)
			}
			// Rule 4 / SPEC: the loser reads it back and reports "already running in run X".
			if got := res[lose]; got.Class != RequestInProgress || got.RunID != owners[win].RunID || got.OperationID != "op-"+ps[win].name {
				t.Fatalf("the loser resolves to %+v, want IN_PROGRESS in the winner's run", got)
			}
			run := ps[lose].rec.One(t, telemetry.SpanRun)
			run.RequireAttr(t, "deploy.op.id", "op-"+ps[win].name)
			run.RequireAttr(t, "deploy.request.hash", hash)
			requireLoser(t, ps[lose].rec.One(t, telemetry.SpanLeaseAcquire))
			requireWinner(t, ps[win].rec.One(t, telemetry.SpanLeaseAcquire))
			requireNoLeak(t, ps, raceSecretRequest)
		})
	}

	// REQUEST alone, "create if it does not exist".
	for _, ord := range raceOrders {
		t.Run("REQUEST alone/"+ord.name, func(t *testing.T) {
			t.Parallel()
			e := newRaceEnv(t)
			ps := []*raceProc{e.proc("A"), e.proc("B")}
			var (
				created [2]bool
				found   [2]model.Request
				errs    [2]error
				once    [2]error
			)
			e.collide(ord.first, ps, func(i int) {
				created[i], found[i], errs[i] = e.s.RegisterRequest(ps[i].ctx, testPK, hash, "op-"+ps[i].name)
			})
			for i := range errs {
				if errs[i] != nil {
					t.Fatalf("RegisterRequest %d: %v", i, errs[i])
				}
			}
			win := 0
			if created[1] {
				win = 1
			}
			if created[0] == created[1] {
				t.Fatalf("exactly one process creates the request: %v", created)
			}
			if ord.first != "" && ps[win].name != ord.first {
				t.Fatalf("%s went first and must create it", ord.first)
			}
			if found[1-win].OperationID != "op-"+ps[win].name {
				t.Fatalf("the loser found %+v, want the winner's OP", found[1-win])
			}
			// The same race seen by the span that owns the write: the loser's write
			// fails its condition (the error RegisterRequest turns into "not created").
			once[0] = inSpan(ps[0], telemetry.SpanRun, func(ctx context.Context) (WriteInfo, error) {
				return e.s.DoInfo(ctx, CreateRequestWrite(testPK, hash, "op-again"))
			})
			if !errors.Is(once[0], ErrConditionFailed) {
				t.Fatalf("a third create err = %v, want ErrConditionFailed", once[0])
			}
			requireNoLeak(t, ps, raceSecretRequest)
		})
	}
}

// CH-04.9 (rule 5): two first deploys of a migrated service both see no STATE.
// The onboarding creates STATE already reserved, and only then touches AWS: one
// creates it, the other gets "busy" and never reaches AWS. S6 is not merged
// yet; this is the transaction it builds from Create.
func TestRaceTwoFirstDeploysCreateState(t *testing.T) {
	t.Parallel()
	for _, ord := range raceOrders {
		t.Run(ord.name, func(t *testing.T) {
			t.Parallel()
			e := newRaceEnv(t)
			ps := []*raceProc{e.proc("A"), e.proc("B")}
			owners := []Owner{raceOwner(t, 1), raceOwner(t, 2)}
			var (
				errs [2]error
				aws  atomic.Int32
			)
			e.collide(ord.first, ps, func(i int) {
				if _, err := e.s.GetState(ps[i].ctx, testPK); !errors.Is(err, ErrNotFound) {
					errs[i] = errors.New("expected no STATE row, got: " + errString(err))
					return
				}
				opID := "op-" + ps[i].name
				errs[i] = inSpan(ps[i], telemetry.SpanOnboard, func(ctx context.Context) (WriteInfo, error) {
					info, err := e.s.TransactInfo(ctx,
						Create(model.State{
							Key:               model.Key{PK: testPK, SK: model.SKState},
							Availability:      model.AvailabilityBusy,
							LeaseOwner:        owners[i].Name,
							LeaseRunID:        owners[i].RunID,
							LeaseEpoch:        1,
							LeaseExpiresAt:    e.clock.Now().Add(LeaseDuration).UnixMilli(),
							ActiveOperationID: opID,
						}),
						Create(testOp(opID, 1, model.OpRunning)))
					if err == nil {
						aws.Add(1) // rule 5: alias and snapshot only after the reservation
					}
					return info, err
				})
			})

			win, lose := pickWinner(t, ord.first, ps, errs[:])
			if !errors.Is(errs[lose], ErrTransactionCanceled) {
				t.Fatalf("loser err = %v, want ErrTransactionCanceled", errs[lose])
			}
			cur, ok := CurrentState(errs[lose])
			if !ok || cur.LeaseOwner != owners[win].Name || cur.Availability != model.AvailabilityBusy {
				t.Fatalf("the loser must learn who holds the service: %+v %v", cur, ok)
			}
			if got := aws.Load(); got != 1 {
				t.Fatalf("%d processes touched AWS, want only the one that created STATE", got)
			}
			if _, err := e.s.GetOp(t.Context(), testPK, "op-"+ps[lose].name); !errors.Is(err, ErrNotFound) {
				t.Fatalf("the loser's OP exists: %v", err)
			}
			if st := mustGetState(t, e.s); st.LeaseOwner != owners[win].Name || st.LeaseEpoch != 1 {
				t.Fatalf("state = %+v, want the winner's reservation", st)
			}
			requireWinner(t, ps[win].rec.One(t, telemetry.SpanOnboard))
			requireLoser(t, ps[lose].rec.One(t, telemetry.SpanOnboard))
			requireNoLeak(t, ps)
		})
	}
}

func errString(err error) string {
	if err == nil {
		return "<nil>"
	}
	return err.Error()
}
