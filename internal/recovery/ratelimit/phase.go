package ratelimit

import (
	"context"
	"fmt"
	"sort"
	"sync"
	"sync/atomic"
)

// phaseKey is the context key of the phase a call belongs to (WithPhase).
type phaseKey struct{}

// DefaultPhase is the phase of a call whose context names none.
const DefaultPhase = "other"

// WithPhase names the phase of the calls made with the returned context. The summary counts
// the calls of each operation per phase (PhaseLines), so a run shows where its reads go.
func WithPhase(ctx context.Context, phase string) context.Context {
	return context.WithValue(ctx, phaseKey{}, phase)
}

// PhaseOf is the phase named by ctx, or DefaultPhase.
func PhaseOf(ctx context.Context) string {
	if p, ok := ctx.Value(phaseKey{}).(string); ok && p != "" {
		return p
	}
	return DefaultPhase
}

// phaseCounters counts the calls of (operation, phase). It only grows.
type phaseCounters struct{ m sync.Map } // key: phaseCountKey, value: *atomic.Int64

type phaseCountKey struct{ op, phase string }

func (p *phaseCounters) add(op, phase string) {
	k := phaseCountKey{op, phase}
	if c, ok := p.m.Load(k); ok {
		c.(*atomic.Int64).Add(1)
		return
	}
	c, _ := p.m.LoadOrStore(k, new(atomic.Int64))
	c.(*atomic.Int64).Add(1)
}

// PhaseLines is one line per (operation, phase) that was called, merged over the Limiters.
func PhaseLines(ls ...*Limiter) []string {
	by := map[phaseCountKey]int64{}
	for _, l := range ls {
		l.phases.m.Range(func(k, v any) bool {
			by[k.(phaseCountKey)] += v.(*atomic.Int64).Load()
			return true
		})
	}
	keys := make([]phaseCountKey, 0, len(by))
	for k := range by {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].op != keys[j].op {
			return keys[i].op < keys[j].op
		}
		return keys[i].phase < keys[j].phase
	})
	out := make([]string, 0, len(keys))
	for _, k := range keys {
		out = append(out, fmt.Sprintf("limiter-phase api=%s phase=%s calls=%d", k.op, k.phase, by[k]))
	}
	return out
}
