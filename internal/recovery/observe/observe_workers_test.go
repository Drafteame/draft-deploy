package observe_test

import (
	"context"
	"fmt"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/aws/aws-sdk-go-v2/service/lambda"

	"github.com/Drafteame/draft-deploy/internal/recovery/awsapi"
	"github.com/Drafteame/draft-deploy/internal/recovery/observe"
)

// gateAlias holds every GetAlias until `want` of them are in flight at once (or, with want 0, only counts), so the
// peak is the number of functions read at the same time.
type gateAlias struct {
	awsapi.LambdaReader
	want           int32
	inFlight, peak atomic.Int32
	release        chan struct{}
	once           sync.Once
}

func (g *gateAlias) GetAlias(ctx context.Context, in *lambda.GetAliasInput, o ...func(*lambda.Options)) (*lambda.GetAliasOutput, error) {
	n := g.inFlight.Add(1)
	defer g.inFlight.Add(-1)
	for p := g.peak.Load(); n > p && !g.peak.CompareAndSwap(p, n); p = g.peak.Load() {
	}
	if g.want > 0 {
		if n == g.want {
			g.once.Do(func() { close(g.release) })
		}
		<-g.release
	}
	return g.LambdaReader.GetAlias(ctx, in, o...)
}

func manyFunctions(t *testing.T, n int) (awsapi.LambdaReader, []observe.Target) {
	l := newFake()
	var targets []observe.Target
	for i := range n {
		name := fmt.Sprintf("fn-%02d", i)
		create(t, l, name)
		makeAlias(t, l, name, publish(t, l, name), nil)
		targets = append(targets, observe.Target{Key: name, Name: name})
	}
	return l, targets
}

// ObserveWith reads at most `workers` functions at once, the pool it is given: the default is 4, a larger pool reads
// more functions at the same time, a smaller one fewer, and the snapshot is the same whatever the pool.
func TestObserveWithPoolBoundsTheFunctionsInFlight(t *testing.T) {
	t.Parallel()
	for _, workers := range []int{2, 4, 7} {
		l, targets := manyFunctions(t, 9)
		g := &gateAlias{LambdaReader: l, want: int32(workers), release: make(chan struct{})}
		got, err := observe.ObserveWith(t.Context(), g, aliasLive, targets, workers)
		if err != nil {
			t.Fatal(err)
		}
		if g.peak.Load() != int32(workers) {
			t.Errorf("workers %d: %d functions read at once", workers, g.peak.Load())
		}
		want, err := observe.Observe(t.Context(), l, aliasLive, targets)
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("workers %d: the snapshot depends on the pool (%v)", workers, err)
		}
	}
	// Below 1 is the default of Observe.
	l, targets := manyFunctions(t, 9)
	g := &gateAlias{LambdaReader: l, want: 4, release: make(chan struct{})}
	if _, err := observe.ObserveWith(t.Context(), g, aliasLive, targets, 0); err != nil || g.peak.Load() != 4 {
		t.Fatalf("default pool: peak %d err %v, want 4", g.peak.Load(), err)
	}
}
