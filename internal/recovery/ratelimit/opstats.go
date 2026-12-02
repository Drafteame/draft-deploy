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

// MergeSummary is the log lines of MergeOpStats(ls...).
func MergeSummary(ls ...*Limiter) []string { return lines(MergeOpStats(ls...)) }
