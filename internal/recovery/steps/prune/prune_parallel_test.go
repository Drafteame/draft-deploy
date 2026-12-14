package prune

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/lambda"
	lambdatypes "github.com/aws/aws-sdk-go-v2/service/lambda/types"
)

// safeLambda is a Lister and Deleter that is safe for concurrent use and measures how many deletes are in flight.
type safeLambda struct {
	mu       sync.Mutex
	versions map[string][]string
	failOn   map[string]bool // "fn:version"
	gone     map[string]bool // "fn:version" answers ResourceNotFound
	// gate, when set, is called inside every DeleteFunction (to hold the calls and see how many overlap).
	gate           func()
	inFlight, peak atomic.Int32
	deleteOrder    []string
}

func (f *safeLambda) ListVersionsByFunction(_ context.Context, in *lambda.ListVersionsByFunctionInput, _ ...func(*lambda.Options)) (*lambda.ListVersionsByFunctionOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := &lambda.ListVersionsByFunctionOutput{Versions: []lambdatypes.FunctionConfiguration{{Version: aws.String("$LATEST")}}}
	for _, v := range f.versions[aws.ToString(in.FunctionName)] {
		out.Versions = append(out.Versions, lambdatypes.FunctionConfiguration{Version: aws.String(v)})
	}
	return out, nil
}

func (f *safeLambda) DeleteFunction(_ context.Context, in *lambda.DeleteFunctionInput, _ ...func(*lambda.Options)) (*lambda.DeleteFunctionOutput, error) {
	n := f.inFlight.Add(1)
	defer f.inFlight.Add(-1)
	for {
		p := f.peak.Load()
		if n <= p || f.peak.CompareAndSwap(p, n) {
			break
		}
	}
	if f.gate != nil {
		f.gate()
	}
	key := aws.ToString(in.FunctionName) + ":" + aws.ToString(in.Qualifier)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.deleteOrder = append(f.deleteOrder, key)
	if f.gone[key] {
		return nil, &lambdatypes.ResourceNotFoundException{}
	}
	if f.failOn[key] {
		return nil, errors.New("rejected " + key)
	}
	name := aws.ToString(in.FunctionName)
	f.versions[name] = slices.DeleteFunc(f.versions[name], func(v string) bool { return v == aws.ToString(in.Qualifier) })
	return &lambda.DeleteFunctionOutput{}, nil
}

func manyVersions(fns, n int) (*safeLambda, []Function) {
	f := &safeLambda{versions: map[string][]string{}, failOn: map[string]bool{}, gone: map[string]bool{}}
	var in []Function
	for i := range fns {
		name := fmt.Sprintf("fn%d", i)
		for v := 1; v <= n; v++ {
			f.versions[name] = append(f.versions[name], strconv.Itoa(v))
		}
		in = append(in, obs(Function{Name: name, Keep: 2, Baseline: "1", Aliases: []Alias{{Name: "live", Version: strconv.Itoa(n)}}}))
	}
	return f, in
}

// The parallel pass decides and deletes exactly what the serial one does, and returns the results in the same order.
func TestPruneNParallelEqualsSerial(t *testing.T) {
	t.Parallel()
	for _, workers := range []int{2, 3, 8} {
		sf, fns := manyVersions(5, 9)
		sf.failOn["fn1:4"], sf.gone["fn2:3"], sf.failOn["fn4:7"] = true, true, true
		want := Prune(t.Context(), sf, sf, fns)
		pf, fns2 := manyVersions(5, 9)
		pf.failOn["fn1:4"], pf.gone["fn2:3"], pf.failOn["fn4:7"] = true, true, true
		got := PruneN(t.Context(), pf, pf, fns2, workers)
		if len(got) != len(want) {
			t.Fatalf("workers %d: %d results, want %d", workers, len(got), len(want))
		}
		for i := range want {
			if got[i].Function != want[i].Function || !slices.Equal(got[i].Deleted, want[i].Deleted) || len(got[i].Failed) != len(want[i].Failed) ||
				got[i].ListErr != nil || got[i].InputErr != nil {
				t.Errorf("workers %d: result %d = %+v, want %+v", workers, i, got[i], want[i])
			}
			for j := range want[i].Failed {
				if got[i].Failed[j].Version != want[i].Failed[j].Version {
					t.Errorf("workers %d: failures of %s = %+v, want %+v", workers, got[i].Function, got[i].Failed, want[i].Failed)
				}
			}
		}
		for name := range sf.versions {
			if !slices.Equal(sf.versions[name], pf.versions[name]) {
				t.Errorf("workers %d: %s keeps %v, the serial pass %v", workers, name, pf.versions[name], sf.versions[name])
			}
		}
	}
}

// At most `workers` DeleteFunction calls are in flight, and with enough deletes the pool is used (they overlap).
func TestPruneNPoolBound(t *testing.T) {
	t.Parallel()
	const workers = 3
	f, fns := manyVersions(4, 10)
	var arrived atomic.Int32
	release := make(chan struct{})
	f.gate = func() {
		if arrived.Add(1) == workers { // the pool is full: let everybody go
			close(release)
		}
		<-release
	}
	res := PruneN(t.Context(), f, f, fns, workers)
	if got := f.peak.Load(); got != workers {
		t.Fatalf("peak of deletes in flight = %d, want exactly the pool %d", got, workers)
	}
	total := 0
	for _, r := range res {
		total += len(r.Deleted)
	}
	if total != 4*7 {
		t.Fatalf("deleted %d versions, want %d", total, 4*7)
	}
}

// Workers of 1 (or less) is the serial pass: one delete in flight, the order of Prune.
func TestPruneNOneWorkerIsSerial(t *testing.T) {
	t.Parallel()
	for _, workers := range []int{0, 1} {
		f, fns := manyVersions(3, 8)
		PruneN(t.Context(), f, f, fns, workers)
		if f.peak.Load() != 1 {
			t.Fatalf("workers %d: peak %d", workers, f.peak.Load())
		}
		if !slices.IsSortedFunc(f.deleteOrder[:5], func(a, b string) int {
			if a < b {
				return -1
			}
			return 1
		}) {
			t.Fatalf("workers %d: serial order lost: %v", workers, f.deleteOrder)
		}
	}
}

// A function whose inputs are missing, or whose version list fails, deletes nothing in the parallel pass either, and does
// not stop the others.
func TestPruneNFailsClosedPerFunction(t *testing.T) {
	t.Parallel()
	f, fns := manyVersions(3, 8)
	fns[0].OpenVersionsObserved = false
	fns[1].Aliases = []Alias{{Name: "live", Version: "not-a-number"}}
	res := PruneN(t.Context(), f, f, fns, 4)
	if res[0].InputErr == nil || len(res[0].Deleted) != 0 || res[1].InputErr == nil || len(res[1].Deleted) != 0 {
		t.Fatalf("results %+v %+v: a function with a missing or invalid input must delete nothing", res[0], res[1])
	}
	if len(res[2].Deleted) != 5 {
		t.Fatalf("the third function deleted %v, want 5 versions", res[2].Deleted)
	}
	for _, v := range f.versions["fn0"] {
		if v == "9" {
			t.Fatal("unexpected")
		}
	}
	if len(f.versions["fn0"]) != 8 || len(f.versions["fn1"]) != 8 {
		t.Fatalf("fn0 %v fn1 %v: nothing may be deleted", f.versions["fn0"], f.versions["fn1"])
	}
}

// A canceled context deletes nothing more: every pending delete is a failure, none is sent.
func TestPruneNCanceledContextSendsNothing(t *testing.T) {
	t.Parallel()
	f, fns := manyVersions(3, 8)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	res := PruneN(ctx, f, f, fns, 4)
	for _, r := range res {
		if len(r.Deleted) != 0 {
			t.Fatalf("%s deleted %v after the cancel", r.Function, r.Deleted)
		}
	}
	if len(f.deleteOrder) != 0 {
		t.Fatalf("%d DeleteFunction calls after the cancel", len(f.deleteOrder))
	}
}
