package telemetry

import (
	"context"
	"sync"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	"github.com/Drafteame/draft-deploy/internal/pkg/spanstat"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
)

// Detail is how much of a run is exported.
type Detail int

const (
	// DetailPhases is the default: deploy, prepare, publish, one span per
	// function, rollout, finalize. Nothing is a span per step, per ledger write
	// or per AWS call; those are counters and events of the span that owns them.
	DetailPhases Detail = iota
	// DetailFull keeps the fine grained spans (recovery.step and its phases,
	// recovery.observe, recovery.plan, ...) and, in the AWS client, a span per call.
	DetailFull
)

type detailKey struct{}

// WithDetail forces the detail of every run started from ctx (tests; in
// production DRAFT_DEPLOY_OTEL_DETAIL decides).
func WithDetail(ctx context.Context, d Detail) context.Context {
	return context.WithValue(ctx, detailKey{}, d)
}

func detailOf(ctx context.Context) Detail {
	if d, ok := ctx.Value(detailKey{}).(Detail); ok {
		return d
	}
	if spanstat.Full() {
		return DetailFull
	}
	return DetailPhases
}

// phaseID identifies a phase. Phases are not sequential in time: a deploy that
// runs one function at a time publishes function a, rolls it out, then publishes
// function b. A phase span therefore lasts from its first contribution to its
// last, and phases may overlap.
type phaseID int

const (
	phasePrepare phaseID = iota
	phasePublish
	phaseRollout
	phaseFinalize
	phaseCount
)

var phaseSpans = [phaseCount]SpanName{SpanPrepare, SpanPublish, SpanRollout, SpanFinalize}

// phasesFor says which commands get the phase model: the ones that execute
// steps. The others (takeover, adopt, cancel, reauthorize) are one short call
// of their own and keep their span.
func phasesFor(c Command) bool {
	switch c {
	case CommandDeploy, CommandResume, CommandRollback, CommandRevert:
		return true
	}
	return false
}

// node is one exported span of the phase model plus what is folded into it.
type node struct {
	sp   trace.Span
	ctx  context.Context
	cnt  *spanstat.Counter
	last time.Time // end of the latest contribution: when the span ends

	steps, retries, backoffMS, throttled, waitMS, polls, renewals int64

	rollout       bool // the deploy.rollout span
	failed        bool // a step or a stage under it failed
	preflightOK   int64
	preflightFail int64
	pingsOK       int64
	pingsFail     int64
}

// phaseSet is the span tree of one run in DetailPhases. Phases open lazily, on
// their first contribution, so a phase that does not apply (no rollout, no
// bake) exports no span.
type phaseSet struct {
	mu      sync.Mutex
	root    context.Context // carries the run span
	rootCnt *spanstat.Counter
	open    [phaseCount]*node
	funcs   map[string]*node
	classes map[string]string
	prevs   map[string]string // function name -> version the alias served before the deploy
}

func newPhaseSet(rootCtx context.Context) (*phaseSet, context.Context) {
	cnt := spanstat.New(nil)
	rootCtx = spanstat.With(rootCtx, cnt)
	return &phaseSet{root: rootCtx, rootCnt: cnt, funcs: map[string]*node{}, classes: map[string]string{}, prevs: map[string]string{}}, rootCtx
}

func (ps *phaseSet) newNode(parent context.Context, parentCnt *spanstat.Counter, name SpanName, kv ...attribute.KeyValue) *node {
	ctx, sp := startSpan(parent, name)
	safeSet(sp, kv)
	n := &node{sp: sp, cnt: spanstat.New(parentCnt), last: time.Now()}
	n.ctx = spanstat.With(ctx, n.cnt)
	return n
}

// openLocked returns the span of phase id, opening it on first use.
func (ps *phaseSet) openLocked(id phaseID) *node {
	if n := ps.open[id]; n != nil {
		return n
	}
	n := ps.newNode(ps.root, ps.rootCnt, phaseSpans[id])
	n.rollout = id == phaseRollout
	ps.open[id] = n
	return n
}

// touch records that n was busy until now.
func (ps *phaseSet) touch(n *node) {
	ps.mu.Lock()
	n.last = time.Now()
	ps.mu.Unlock()
}

// finish writes the counters of n and ends it.
func (ps *phaseSet) finish(n *node) {
	if n.sp.IsRecording() {
		calls, retries, throttles := n.cnt.Totals()
		kv := []attribute.KeyValue{
			AttrAWSCalls.Int64(calls), AttrAWSRetries.Int64(retries), AttrAWSThrottles.Int64(throttles),
			AttrPhaseSteps.Int64(n.steps), AttrStepRetryCount.Int64(n.retries), AttrStepRetryBackoffMS.Int64(n.backoffMS),
			AttrStepThrottled.Int64(n.throttled),
		}
		if n.waitMS > 0 || n.polls > 0 {
			kv = append(kv, AttrStepWaitMS.Int64(n.waitMS), AttrStepWaitPolls.Int64(n.polls))
		}
		if n.renewals > 0 {
			kv = append(kv, AttrLeaseRenewals.Int64(n.renewals))
		}
		if n.rollout {
			kv = append(kv, AttrRolloutDecision.String(decisionOf(n.failed)))
			if n.preflightOK+n.preflightFail > 0 {
				kv = append(kv, AttrRolloutPreflightOK.Int64(n.preflightOK), AttrRolloutPreflightFail.Int64(n.preflightFail))
			}
			if n.pingsOK+n.pingsFail > 0 {
				kv = append(kv, AttrRolloutPingsOK.Int64(n.pingsOK), AttrRolloutPingsFail.Int64(n.pingsFail))
			}
		}
		safeSet(n.sp, kv)
	}
	if n.sp.IsRecording() {
		n.sp.End(trace.WithTimestamp(n.last))
	}
}

func decisionOf(failed bool) string {
	if failed {
		return string(DecisionRollback)
	}
	return string(DecisionPromote)
}

// classKeys maps a planner class to the attribute that counts it on deploy.
var classKeys = map[string]attribute.Key{
	"NOOP": AttrFunctionsNoop, "CODE_ONLY": AttrFunctionsCodeOnly, "CONFIG_ONLY": AttrFunctionsConfigOnly,
	"CODE_AND_CONFIG": AttrFunctionsCodeAndConfig, "CREATE": AttrFunctionsCreate, "DELETE": AttrFunctionsDelete,
}

// endAll ends every open span, in order, then writes the totals of the whole
// run on the run span.
func (ps *phaseSet) endAll(run trace.Span) {
	ps.mu.Lock()
	defer ps.mu.Unlock()
	for _, f := range ps.funcs {
		ps.finish(f)
	}
	for q := phasePrepare; q < phaseCount; q++ {
		if n := ps.open[q]; n != nil {
			ps.finish(n)
			ps.open[q] = nil
		}
	}
	if run.IsRecording() {
		calls, retries, throttles := ps.rootCnt.Totals()
		kv := []attribute.KeyValue{AttrAWSCalls.Int64(calls), AttrAWSRetries.Int64(retries), AttrAWSThrottles.Int64(throttles)}
		counts := map[string]int64{}
		for _, c := range ps.classes {
			counts[c]++
		}
		for c, k := range classKeys {
			if counts[c] > 0 {
				kv = append(kv, k.Int64(counts[c]))
			}
		}
		safeSet(run, kv)
	}
}

// function returns the span of fn under publish, opening it on first use.
func (ps *phaseSet) function(fn string) *node {
	ps.mu.Lock()
	defer ps.mu.Unlock()
	if f, ok := ps.funcs[fn]; ok {
		return f
	}
	pub := ps.openLocked(phasePublish)
	kv := []attribute.KeyValue{AttrFunctionName.String(boundedString(fn))}
	if c := ps.classes[fn]; c != "" {
		kv = append(kv, AttrFunctionClass.String(c))
	}
	if v := ps.prevs[fn]; v != "" {
		kv = append(kv, AttrLambdaVersionPrevious.String(v))
	}
	f := ps.newNode(pub.ctx, pub.cnt, SpanFunction, kv...)
	ps.funcs[fn] = f
	return f
}

func (ps *phaseSet) phase(id phaseID) *node {
	ps.mu.Lock()
	defer ps.mu.Unlock()
	return ps.openLocked(id)
}

// latest is the most advanced open phase (prepare when none is open yet).
func (ps *phaseSet) latest() *node {
	ps.mu.Lock()
	defer ps.mu.Unlock()
	for q := phaseCount - 1; q >= 0; q-- {
		if ps.open[q] != nil {
			return ps.open[q]
		}
	}
	return ps.openLocked(phasePrepare)
}

// markFailed records that something under n failed, so the rollout decision is rollback.
func (ps *phaseSet) markFailed(n *node) {
	ps.mu.Lock()
	defer ps.mu.Unlock()
	n.failed = true
	if r := ps.open[phaseRollout]; r != nil {
		r.failed = true
	}
}

type stageKey struct{}

// StageInfo says which stage of a rollout is being validated: the percent of
// traffic on the new version, and whether it is the bake (the hold at 100%).
type StageInfo struct {
	Percent int64
	Bake    bool
}

// StartStage opens deploy.stage under deploy.rollout for one validation. The
// steps and the validation that run with the returned ctx add to it. In the
// full detail (or outside a phase run) it does nothing.
func StartStage(ctx context.Context, si StageInfo) (rctx context.Context, rend func(error)) {
	rctx, rend = ctx, noopEnd
	defer func() { _ = recover() }()
	st := runStateFrom(ctx)
	if st == nil || st.ph == nil {
		return
	}
	ps := st.ph
	kind := "step"
	if si.Bake {
		kind = "bake"
	}
	ps.mu.Lock()
	r := ps.openLocked(phaseRollout)
	n := ps.newNode(r.ctx, r.cnt, SpanStage, AttrTrafficPercent.Int64(si.Percent), AttrStageKind.String(kind))
	ps.mu.Unlock()
	rctx = context.WithValue(ps.into(ctx, n), stageKey{}, n)
	return rctx, func(err error) {
		defer func() { _ = recover() }()
		ps.mu.Lock()
		defer ps.mu.Unlock()
		n.last = time.Now()
		if err != nil {
			n.failed, r.failed = true, true
			SetError(n.sp, err)
		}
		r.last = n.last
		ps.finish(n)
	}
}

type healthKey struct{}

// PreflightHealth marks ctx so that Health counts as preflight.
func PreflightHealth(ctx context.Context) context.Context {
	return context.WithValue(ctx, healthKey{}, true)
}

// Health counts one definite health invoke (ok or failed) into deploy.rollout:
// preflight when ctx came from PreflightHealth, a ping otherwise. No span.
func Health(ctx context.Context, ok bool) {
	defer func() { _ = recover() }()
	st := runStateFrom(ctx)
	if st == nil || st.ph == nil {
		return
	}
	pre, _ := ctx.Value(healthKey{}).(bool)
	r := st.ph.phase(phaseRollout)
	st.ph.mu.Lock()
	defer st.ph.mu.Unlock()
	switch {
	case pre && ok:
		r.preflightOK++
	case pre:
		r.preflightFail++
	case ok:
		r.pingsOK++
	default:
		r.pingsFail++
	}
	r.last = time.Now()
}

type foldKey struct{}

// folded marks a context whose current span is a node of the phase model.
type folded struct {
	ps *phaseSet
	n  *node
}

func foldFrom(ctx context.Context) *folded {
	f, _ := ctx.Value(foldKey{}).(*folded)
	return f
}

// into returns ctx with n as its current span and counter.
func (ps *phaseSet) into(ctx context.Context, n *node) context.Context {
	ctx = trace.ContextWithSpan(ctx, n.sp)
	ctx = spanstat.With(ctx, n.cnt)
	return context.WithValue(ctx, foldKey{}, &folded{ps: ps, n: n})
}

// foldTarget maps the spans of the full detail that are not spans in the phase
// model to the phase they belong to.
func foldTarget(name SpanName) (id phaseID, ok bool) {
	switch name {
	case SpanLeaseAcquire, SpanPackageFetch, SpanObserve, SpanObserveFunction, SpanPlan, SpanBaselinePut, SpanBaselineGet:
		return phasePrepare, true
	case SpanClose, SpanPrune:
		return phaseFinalize, true
	}
	return 0, false
}

// stepPhase maps a step kind to its phase.
func stepPhase(k model.StepKind) phaseID {
	switch k {
	case model.StepPreflight, model.StepUpdateAlias, model.StepValidateStage, model.StepValidateService:
		return phaseRollout
	case model.StepReconcileHTTPAPI, model.StepSyncTriggers, model.StepDeleteFunction:
		return phaseFinalize
	}
	return phasePublish // IAM, create, code, config, runtime fields, publish version
}

// startFolded is Start for a span that the phase model folds into a phase.
func (ps *phaseSet) startFolded(ctx context.Context, name SpanName, parts []Attributer) (context.Context, func(error)) {
	var n *node
	switch {
	case name == SpanLeaseRenew:
		n = ps.latest()
		ps.mu.Lock()
		n.renewals++
		ps.mu.Unlock()
	case name == SpanValidate:
		if f := foldFrom(ctx); f != nil {
			n = f.n
		} else {
			n = ps.phase(phasePrepare)
		}
	default:
		id, _ := foldTarget(name)
		n = ps.phase(id)
	}
	safeSet(n.sp, collect(parts))
	return ps.into(ctx, n), func(err error) {
		defer func() { _ = recover() }()
		ps.touch(n)
		if err != nil {
			SetError(n.sp, err)
		}
	}
}

// startStep is StartStep in the phase model: a step is not a span; it adds to
// the function span (publish), to the stage span (VALIDATE_STAGE) or to the
// phase span it belongs to.
func (ps *phaseSet) startStep(ctx context.Context, step StepInfo) (context.Context, func(error)) {
	var n *node
	sn, _ := ctx.Value(stageKey{}).(*node)
	switch id := stepPhase(step.Kind); {
	case sn != nil && id == phaseRollout: // a step of a stage adds to the stage
		n = sn
	case id == phasePublish && step.Function != "":
		n = ps.function(step.Function)
	default:
		n = ps.phase(id)
	}
	safeSet(n.sp, collect([]Attributer{attrs{num(AttrStepSeq, step.Seq), str(AttrStepKind, string(step.Kind))}}))
	return ps.into(ctx, n), func(err error) {
		defer func() { _ = recover() }()
		ps.mu.Lock()
		n.steps++
		n.last = time.Now()
		ps.mu.Unlock()
		if err != nil {
			SetError(n.sp, err)
			ps.markFailed(n)
		}
	}
}

// addResult accumulates what a step cost into its span.
func (f *folded) addResult(r StepResult) {
	f.ps.mu.Lock()
	defer f.ps.mu.Unlock()
	f.n.retries += r.RetryCount
	f.n.backoffMS += r.RetryBackoffMS
	f.n.throttled += r.ThrottledCount
	f.n.waitMS += r.WaitMS
	f.n.polls += r.WaitPolls
}

// SetFunctionPrevious tells the run which version the alias of function fn served
// before the deploy, so its deploy.function span shows "previous -> lambda.version".
// Call it once the baseline is known; a new alias has no previous version.
func SetFunctionPrevious(ctx context.Context, fn, version string) {
	defer func() { _ = recover() }()
	st := runStateFrom(ctx)
	if st == nil || st.ph == nil || version == "" {
		return
	}
	st.ph.mu.Lock()
	defer st.ph.mu.Unlock()
	st.ph.prevs[fn] = version
	if f, ok := st.ph.funcs[fn]; ok {
		safeSet(f.sp, []attribute.KeyValue{AttrLambdaVersionPrevious.String(version)})
	}
}

// SetFunctionClasses tells the run the planner class of each function, by name,
// so the function spans carry it. Call it once the plan is known.
func SetFunctionClasses(ctx context.Context, classes map[string]string) {
	defer func() { _ = recover() }()
	st := runStateFrom(ctx)
	if st == nil || st.ph == nil {
		return
	}
	st.ph.mu.Lock()
	defer st.ph.mu.Unlock()
	for k, v := range classes {
		st.ph.classes[k] = v
	}
}

func boundedString(s string) string { return truncate(s, MaxAttrStringBytes) }
