package run

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/lambda"
	lambdatypes "github.com/aws/aws-sdk-go-v2/service/lambda/types"

	"github.com/Drafteame/draft-deploy/internal/recovery/awsapi"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/ratelimit"
)

// The parallel tail: the prune (X9) and the final observation run in the pool of the run (Input.Concurrency) through the
// limiter clients. X9 writes no ledger step, so no lane rule applies to it: what the tests pin is the pool bound, the use of
// the limiter, and that the END STATE is the one of the serial pass.

// limClock is the time of a limiter in a test: it never waits.
type limClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *limClock) Now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *limClock) Sleep(_ context.Context, d time.Duration) error {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
	return nil
}

func newTestLimiter(t *testing.T) *ratelimit.Limiter {
	t.Helper()
	cfg := ratelimit.DefaultConfig()
	cfg.Clock = &limClock{t: time.Unix(2_000_000, 0)}
	l, err := ratelimit.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return l
}

// versionsOf lists the numbered versions each function has left.
func (te *tailEnv) versionsOf(t *testing.T) map[string][]string {
	t.Helper()
	out := map[string][]string{}
	for _, k := range tailKeys {
		page, err := te.env.lam.ListVersionsByFunction(t.Context(), &lambda.ListVersionsByFunctionInput{FunctionName: aws.String(te.names[k])})
		if err != nil {
			t.Fatal(err)
		}
		for _, v := range page.Versions {
			if n := aws.ToString(v.Version); n != "$LATEST" {
				out[k] = append(out[k], n)
			}
		}
	}
	return out
}

// rejectDeletes makes the fake answer AccessDenied to the DeleteFunction of the given "name:version" pairs.
type rejectDeletes struct {
	awsapi.Lambda
	deny map[string]bool
}

func (r rejectDeletes) DeleteFunction(ctx context.Context, in *lambda.DeleteFunctionInput, o ...func(*lambda.Options)) (*lambda.DeleteFunctionOutput, error) {
	if r.deny[aws.ToString(in.FunctionName)+":"+aws.ToString(in.Qualifier)] {
		return nil, errors.New("AccessDeniedException: not allowed to delete")
	}
	return r.Lambda.DeleteFunction(ctx, in, o...)
}

// With the pool of the run the prune sends its deletes in parallel (never more than Concurrency in flight), every call goes
// through the limiter, and the versions that are left are exactly the ones of the serial pass.
func TestTailPruneRunsInThePoolThroughTheLimiter(t *testing.T) {
	serial := newTailEnv(t, func(in *Input) { in.Concurrency = 1 })
	serial.run(t)
	want := serial.versionsOf(t)

	const pool = 3
	lim := newTestLimiter(t)
	te := newTailEnvLimited(t, func(in *Input) { in.Concurrency = pool }, lim)
	var arrived, inFlight, peak atomic.Int32
	release := make(chan struct{})
	var once sync.Once
	te.rec.hook = func(op string) {
		if op != "DeleteFunction" {
			return
		}
		n := inFlight.Add(1)
		defer inFlight.Add(-1)
		for p := peak.Load(); n > p && !peak.CompareAndSwap(p, n); p = peak.Load() {
		}
		if arrived.Add(1) == pool {
			once.Do(func() { close(release) })
		}
		select {
		case <-release:
		case <-time.After(10 * time.Second):
		}
	}
	te.run(t)
	if peak.Load() != pool {
		t.Fatalf("%d deletes in flight at once, want exactly the pool (%d): they are not parallel or they exceed the pool", peak.Load(), pool)
	}
	if got := te.rec.count("DeleteFunction"); got != 6 {
		t.Fatalf("%d DeleteFunction calls, want 6", got)
	}
	if got := te.versionsOf(t); !reflect.DeepEqual(got, want) {
		t.Fatalf("versions left %v, the serial pass left %v", got, want)
	}
	// Every Lambda call of the run went through the limiter: the deletes are in its count.
	viaLimiter := 0
	for op, c := range te.rec.totals() {
		switch op {
		case "ListAliases", "ListEventSourceMappings", "UpdateEventSourceMapping", "AddPermission", "GetPolicy", "GetFunction":
		default:
			viaLimiter += c
		}
	}
	if got := lim.Stats().Control.Calls; got != int64(viaLimiter) || got < 6 {
		t.Fatalf("the limiter counted %d control plane calls, the run made %d through its Lambda client", got, viaLimiter)
	}
}

// With one worker the prune is the serial pass: one delete at a time.
func TestTailPruneWithConcurrencyOneIsSerial(t *testing.T) {
	te := newTailEnv(t, func(in *Input) { in.Concurrency = 1 })
	var inFlight, peak atomic.Int32
	te.rec.hook = func(op string) {
		if op != "DeleteFunction" {
			return
		}
		n := inFlight.Add(1)
		defer inFlight.Add(-1)
		for p := peak.Load(); n > p && !peak.CompareAndSwap(p, n); p = peak.Load() {
		}
		time.Sleep(2 * time.Millisecond)
	}
	te.run(t)
	if peak.Load() != 1 {
		t.Fatalf("%d deletes in flight with concurrency 1", peak.Load())
	}
}

// Fault injection: AWS refuses some deletes. The parallel prune ends in the same state as the serial one (the refused versions
// stay, the rest are deleted, the deploy closes SUCCEEDED with a warning), whatever the pool.
func TestTailPruneRefusedDeletesEndInTheSerialState(t *testing.T) {
	run := func(concurrency int) (map[string][]string, *Result) {
		te := newTailEnv(t, func(in *Input) { in.Concurrency = concurrency })
		deny := map[string]bool{}
		for _, k := range []string{"a", "c"} {
			deny[te.names[k]+":2"] = true
		}
		te.deps.Clients.Lambda = rejectDeletes{Lambda: te.deps.Clients.Lambda, deny: deny}
		res := te.run(t)
		return te.versionsOf(t), res
	}
	wantV, wantRes := run(1)
	for _, c := range []int{2, 6} {
		gotV, gotRes := run(c)
		if !reflect.DeepEqual(gotV, wantV) {
			t.Errorf("concurrency %d: versions left %v, serial %v", c, gotV, wantV)
		}
		if gotRes.Status != wantRes.Status || len(gotRes.Warnings) != len(wantRes.Warnings) {
			t.Errorf("concurrency %d: %s with %d warnings, serial %s with %d", c, gotRes.Status, len(gotRes.Warnings), wantRes.Status, len(wantRes.Warnings))
		}
	}
	if len(wantRes.Warnings) == 0 {
		t.Fatal("a refused delete must be a warning")
	}
}

// Fault injection: the run is cut (its context canceled) in the middle of the parallel prune. No delete is sent after the
// cut, the operation is not closed (no baseline of a new generation, the state is not SUCCEEDED) and what was deleted before
// the cut stays deleted: the next deploy prunes again, so nothing needs repair.
func TestTailPruneCutInTheMiddleLeavesTheOperationOpen(t *testing.T) {
	te := newTailEnv(t, func(in *Input) { in.Concurrency = 3 })
	ctx, cancel := context.WithCancel(t.Context())
	var seen atomic.Int32
	te.rec.hook = func(op string) {
		if op == "DeleteFunction" && seen.Add(1) == 2 {
			cancel()
		}
	}
	te.env.markObjects()
	s, err := Run(ctx, te.deps, te.input)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	t.Cleanup(func() { s.Finish(nil) })
	res, err := s.Execute()
	if err == nil || (res != nil && res.Status == model.OpSucceeded) {
		t.Fatalf("a cut prune closed the operation: %v %+v", err, res)
	}
	if n := te.rec.count("DeleteFunction"); n > 2+3 { // the calls already in flight at the cut, nothing after it
		t.Fatalf("%d DeleteFunction calls: deletes were sent after the cut", n)
	}
	te.env.requireNoNewObjects(t, "a cut prune")
	st, gerr := te.store.GetState(context.Background(), rPK)
	if gerr != nil {
		t.Fatal(gerr)
	}
	if st.Generation != 1 {
		t.Fatalf("generation %d: the cut operation advanced the baseline", st.Generation)
	}
}

// manyEnv is a service of n functions with a new version each (no HTTP API, no triggers).
func manyEnv(t *testing.T, n int) (*env, Input) {
	t.Helper()
	e := newEnv(t)
	var fns []pkgFn
	for i := range n {
		e.serverlessFn(fmt.Sprintf("f%02d", i), "code")
	}
	e.seedService()
	for i := range n {
		fns = append(fns, pkgFn{key: fmt.Sprintf("f%02d", i), code: "code2"})
	}
	return e, e.execInput(e.uploadPkg(i64(1), fns...), "x1")
}

// gateReads holds every GetAlias of the read client while enabled, until want are in flight.
type gateReads struct {
	awsapi.Lambda
	enabled        atomic.Bool
	want           int32
	inFlight, peak atomic.Int32
	release        chan struct{}
	once           sync.Once
}

func (g *gateReads) GetAlias(ctx context.Context, in *lambda.GetAliasInput, o ...func(*lambda.Options)) (*lambda.GetAliasOutput, error) {
	if !g.enabled.Load() {
		return g.Lambda.GetAlias(ctx, in, o...)
	}
	n := g.inFlight.Add(1)
	defer g.inFlight.Add(-1)
	for p := g.peak.Load(); n > p && !g.peak.CompareAndSwap(p, n); p = g.peak.Load() {
	}
	if n == g.want {
		g.once.Do(func() { close(g.release) })
	}
	select {
	case <-g.release:
	case <-time.After(10 * time.Second):
	}
	return g.Lambda.GetAlias(ctx, in, o...)
}

// The final observation reads the functions in the pool of the run: Concurrency functions at once (more than the default of 4
// when the pool is larger, fewer when it is smaller), through the same limiter client as the steps, and the snapshot it takes
// is the one of the serial observation.
func TestFinalObservationReadsInThePoolOfTheRun(t *testing.T) {
	for _, tc := range []struct{ concurrency, want int }{{2, 2}, {6, 6}, {1, 4}, {0, 4}} {
		t.Run(fmt.Sprintf("concurrency %d reads %d at once", tc.concurrency, tc.want), func(t *testing.T) {
			e, in := manyEnv(t, 9)
			in.Concurrency = tc.concurrency
			d := e.execDeps()
			d.Observe = nil // the real observer, on the clients of the run
			g := &gateReads{Lambda: d.Clients.Lambda, want: int32(tc.want), release: make(chan struct{})}
			d.Clients.Lambda = g
			s, err := Run(t.Context(), d, in)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { s.Finish(nil) })
			x := newExecutor(s)
			g.enabled.Store(true)
			got, err := x.observeFinal(true)
			if err != nil {
				t.Fatalf("observeFinal: %v", err)
			}
			g.enabled.Store(false)
			if g.peak.Load() != int32(tc.want) {
				t.Fatalf("%d functions read at once, want %d", g.peak.Load(), tc.want)
			}
			serial, err := x.r.observe(targetsFor(x.s.Manifest, nil))
			if err != nil {
				t.Fatal(err)
			}
			if !maps.EqualFunc(got.Functions, serial.Functions, func(a, b model.FunctionSnapshot) bool { return reflect.DeepEqual(a, b) }) {
				t.Fatal("the pooled final observation differs from a plain observation of the same AWS")
			}
		})
	}
}

// Fault injection: a read of the final observation fails in the pool. The close refuses (the operation is not closed, no
// baseline is written, the other reads finish or are given up), as with the serial observation.
func TestFinalObservationFailureInThePoolRefusesTheClose(t *testing.T) {
	for _, concurrency := range []int{1, 5} {
		e, in := manyEnv(t, 6)
		in.Concurrency = concurrency
		d := e.execDeps()
		d.Observe = nil
		failing := e.names["f03"]
		d.Clients.Lambda = &failOnRead{Lambda: d.Clients.Lambda, name: failing, moves: 6}
		s, err := Run(t.Context(), d, in)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { s.Finish(nil) })
		e.markObjects()
		res, err := s.Execute()
		if err == nil || (res != nil && res.Status == model.OpSucceeded) {
			t.Fatalf("concurrency %d: the close went ahead over an unreadable function: %v %+v", concurrency, err, res)
		}
		e.requireNoNewObjects(t, "a refused close")
	}
}

// failOnRead fails the GetAlias of one function once every alias has moved: the final observation is the first read after
// the steps.
type failOnRead struct {
	awsapi.Lambda
	name  string
	moves int32
	done  atomic.Int32
}

func (f *failOnRead) UpdateAlias(ctx context.Context, in *lambda.UpdateAliasInput, o ...func(*lambda.Options)) (*lambda.UpdateAliasOutput, error) {
	out, err := f.Lambda.UpdateAlias(ctx, in, o...)
	if err == nil {
		f.done.Add(1)
	}
	return out, err
}

func (f *failOnRead) GetAlias(ctx context.Context, in *lambda.GetAliasInput, o ...func(*lambda.Options)) (*lambda.GetAliasOutput, error) {
	if f.done.Load() >= f.moves && aws.ToString(in.FunctionName) == f.name {
		return nil, &lambdatypes.ServiceException{Message: aws.String("injected")}
	}
	return f.Lambda.GetAlias(ctx, in, o...)
}

var _ = slices.Contains[[]string]
