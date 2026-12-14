package telemetry

import (
	"context"
	"strings"
	"sync"
	"sync/atomic"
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

var phaseSpans = [phaseCount]SpanName{SpanPrepare, SpanPublish, SpanTrafficSwap, SpanFinalize}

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

var toolVersion atomic.Value

// SetToolVersion records the version of the binary; every run reports it as
// deploy.tool.version (the replay to CI Visibility does not carry service.version).
func SetToolVersion(v string) { toolVersion.Store(v) }

// ToolVersion is the version set by SetToolVersion ("" when none).
func ToolVersion() string {
	v, _ := toolVersion.Load().(string)
	return v
}

type nodeKind int

const (
	kindPhase nodeKind = iota
	kindFunction
	kindStage
)

// accepts says whether a span of kind k may carry attribute key. A phase carries
// attributes of the phase (counters, lease, plan, prune, decision), never those of
// a step or of one function; a stage carries its percent and its validation; a
// function carries what its steps know. What a span refuses is dropped, or goes
// to the function span when it is a function attribute (see folded.set).
func accepts(k nodeKind, key attribute.Key) bool {
	s := string(key)
	has := func(p ...string) bool {
		for _, x := range p {
			if strings.HasPrefix(s, x) {
				return true
			}
		}
		return false
	}
	stepIdentity := []string{"step.seq", "step.kind", "step.function", "step.status", "step.attempts", "step.already_applied"}
	switch k {
	case kindFunction:
		if has("validation.healthcheck.") { // the health invoke of its preflight
			return true
		}
		return !has(append(stepIdentity, "validation.", "plan.", "lease.", "package.", "baseline.", "prune.", "observe.", "rollout.", "traffic.", "stage.")...)
	case kindStage:
		return !has(append(stepIdentity, "function.", "lambda.", "db.", "plan.", "lease.", "package.", "baseline.", "prune.", "observe.", "rollout.")...)
	}
	return !has(append(stepIdentity, "function.", "lambda.", "db.", "validation.", "traffic.", "stage.")...)
}

// node is one exported span of the phase model plus what is folded into it.
type node struct {
	sp     trace.Span
	ctx    context.Context
	cnt    *spanstat.Counter
	kind   nodeKind
	parent *node     // the phase of a function span
	last   time.Time // end of the latest contribution: when the span ends

	steps, retries, backoffMS, throttled, waitMS, polls, renewals int64
	pingWaitMS, httpAPIMS                                         int64
	observeRetries, observeWaitMS                                 int64
	version                                                       string // function: the first lambda.version it got

	id    phaseID                 // the phase of a kindPhase node
	began time.Time               // first contribution
	sub   map[attribute.Key]int64 // prepare: ms per folded sub-step

	rollout       bool // the deploy.traffic_swap span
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
	meta    map[string]FunctionMeta
}

func newPhaseSet(rootCtx context.Context) (*phaseSet, context.Context) {
	cnt := spanstat.New(nil)
	rootCtx = spanstat.With(rootCtx, cnt)
	return &phaseSet{root: rootCtx, rootCnt: cnt, funcs: map[string]*node{}, classes: map[string]string{}, prevs: map[string]string{}, meta: map[string]FunctionMeta{}}, rootCtx
}

func (ps *phaseSet) newNode(parent context.Context, parentCnt *spanstat.Counter, name SpanName, kv ...attribute.KeyValue) *node {
	return ps.newNodeAt(parent, parentCnt, name, time.Time{}, kv...)
}

// newNodeAt is newNode for a span that began at start (zero: now).
func (ps *phaseSet) newNodeAt(parent context.Context, parentCnt *spanstat.Counter, name SpanName, start time.Time, kv ...attribute.KeyValue) *node {
	var opts []trace.SpanStartOption
	if !start.IsZero() {
		opts = append(opts, trace.WithTimestamp(start))
	} else {
		start = time.Now()
	}
	ctx, sp := startSpan(parent, name, opts...)
	safeSet(sp, kv)
	n := &node{sp: sp, cnt: spanstat.New(parentCnt), last: start, began: start}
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
	n.id = id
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
			if n.pingWaitMS > 0 {
				kv = append(kv, AttrRolloutPingsWaitMS.Int64(n.pingWaitMS))
			}
			if n.pingsOK+n.pingsFail > 0 {
				kv = append(kv, AttrRolloutPingsOK.Int64(n.pingsOK), AttrRolloutPingsFail.Int64(n.pingsFail))
			}
		}
		if n.kind == kindFunction && n.pingsOK+n.pingsFail > 0 {
			kv = append(kv, AttrRolloutPingsOK.Int64(n.pingsOK), AttrRolloutPingsFail.Int64(n.pingsFail))
		}
		if n.httpAPIMS > 0 {
			key := AttrFinalizeHTTPAPIMS
			switch {
			case n.rollout:
				key = AttrRolloutHTTPAPIMS
			case n.kind == kindPhase && n.id == phasePublish:
				key = AttrPublishHTTPAPIMS
			}
			kv = append(kv, key.Int64(n.httpAPIMS))
		}
		if n.observeRetries > 0 {
			kv = append(kv, AttrObserveRetries.Int64(n.observeRetries), AttrObserveWaitMS.Int64(n.observeWaitMS))
		}
		if n.kind == kindPhase && n.id == phasePrepare {
			var known int64
			for _, k := range prepareSubKeys {
				if v := n.sub[k]; v > 0 {
					kv = append(kv, k.Int64(v))
					known += v
				}
			}
			kv = append(kv, AttrPrepareUntrackedMS.Int64(max(n.last.Sub(n.began).Milliseconds()-known, 0)))
		}
		safeSet(n.sp, kv)
	}
	if n.sp.IsRecording() {
		n.sp.End(trace.WithTimestamp(n.last))
	}
}

// prepareSubKeys are the sub-steps whose time deploy.prepare reports, in order.
var prepareSubKeys = []attribute.Key{AttrPrepareLeaseMS, AttrPrepareVerifyMS, AttrPrepareObserveMS, AttrPreparePlanMS, AttrPrepareBaselineMS, AttrPrepareValidateMS}

// subKey maps a folded span to the sub-step it is counted under in deploy.prepare.
func subKey(name SpanName) (attribute.Key, bool) {
	switch name {
	case SpanLeaseAcquire:
		return AttrPrepareLeaseMS, true
	case SpanPackageFetch:
		return AttrPrepareVerifyMS, true
	case SpanObserve:
		return AttrPrepareObserveMS, true
	case SpanPlan:
		return AttrPreparePlanMS, true
	case SpanBaselinePut, SpanBaselineGet:
		return AttrPrepareBaselineMS, true
	case SpanValidate:
		return AttrPrepareValidateMS, true
	}
	return "", false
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
		if f.parent != nil && f.last.After(f.parent.last) {
			f.parent.last = f.last // a phase covers its children
		}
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
	// A function that is deleted is not published: its span hangs from the
	// finalize, where the delete happens.
	home := phasePublish
	if ps.classes[fn] == "DELETE" {
		home = phaseFinalize
	}
	pub := ps.openLocked(home)
	kv := []attribute.KeyValue{AttrFunctionName.String(boundedString(fn))}
	if c := ps.classes[fn]; c != "" {
		kv = append(kv, AttrFunctionClass.String(c))
	}
	if v := ps.prevs[fn]; v != "" {
		kv = append(kv, AttrLambdaVersionPrevious.String(v))
	}
	kv = append(kv, ps.meta[fn].attrs()...)
	f := ps.newNode(pub.ctx, pub.cnt, SpanFunction, kv...)
	f.kind = kindFunction
	f.parent = pub
	ps.funcs[fn] = f
	return f
}

// setClass records the class of a function that the planner did not report.
func (ps *phaseSet) setClass(fn, class string) {
	ps.mu.Lock()
	defer ps.mu.Unlock()
	if ps.classes[fn] == "" {
		ps.classes[fn] = class
	}
}

func (ps *phaseSet) phase(id phaseID) *node {
	ps.mu.Lock()
	defer ps.mu.Unlock()
	return ps.openLocked(id)
}

// route is phase for what is told in the order it happens: something that
// belongs to prepare (observe, plan, validate) but happens once a later phase is
// open is a contribution to that phase, so prepare ends before publish starts.
// After the rollout it is the finalize, where the observe of the result, the
// close and the prune are.
func (ps *phaseSet) route(id phaseID) *node {
	ps.mu.Lock()
	defer ps.mu.Unlock()
	if id == phasePrepare {
		for q := phaseCount - 1; q > phasePrepare; q-- {
			if ps.open[q] == nil {
				continue
			}
			if q >= phaseRollout {
				return ps.openLocked(phaseFinalize)
			}
			return ps.open[q]
		}
	}
	return ps.openLocked(id)
}

// placeFinalizeStep is where a step of the finalize (the HTTP API reconcile, the triggers) is told: in the finalize once the
// rollout has started, and in the publish when it runs before it, so the phases stay in the order things happen.
func (ps *phaseSet) placeFinalizeStep() *node {
	ps.mu.Lock()
	defer ps.mu.Unlock()
	if ps.open[phaseRollout] != nil || ps.open[phaseFinalize] != nil {
		return ps.openLocked(phaseFinalize)
	}
	return ps.openLocked(phasePublish)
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
	Percent  int64
	Bake     bool
	Function string // the function whose new version is validated
	// Start is when the traffic moved to this stage: the span covers the hold, from the move to the decision. Zero: now.
	Start time.Time
}

// StartStage opens deploy.stage under deploy.traffic_swap for one validation. The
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
	kv := []attribute.KeyValue{AttrTrafficPercent.Int64(si.Percent), AttrStageKind.String(kind)}
	if si.Function != "" {
		kv = append(kv, AttrFunctionName.String(boundedString(si.Function)))
	}
	start := si.Start
	if start.After(time.Now()) || start.Before(r.began) { // a clock that is not the wall clock (tests): the span starts now
		start = time.Time{}
	}
	n := ps.newNodeAt(r.ctx, r.cnt, SpanStage, start, kv...)
	n.kind = kindStage
	ps.mu.Unlock()
	rctx = context.WithValue(ps.into(ctx, n, si.Function), stageKey{}, n)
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

// Health counts one definite health invoke (ok or failed) into deploy.traffic_swap:
// preflight when ctx came from PreflightHealth, a ping otherwise. No span.
func Health(ctx context.Context, ok bool) {
	defer func() { _ = recover() }()
	st := runStateFrom(ctx)
	if st == nil || st.ph == nil {
		return
	}
	pre, _ := ctx.Value(healthKey{}).(bool)
	r := st.ph.phase(phaseRollout)
	var fn *node // the function whose version was pinged
	if f := foldFrom(ctx); f != nil {
		fn = f.fnNode()
	}
	st.ph.mu.Lock()
	defer st.ph.mu.Unlock()
	switch {
	case pre && ok:
		r.preflightOK++
	case pre:
		r.preflightFail++
	case ok:
		r.pingsOK++
		if fn != nil {
			fn.pingsOK++
		}
	default:
		r.pingsFail++
		if fn != nil {
			fn.pingsFail++
		}
	}
	r.last = time.Now()
}

// PingWait adds time slept between the health pings of a validation to
// deploy.traffic_swap (rollout.pings.wait_ms), so the time of the rollout can be told
// apart into waiting and invoking. No span.
func PingWait(ctx context.Context, d time.Duration) {
	defer func() { _ = recover() }()
	st := runStateFrom(ctx)
	if st == nil || st.ph == nil || d <= 0 {
		return
	}
	r := st.ph.phase(phaseRollout)
	st.ph.mu.Lock()
	r.pingWaitMS += d.Milliseconds()
	st.ph.mu.Unlock()
}

type foldKey struct{}

// folded marks a context whose current span is a node of the phase model.
type folded struct {
	ps     *phaseSet
	n      *node
	fnName string // the function of the step, "" when it has none
}

// fnNode is the span of the function of the step, opened if needed.
func (f *folded) fnNode() *node {
	if f.fnName == "" {
		return nil
	}
	return f.ps.function(f.fnName)
}

// toFunction says whether an attribute that a phase or a stage refuses belongs to
// the function of the step: what a function is (lambda.*) and how its health
// invoke answered.
func toFunction(k attribute.Key) bool {
	s := string(k)
	return strings.HasPrefix(s, "lambda.") || strings.HasPrefix(s, "validation.healthcheck.")
}

// set puts attributes on the span of the context: what its kind refuses is
// dropped, except lambda.* and the healthcheck of a phase or a stage, which
// belong to the function of the step (the new version, for instance, is known
// by the alias steps).
func (f *folded) set(kv []attribute.KeyValue) {
	var own, fn []attribute.KeyValue
	for _, a := range kv {
		switch {
		case accepts(f.n.kind, a.Key):
			own = append(own, a)
		case f.n.kind != kindFunction && toFunction(a.Key):
			fn = append(fn, a)
		}
	}
	if f.n.kind == kindFunction {
		own = f.ps.versionOnce(f.n, own)
	}
	safeSet(f.n.sp, own)
	if len(fn) > 0 {
		if n := f.fnNode(); n != nil {
			safeSet(n.sp, f.ps.versionOnce(n, fn))
		}
	}
}

// versionOnce keeps the first lambda.version a function span receives: the version that was published. A later step
// (the restore of a rollback points the alias back at the old version) does not rewrite it.
func (ps *phaseSet) versionOnce(n *node, kv []attribute.KeyValue) []attribute.KeyValue {
	ps.mu.Lock()
	defer ps.mu.Unlock()
	out := kv[:0:0]
	for _, a := range kv {
		if a.Key == AttrLambdaVersion {
			if n.version != "" {
				continue
			}
			n.version = a.Value.AsString()
		}
		out = append(out, a)
	}
	return out
}

// failed marks the function of a failed step with the error and the step.
func (f *folded) fail(err error) {
	if n := f.fnNode(); n != nil && n != f.n {
		SetError(n.sp, err)
	}
}

func foldFrom(ctx context.Context) *folded {
	f, _ := ctx.Value(foldKey{}).(*folded)
	return f
}

// into returns ctx with n as its current span and counter.
func (ps *phaseSet) into(ctx context.Context, n *node, fn string) context.Context {
	ctx = trace.ContextWithSpan(ctx, n.sp)
	ctx = spanstat.With(ctx, n.cnt)
	return context.WithValue(ctx, foldKey{}, &folded{ps: ps, n: n, fnName: fn})
}

type rolloutKey struct{}

// InRollout marks ctx so that a validation started from it belongs to
// deploy.traffic_swap (or to the stage in ctx), not to deploy.prepare.
func InRollout(ctx context.Context) context.Context {
	return context.WithValue(ctx, rolloutKey{}, true)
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
		switch f := foldFrom(ctx); {
		case f != nil:
			n = f.n
		case ctx.Value(rolloutKey{}) != nil:
			n = ps.phase(phaseRollout)
		default:
			n = ps.route(phasePrepare)
		}
	default:
		id, _ := foldTarget(name)
		n = ps.route(id)
	}
	fn := ""
	if f := foldFrom(ctx); f != nil {
		fn = f.fnName
	}
	safeSet(n.sp, filter(n.kind, collect(parts)))
	began := time.Now()
	return ps.into(ctx, n, fn), func(err error) {
		defer func() { _ = recover() }()
		if k, ok := subKey(name); ok {
			ps.mu.Lock()
			if n.sub == nil {
				n.sub = map[attribute.Key]int64{}
			}
			n.sub[k] += time.Since(began).Milliseconds()
			ps.mu.Unlock()
		}
		if name != SpanLeaseRenew { // a renewal says the lease is alive, not that the phase was working
			ps.touch(n)
		}
		if err != nil {
			SetError(n.sp, err)
		}
	}
}

func filter(k nodeKind, kv []attribute.KeyValue) []attribute.KeyValue {
	out := kv[:0:0]
	for _, a := range kv {
		if accepts(k, a.Key) {
			out = append(out, a)
		}
	}
	return out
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
	case (id == phasePublish || step.Kind == model.StepDeleteFunction) && step.Function != "":
		if step.Kind == model.StepDeleteFunction {
			ps.setClass(step.Function, "DELETE")
		}
		n = ps.function(step.Function)
	case id == phaseFinalize:
		n = ps.placeFinalizeStep()
	default:
		n = ps.phase(id)
	}
	sctx := ps.into(ctx, n, step.Function)
	began := time.Now()
	return sctx, func(err error) {
		defer func() { _ = recover() }()
		ps.mu.Lock()
		n.steps++
		n.last = time.Now()
		if step.Kind == model.StepReconcileHTTPAPI { // the API Gateway reconcile, told apart from the rest of its phase
			n.httpAPIMS += n.last.Sub(began).Milliseconds()
		}
		ps.mu.Unlock()
		if err != nil {
			SetError(n.sp, err)
			ps.markFailed(n)
			foldFrom(sctx).fail(err) // the span of its function shows the error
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

// FunctionMeta is what the plan says about one function, for its deploy.function.
// Names and numbers only: the values of the environment never come here.
type FunctionMeta struct {
	ChangedFields  []string // config fields the deploy changes
	ChangedEnvKeys []string // names of the environment variables it changes
	MemoryMB       int64
	TimeoutS       int64
	Runtime        string
	Architecture   string
	Trigger        string // http, sqs, schedule, ...
	// ReleaseMetadata is "kept" or "reset" (function.release_metadata) and the reason it is reset.
	ReleaseMetadata, ReleaseMetadataReason string
}

// maxMetaList bounds a list attribute: names, not an inventory.
const maxMetaList = 50

func (m FunctionMeta) attrs() []attribute.KeyValue {
	var kv []attribute.KeyValue
	list := func(k attribute.Key, v []string) {
		if len(v) == 0 {
			return
		}
		out := make([]string, 0, min(len(v), maxMetaList))
		for _, s := range v[:min(len(v), maxMetaList)] {
			out = append(out, boundedString(s))
		}
		kv = append(kv, k.StringSlice(out))
	}
	list(AttrFunctionChangedFields, m.ChangedFields)
	list(AttrFunctionChangedEnvKeys, m.ChangedEnvKeys)
	if m.MemoryMB > 0 {
		kv = append(kv, AttrLambdaMemoryMB.Int64(m.MemoryMB))
	}
	if m.TimeoutS > 0 {
		kv = append(kv, AttrLambdaTimeoutS.Int64(m.TimeoutS))
	}
	if m.Runtime != "" {
		kv = append(kv, AttrLambdaRuntime.String(boundedString(m.Runtime)))
	}
	if m.Architecture != "" {
		kv = append(kv, AttrLambdaArchitecture.String(boundedString(m.Architecture)))
	}
	if m.Trigger != "" {
		kv = append(kv, AttrFunctionTrigger.String(boundedString(m.Trigger)))
	}
	if m.ReleaseMetadata != "" {
		kv = append(kv, AttrFunctionReleaseMetadata.String(boundedString(m.ReleaseMetadata)))
	}
	if m.ReleaseMetadataReason != "" {
		kv = append(kv, AttrFunctionReleaseMetadataReason.String(boundedString(m.ReleaseMetadataReason)))
	}
	return kv
}

// SetFunctionMeta tells the run what the plan knows about each function, by
// name. Call it once the plan is known.
func SetFunctionMeta(ctx context.Context, metas map[string]FunctionMeta) {
	defer func() { _ = recover() }()
	st := runStateFrom(ctx)
	if st == nil || st.ph == nil {
		return
	}
	st.ph.mu.Lock()
	defer st.ph.mu.Unlock()
	for k, v := range metas {
		st.ph.meta[k] = v
		if f, ok := st.ph.funcs[k]; ok {
			safeSet(f.sp, v.attrs())
		}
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
