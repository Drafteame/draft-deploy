package run

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/Drafteame/draft-deploy/internal/pkg/heartbeat"
	"github.com/Drafteame/draft-deploy/internal/recovery/engine"
	"github.com/Drafteame/draft-deploy/internal/recovery/observe"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry"
)

// ProgressEvery is how many functions pass between two progress lines of publish and traffic swap.
const ProgressEvery = 10

// progress writes the progress lines of a deploy (Deps.Progress): one when each phase ends, with its time, named like the
// spans of the trace (telemetry.SpanPrepare, SpanPublish, SpanTrafficSwap, SpanFinalize), and, during publish and
// traffic swap, one about every ProgressEvery functions instead of one per function. The package line is written by the
// caller, which owns the package phase (telemetry.SpanPackage). A nil progress, or one with no emit, writes nothing.
type progress struct {
	emit  func(string)
	clk   engine.Clock
	began time.Time // when the deploy began (the package phase included): "live at" counts from here

	mu                 sync.Mutex
	prepareStart       time.Time
	publishStart       time.Time
	swapStart          time.Time
	publishTotal       int
	published          int
	swapTotal, swapped int
	prepared           bool // prepareDone ran: later observations (the close) write no lines

	// What the heartbeat says (see status): the phase now, when it began, the latest prepare sub-step that ended, and the
	// observation counters of prepare.
	phase                     telemetry.SpanName
	phaseStart, subStart      time.Time
	lastSub                   string
	observed, observeTotal    int
	baselined_, baselineTotal int  // traffic baselines read (one function at a time) of the aliases that need one
	live_                     bool // the aliases are all at 100%: what remains of the swap is validation
}

func newProgress(r *runner) *progress {
	if r.d.Progress == nil {
		return nil
	}
	now := r.clk.Now()
	p := &progress{emit: r.d.Progress, clk: r.clk, began: r.d.Began, prepareStart: now}
	if p.began.IsZero() {
		p.began = now
	}
	p.phase, p.phaseStart, p.subStart = telemetry.SpanPrepare, now, now
	heartbeat.SetStatus(p.status)
	return p
}

// status is the heartbeat line: the phase, its counters and how long it has been running. It is "" once the deploy has no phase.
func (p *progress) status() string {
	if p == nil {
		return ""
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.phase == (telemetry.SpanName{}) {
		return ""
	}
	var detail string
	switch p.phase {
	case telemetry.SpanPrepare:
		detail = "starting"
		if p.lastSub != "" {
			detail = p.lastSub + " done"
		}
		if p.observeTotal > 0 && p.lastSub != "observe" && p.lastSub != "plan" && p.lastSub != "baselines" {
			detail += fmt.Sprintf(", observed %d/%d functions", p.observed, p.observeTotal)
		}
		if p.baselineTotal > 0 && p.lastSub != "baselines" {
			detail += fmt.Sprintf(", traffic baselines %d/%d", p.baselined_, p.baselineTotal)
		}
	case telemetry.SpanPublish:
		detail = fmt.Sprintf("%d/%d functions", p.published, p.publishTotal)
	case telemetry.SpanTrafficSwap:
		detail = fmt.Sprintf("%d/%d aliases", p.swapped, p.swapTotal)
		if p.live_ {
			detail = fmt.Sprintf("%d aliases at 100%%, validating", p.swapTotal)
		}
	default:
		detail = "running"
	}
	return fmt.Sprintf("%s: %s (%s in this phase, %s since the start)", phaseLabel(p.phase), detail,
		secs(p.clk.Now().Sub(p.phaseStart)), secs(p.clk.Now().Sub(p.began)))
}

// baselinesBegin starts the traffic baselines of total aliases.
func (p *progress) baselinesBegin(total int) {
	if p == nil {
		return
	}
	p.mu.Lock()
	p.baselined_, p.baselineTotal = 0, total
	p.mu.Unlock()
}

// baselined counts one traffic baseline read.
func (p *progress) baselined() {
	if p == nil {
		return
	}
	p.mu.Lock()
	p.baselined_++
	n, total := p.baselined_, p.baselineTotal
	p.mu.Unlock()
	if total >= 2*ProgressEvery && n%ProgressEvery == 0 && n < total {
		p.line("%s: traffic baselines %d/%d functions", phaseLabel(telemetry.SpanPrepare), n, total)
	}
}

// sub ends a sub-step of prepare (verify, lease, observe, plan, baselines) and says how long it took.
func (p *progress) sub(name string) {
	if p == nil {
		return
	}
	p.mu.Lock()
	now := p.clk.Now()
	took := now.Sub(p.subStart)
	p.subStart, p.lastSub = now, name
	p.mu.Unlock()
	p.line("%s: %s done in %s", phaseLabel(telemetry.SpanPrepare), name, secs(took))
}

func (p *progress) line(format string, a ...any) {
	if p != nil && p.emit != nil {
		p.emit(fmt.Sprintf(format, a...))
	}
}

func secs(d time.Duration) string { return fmt.Sprintf("%.1fs", d.Seconds()) }

// observing makes the observation of the prepare phase report every ProgressEvery functions read ("prepare: observed 30/70
// functions"): on a large service it is the longest wait of the phase. After the phase ended it returns ctx unchanged.
func (p *progress) observing(ctx context.Context, total int) context.Context {
	if p == nil {
		return ctx
	}
	p.mu.Lock()
	done := p.prepared
	if !done {
		p.observed, p.observeTotal = 0, total
	}
	p.mu.Unlock()
	if done {
		return ctx
	}
	return observe.WithProgress(ctx, func() {
		p.mu.Lock()
		p.observed++
		at := p.observed
		p.mu.Unlock()
		if total >= 2*ProgressEvery && at%ProgressEvery == 0 && at < total {
			p.line("%s: observed %d/%d functions", phaseLabel(telemetry.SpanPrepare), at, total)
		}
	})
}

// prepareDone ends the prepare phase: lease, verify, observe, plan and baselines.
func (p *progress) prepareDone() {
	if p == nil {
		return
	}
	p.mu.Lock()
	p.prepared = true
	p.phase = telemetry.SpanPublish
	p.phaseStart = p.clk.Now()
	p.mu.Unlock()
	p.line("%s: lease, verify, observe, plan in %s", phaseLabel(telemetry.SpanPrepare), secs(p.clk.Now().Sub(p.prepareStart)))
}

// publishBegin starts the publish phase of total functions (0: none publishes, no lines).
func (p *progress) publishBegin(total int) {
	if p == nil {
		return
	}
	p.mu.Lock()
	p.publishStart, p.publishTotal = p.clk.Now(), total
	p.phase, p.phaseStart = telemetry.SpanPublish, p.publishStart
	p.mu.Unlock()
}

// functionPublished counts one function whose version is published.
func (p *progress) functionPublished() {
	if p == nil {
		return
	}
	p.mu.Lock()
	p.published++
	n, total := p.published, p.publishTotal
	p.mu.Unlock()
	if n%ProgressEvery == 0 && n < total {
		p.line("%s: %d/%d functions", phaseLabel(telemetry.SpanPublish), n, total)
	}
}

// publishDone ends the publish phase.
func (p *progress) publishDone() {
	if p == nil {
		return
	}
	p.mu.Lock()
	n, total, start := p.published, p.publishTotal, p.publishStart
	p.mu.Unlock()
	if total == 0 {
		return
	}
	p.line("%s: %d/%d in %s", phaseLabel(telemetry.SpanPublish), n, total, secs(p.clk.Now().Sub(start)))
}

// swapBegin starts the traffic swap of total aliases.
func (p *progress) swapBegin(total int) {
	if p == nil {
		return
	}
	p.mu.Lock()
	p.swapStart, p.swapTotal = p.clk.Now(), total
	p.phase, p.phaseStart = telemetry.SpanTrafficSwap, p.swapStart
	p.mu.Unlock()
}

// aliasMoved counts one alias that reached its final version.
func (p *progress) aliasMoved() {
	if p == nil {
		return
	}
	p.mu.Lock()
	p.swapped++
	n, total := p.swapped, p.swapTotal
	p.mu.Unlock()
	if n%ProgressEvery == 0 && n < total {
		p.line("%s: %d/%d aliases", phaseLabel(telemetry.SpanTrafficSwap), n, total)
	}
}

// live says the aliases are all at 100%: the new code serves traffic from now on.
func (p *progress) live(detail string) {
	if p == nil {
		return
	}
	p.mu.Lock()
	total := p.swapTotal
	p.live_ = true
	p.mu.Unlock()
	if total == 0 {
		return
	}
	p.line("%s: %d aliases at 100%%%s, live at %.0fs", phaseLabel(telemetry.SpanTrafficSwap), total, detail, p.clk.Now().Sub(p.began).Seconds())
}

// swapDone ends the traffic swap phase, validation included (pings, watch, stages).
func (p *progress) swapDone() {
	if p == nil {
		return
	}
	p.mu.Lock()
	total, start := p.swapTotal, p.swapStart
	p.phase, p.phaseStart = telemetry.SpanFinalize, p.clk.Now()
	p.mu.Unlock()
	if total == 0 {
		return
	}
	p.line("%s: validated in %s", phaseLabel(telemetry.SpanTrafficSwap), secs(p.clk.Now().Sub(start)))
}

// note is a line inside a phase that keeps a long wait from looking like a hang.
func (p *progress) note(span telemetry.SpanName, format string, a ...any) {
	p.line("%s: %s", phaseLabel(span), fmt.Sprintf(format, a...))
}

// finalizeDone ends the finalize phase, from since.
func (p *progress) finalizeDone(since time.Time) {
	if p == nil {
		return
	}
	p.mu.Lock()
	p.phase = telemetry.SpanName{}
	p.mu.Unlock()
	p.line("%s: triggers, deletes, prune, close in %s", phaseLabel(telemetry.SpanFinalize), secs(p.clk.Now().Sub(since)))
}

// phaseLabel is the name of a phase span without the "deploy." prefix ("traffic_swap" reads "traffic swap").
func phaseLabel(s telemetry.SpanName) string {
	name := s.String()
	if len(name) > len("deploy.") && name[:len("deploy.")] == "deploy." {
		name = name[len("deploy."):]
	}
	out := []byte(name)
	for i, c := range out {
		if c == '_' {
			out[i] = ' '
		}
	}
	return string(out)
}
