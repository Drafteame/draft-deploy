package ratelimit

import (
	"fmt"
	"sort"
	"sync"
	"sync/atomic"
	"time"
)

// OpStats is what one API operation (GetAlias, UpdateAlias, ...) went through in this process, counted by
// the Limiter and the retry of Wrap:
//
//   - Calls: every attempt that went to AWS through Wrap, retries included. Invoke is counted too.
//   - Throttled: the attempts AWS answered with a throttle (IsThrottle, the 429s).
//   - Retries: the attempts sent again by the retry of Wrap after a throttle. The retries of the engine
//     steps above Wrap are not counted here: they are new calls of Wrap (Calls and Throttled see them).
//   - Waited: the time actually slept, summed over both causes: the backoff (or Retry-After) slept before
//     a retry of Wrap, and the pacing wait of Limiter.Acquire (token bucket and Retry-After holds). A wait
//     that was cut short by the context is not counted, nor is the sleep of the engine above Wrap.
type OpStats struct {
	Op                        string
	Calls, Throttled, Retries int64
	Waited                    time.Duration
}

// Line is the log line of the summary, one per operation.
func (s OpStats) Line() string {
	return fmt.Sprintf("limiter-summary api=%s calls=%d throttled=%d retries=%d waitedSeconds=%.1f",
		s.Op, s.Calls, s.Throttled, s.Retries, s.Waited.Seconds())
}

// opCounter is the lock-free counter of one operation.
type opCounter struct {
	calls, throttled, retries, waitedNs atomic.Int64
}

// opCounters maps an operation name to its *opCounter; it only grows.
type opCounters struct{ m sync.Map }

func (o *opCounters) of(op string) *opCounter {
	if c, ok := o.m.Load(op); ok {
		return c.(*opCounter)
	}
	c, _ := o.m.LoadOrStore(op, &opCounter{})
	return c.(*opCounter)
}

// OpStats returns the counters of every operation that was called, sorted by name.
func (l *Limiter) OpStats() []OpStats { return MergeOpStats(l) }

// MergeOpStats adds up the counters of several Limiters (a process that replaced its Limiter keeps
// the counters of the old one), sorted by operation name.
func MergeOpStats(ls ...*Limiter) []OpStats {
	by := map[string]*OpStats{}
	for _, l := range ls {
		l.ops.m.Range(func(k, v any) bool {
			c, op := v.(*opCounter), k.(string)
			s := by[op]
			if s == nil {
				s = &OpStats{Op: op}
				by[op] = s
			}
			s.Calls += c.calls.Load()
			s.Throttled += c.throttled.Load()
			s.Retries += c.retries.Load()
			s.Waited += time.Duration(c.waitedNs.Load())
			return true
		})
	}
	out := make([]OpStats, 0, len(by))
	for _, s := range by {
		out = append(out, *s)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Op < out[j].Op })
	return out
}

// Summary is the log line of every operation (OpStats.Line), sorted by name; empty when nothing was called.
func (l *Limiter) Summary() []string { return lines(l.OpStats()) }

func lines(st []OpStats) []string {
	out := make([]string, len(st))
	for i, s := range st {
		out[i] = s.Line()
	}
	return out
}

// MergeSummary is the log lines of MergeOpStats(ls...), then the rate of each quota class (RateLines)
// and the calls of each operation per phase (PhaseLines).
func MergeSummary(ls ...*Limiter) []string {
	out := append(lines(MergeOpStats(ls...)), RateLines(ls...)...)
	return append(out, PhaseLines(ls...)...)
}

// RateLines is one line per quota class: the rate it started with (the first Limiter), the rate it
// ended with (the last one) and the lowest and highest rate of all of them.
func RateLines(ls ...*Limiter) []string {
	if len(ls) == 0 {
		return nil
	}
	first, last := ls[0].Stats(), ls[len(ls)-1].Stats()
	names := []string{"control", "getfunction", "getpolicy"}
	pick := func(s Stats) []ClassStats { return []ClassStats{s.Control, s.GetFunction, s.GetPolicy} }
	f, e := pick(first), pick(last)
	out := make([]string, 0, len(names))
	for i, name := range names {
		minR, maxR := f[i].MinRate, f[i].MaxRate
		for _, l := range ls[1:] {
			s := pick(l.Stats())[i]
			minR, maxR = min(minR, s.MinRate), max(maxR, s.MaxRate)
		}
		minR, maxR = min(minR, e[i].MinRate), max(maxR, e[i].MaxRate)
		out = append(out, fmt.Sprintf("limiter-rate class=%s initial=%.2f final=%.2f min=%.2f max=%.2f",
			name, f[i].Initial, e[i].Rate, minR, maxR))
	}
	return out
}
