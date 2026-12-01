package run

import (
	"sync/atomic"
	"testing"

	"github.com/Drafteame/draft-deploy/internal/recovery/model"
)

func TestCheckPendingLanes(t *testing.T) {
	t.Parallel()
	p := func(fn string) model.Step { return model.Step{Function: fn, Status: model.StepIntent} }
	for name, c := range map[string]struct {
		pending []model.Step
		ok      bool
	}{
		"one":                {[]model.Step{p("a")}, true},
		"one global":         {[]model.Step{p("")}, true},
		"distinct lanes":     {[]model.Step{p("a"), p("b"), p("c")}, true},
		"same lane twice":    {[]model.Step{p("a"), p("b"), p("a")}, false},
		"global with a lane": {[]model.Step{p("a"), p("")}, false},
		"two global":         {[]model.Step{p(""), p("")}, false},
	} {
		if err := checkPendingLanes(c.pending); (err == nil) != c.ok {
			t.Errorf("%s: err = %v, want ok=%v", name, err, c.ok)
		}
	}
}

// The pool runs every item, never more than `workers` at once.
func TestBoundedEachRunsEveryItemWithinTheBound(t *testing.T) {
	t.Parallel()
	var running, peak, done atomic.Int32
	died := boundedEach(3, 20, func(int) {
		n := running.Add(1)
		for {
			p := peak.Load()
			if n <= p || peak.CompareAndSwap(p, n) {
				break
			}
		}
		done.Add(1)
		running.Add(-1)
	})
	if done.Load() != 20 || peak.Load() > 3 {
		t.Fatalf("done=%d peak=%d", done.Load(), peak.Load())
	}
	for i, err := range died {
		if err != nil {
			t.Fatalf("item %d: %v", i, err)
		}
	}
	died = boundedEach(2, 3, func(i int) {
		if i == 1 {
			panic("boom")
		}
	})
	if died[1] == nil || died[0] != nil || died[2] != nil {
		t.Fatalf("died = %v, want only item 1", died)
	}
}
