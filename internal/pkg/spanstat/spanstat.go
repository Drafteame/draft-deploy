// Package spanstat holds the per-span AWS call counters of the deploy trace.
//
// The AWS client does not make one span per call (a deploy would export
// hundreds of them): its middleware counts calls, attempts and throttles into
// the Counter found in the call's context, and the span that owns the Counter
// writes the totals as attributes when it ends. A Counter also adds to its
// parent, so the root span carries the totals of the whole deploy.
//
// It is a leaf package (no imports of this module) so both the AWS middleware
// (internal/pkg/otel) and the recovery telemetry can use it.
package spanstat

import (
	"context"
	"os"
	"sync/atomic"
)

// DetailEnv selects how much of a deploy is exported. "phases" (default) is the
// readable tree: deploy, prepare, publish, one span per function, rollout,
// finalize. "full" adds a span per step, per ledger write and per AWS call, for
// debugging a single deploy.
const DetailEnv = "DRAFT_DEPLOY_OTEL_DETAIL"

// Full reports whether the full detail is selected.
func Full() bool { return os.Getenv(DetailEnv) == "full" }

// Counter counts the AWS calls made under one span.
type Counter struct {
	parent                    *Counter
	calls, attempts, throttle atomic.Int64
}

// New returns a Counter that also adds to parent (which may be nil).
func New(parent *Counter) *Counter { return &Counter{parent: parent} }

// AddCall counts one call (an API operation, whatever its attempts).
func (c *Counter) AddCall() {
	for p := c; p != nil; p = p.parent {
		p.calls.Add(1)
	}
}

// AddAttempt counts one attempt of a call; throttled says the attempt was
// answered with a throttling error.
func (c *Counter) AddAttempt(throttled bool) {
	for p := c; p != nil; p = p.parent {
		p.attempts.Add(1)
		if throttled {
			p.throttle.Add(1)
		}
	}
}

// Totals returns the calls, the retries (attempts beyond the first of each
// call) and the throttled attempts counted so far.
func (c *Counter) Totals() (calls, retries, throttles int64) {
	calls, attempts := c.calls.Load(), c.attempts.Load()
	retries = max(attempts-calls, 0)
	return calls, retries, c.throttle.Load()
}

type key struct{}

// With returns ctx carrying c.
func With(ctx context.Context, c *Counter) context.Context { return context.WithValue(ctx, key{}, c) }

// From returns the Counter of ctx, or nil.
func From(ctx context.Context) *Counter {
	c, _ := ctx.Value(key{}).(*Counter)
	return c
}
