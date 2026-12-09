package telemetry

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"regexp"
	"sort"

	"go.opentelemetry.io/otel/attribute"

	"github.com/Drafteame/draft-deploy/internal/recovery/model"
)

// Attr is one attribute of the catalog. Its zero value is empty and ignored.
// The only way to build one is a typed constructor of this package, so a span
// can only carry catalog attributes: there is deliberately no generic
// "set attributes from a map" API. Do not add one.
type Attr struct {
	kv attribute.KeyValue
	ok bool
}

// Attributer is anything that turns into catalog attributes: an Attr or one of
// the Info structs. Start, Annotate and Event accept any mix of them.
type Attributer interface{ Attrs() []Attr }

// Attrs implements Attributer.
func (a Attr) Attrs() []Attr {
	if !a.ok {
		return nil
	}
	return []Attr{a}
}

// collect never panics: a nil typed pointer, or an Attributer whose Attrs
// panics, contributes nothing and the other parts still count.
func collect(parts []Attributer) []attribute.KeyValue {
	var out []attribute.KeyValue
	for _, p := range parts {
		out = append(out, safeAttrs(p)...)
	}
	return out
}

func safeAttrs(p Attributer) (kvs []attribute.KeyValue) {
	defer func() {
		if recover() != nil {
			kvs = nil
		}
	}()
	if p == nil {
		return nil
	}
	for _, a := range p.Attrs() {
		if a.ok {
			kvs = append(kvs, a.kv)
		}
	}
	return kvs
}

// MaxAttrStringBytes bounds every string attribute value (error.message and
// error.stack have their own limits, see SetError).
const MaxAttrStringBytes = 256

func str(k attribute.Key, v string) Attr {
	return Attr{k.String(truncate(v, MaxAttrStringBytes)), true}
}
func rawStr(k attribute.Key, v string) Attr { return Attr{k.String(v), true} }
func num(k attribute.Key, v int64) Attr     { return Attr{k.Int64(v), true} }
func flag(k attribute.Key, v bool) Attr     { return Attr{k.Bool(v), true} }
func flt(k attribute.Key, v float64) Attr   { return Attr{k.Float64(v), true} }

type builder []Attr

func (b *builder) str(k attribute.Key, v string) {
	if v != "" {
		*b = append(*b, str(k, v))
	}
}

func (b *builder) num(k attribute.Key, v int64) {
	if v != 0 {
		*b = append(*b, num(k, v))
	}
}

func (b *builder) add(a Attr) { *b = append(*b, a) }

// Command is the CLI command a deploy executes (deploy.command).
type Command string

// Commands that open a deploy.
const (
	CommandDeploy      Command = "deploy"
	CommandResume      Command = "resume"
	CommandRollback    Command = "rollback"
	CommandTakeover    Command = "takeover"
	CommandAdopt       Command = "adopt"
	CommandReauthorize Command = "reauthorize"
	CommandCancel      Command = "cancel"
	CommandRevert      Command = "revert"
)

// Outcome is deploy.outcome, the final result of a run.
type Outcome string

// Run outcomes.
const (
	OutcomeSucceeded  Outcome = "succeeded"
	OutcomeBlocked    Outcome = "blocked"
	OutcomeRolledBack Outcome = "rolled_back"
	OutcomeFailed     Outcome = "failed"
	OutcomeBusy       Outcome = "busy"
	OutcomeCanceled   Outcome = "canceled" // R6: the operation was canceled
	// OutcomeInterrupted is a run stopped from outside at a clean cut: the operation stays open and the reservation was released. It is
	// not a failure: the span carries this outcome and no error status.
	OutcomeInterrupted Outcome = "interrupted"
)

// Resolution is deploy.request.resolution: what the request id lookup (S3)
// decided. It is a closed enum; a non-empty value outside it is written as
// "unknown" (ResolutionUnknown, which is not in Resolutions()).
type Resolution string

// Request resolutions.
const (
	ResolutionNew             Resolution = "new"
	ResolutionResume          Resolution = "resume"
	ResolutionDone            Resolution = "done"
	ResolutionInProgress      Resolution = "in_progress"
	ResolutionOrphan          Resolution = "orphan"
	ResolutionPackageMismatch Resolution = "package_mismatch"
	// ResolutionFailed: the request belongs to an operation that ended FAILED (contract-12).
	ResolutionFailed Resolution = "failed"
	// ResolutionUnknown is what a non-empty value outside the enum is written as.
	ResolutionUnknown Resolution = "unknown"
)

// Resolutions lists the closed enum of deploy.request.resolution.
func Resolutions() []Resolution {
	return []Resolution{ResolutionNew, ResolutionResume, ResolutionDone, ResolutionInProgress, ResolutionOrphan, ResolutionPackageMismatch, ResolutionFailed}
}

// IsResolution reports whether r belongs to the closed enum.
func IsResolution(r Resolution) bool {
	for _, k := range Resolutions() {
		if k == r {
			return true
		}
	}
	return false
}

// RunInfo holds the common attributes of an operation. StartRun writes them on
// deploy and every recovery.step copies them, so a step can be filtered
// without going up to its run. Zero values mean "not known yet" and are
// omitted, except Resumed, which is always written by StartRun (false is a
// useful filter value); UpdateRun fills in what became known later, such as
// the lease epoch after acquiring it.
type RunInfo struct {
	Command          Command
	Service, Stage   string
	OpID             string
	OpKind           model.OpKind
	Direction        model.Direction
	RequestHash      string
	Resolution       Resolution // closed enum; a non-empty value outside it is written as "unknown"
	ReleaseID        string
	BaseGeneration   int64
	ClosedGeneration int64
	LeaseEpoch       int64
	RunAttempt       int64
	Resumed          bool
	Strategy         string // direct | gradual
	ToolVersion      string // filled by StartRun from SetToolVersion
	ReleaseVersion   string // the version of the release (DEPLOY_VERSION / APP_VERSION)
	Actor            string // GITHUB_ACTOR
	AccountID        string // AWS account of the deploy
	FunctionsCount   int64
	StepsCount       int64
}

// Attrs implements Attributer.
func (r RunInfo) Attrs() []Attr {
	var b builder
	b.str(AttrDeployCommand, string(r.Command))
	b.str(AttrDeployService, r.Service)
	b.str(AttrDeployStage, r.Stage)
	b.str(AttrDeployOpID, r.OpID)
	b.str(AttrDeployOpKind, string(r.OpKind))
	b.str(AttrDeployOpDirection, string(r.Direction))
	b.str(AttrDeployRequestHash, r.RequestHash)
	if r.Resolution != "" {
		v := r.Resolution
		if !IsResolution(v) {
			v = ResolutionUnknown
		}
		b.add(str(AttrDeployRequestResolution, string(v)))
	}
	b.str(AttrDeployReleaseID, r.ReleaseID)
	b.num(AttrDeployGenerationBase, r.BaseGeneration)
	b.num(AttrDeployGenerationDone, r.ClosedGeneration)
	b.num(AttrDeployLeaseEpoch, r.LeaseEpoch)
	b.num(AttrDeployRunAttempt, r.RunAttempt)
	b.add(flag(AttrDeployResumed, r.Resumed))
	b.str(AttrDeployStrategy, r.Strategy)
	b.str(AttrDeployToolVersion, r.ToolVersion)
	b.str(AttrDeployReleaseVersion, r.ReleaseVersion)
	b.str(AttrDeployActor, r.Actor)
	b.str(AttrAWSAccountID, r.AccountID)
	b.num(AttrDeployFunctionsCount, r.FunctionsCount)
	b.num(AttrDeployStepsCount, r.StepsCount)
	return b
}

// merge copies the non-zero fields of o over r.
func (r *RunInfo) merge(o RunInfo) {
	if o.Command != "" {
		r.Command = o.Command
	}
	setStr(&r.Service, o.Service)
	setStr(&r.Stage, o.Stage)
	setStr(&r.OpID, o.OpID)
	if o.OpKind != "" {
		r.OpKind = o.OpKind
	}
	if o.Direction != "" {
		r.Direction = o.Direction
	}
	setStr(&r.RequestHash, o.RequestHash)
	if o.Resolution != "" {
		r.Resolution = o.Resolution
	}
	setStr(&r.ReleaseID, o.ReleaseID)
	setNum(&r.BaseGeneration, o.BaseGeneration)
	setNum(&r.ClosedGeneration, o.ClosedGeneration)
	setNum(&r.LeaseEpoch, o.LeaseEpoch)
	setNum(&r.RunAttempt, o.RunAttempt)
	setStr(&r.Strategy, o.Strategy)
	setStr(&r.ToolVersion, o.ToolVersion)
	setStr(&r.ReleaseVersion, o.ReleaseVersion)
	setStr(&r.Actor, o.Actor)
	setStr(&r.AccountID, o.AccountID)
	setNum(&r.FunctionsCount, o.FunctionsCount)
	setNum(&r.StepsCount, o.StepsCount)
	r.Resumed = r.Resumed || o.Resumed
}

func setStr(dst *string, v string) {
	if v != "" {
		*dst = v
	}
}

func setNum(dst *int64, v int64) {
	if v != 0 {
		*dst = v
	}
}

// RunResult is the outcome of a run (FinishRun). BlockStep is the sequence
// number of the step that blocked the operation, 0 when none.
type RunResult struct {
	Outcome     Outcome
	BlockReason model.BlockReason
	BlockStep   int64
}

func (r RunResult) attrs(opID string) []Attr {
	var b builder
	b.str(AttrDeployOutcome, string(r.Outcome))
	b.str(AttrDeployBlockReason, string(r.BlockReason))
	if r.BlockStep > 0 {
		b.add(str(AttrDeployBlockStep, fmt.Sprintf("%s#STEP#%012d", opID, r.BlockStep)))
	}
	return b
}

// StepInfo identifies one step: what recovery.step is about.
type StepInfo struct {
	Seq      int64
	Kind     model.StepKind
	Function string
}

// Attrs implements Attributer.
func (s StepInfo) Attrs() []Attr {
	var b builder
	b.add(num(AttrStepSeq, s.Seq))
	b.str(AttrStepKind, string(s.Kind))
	b.str(AttrStepFunction, s.Function)
	return b
}

// StepResult is what a step cost and how it ended. Status, Attempts, the retry
// and throttling counters and AlreadyApplied are always written (zero is a
// meaningful value to query); the wait fields only when the step waited.
type StepResult struct {
	Status         model.StepStatus
	Attempts       int64
	RetryCount     int64
	RetryBackoffMS int64 // total time spent in backoff
	ThrottledCount int64
	AlreadyApplied bool // verify found the change done: the step did not call AWS
	WaitMS         int64
	WaitPolls      int64
}

// Attrs implements Attributer.
func (s StepResult) Attrs() []Attr {
	var b builder
	b.str(AttrStepStatus, string(s.Status))
	b.add(num(AttrStepAttempts, s.Attempts))
	b.add(num(AttrStepRetryCount, s.RetryCount))
	b.add(num(AttrStepRetryBackoffMS, s.RetryBackoffMS))
	b.add(num(AttrStepThrottled, s.ThrottledCount))
	b.add(flag(AttrStepAlreadyApplied, s.AlreadyApplied))
	if s.WaitMS > 0 || s.WaitPolls > 0 {
		b.add(num(AttrStepWaitMS, s.WaitMS))
		b.add(num(AttrStepWaitPolls, s.WaitPolls))
	}
	return b
}

// Typed attributes of the lambda.* group. Use only those the step touches.

// LambdaRevisionBefore is the RevisionId the step saw before acting (X7).
func LambdaRevisionBefore(id string) Attr { return str(AttrLambdaRevisionBefore, id) }

// LambdaRevisionAfter is the RevisionId after the step.
func LambdaRevisionAfter(id string) Attr { return str(AttrLambdaRevisionAfter, id) }

// LambdaVersion is the published version number.
func LambdaVersion(v string) Attr { return str(AttrLambdaVersion, v) }

// LambdaCodeSHA256 is the code hash (a digest, never code).
func LambdaCodeSHA256(sha string) Attr { return str(AttrLambdaCodeSHA256, sha) }

// LambdaCodeSizeBytes is the size of the code package.
func LambdaCodeSizeBytes(n int64) Attr { return num(AttrLambdaCodeSizeBytes, n) }

// LambdaMemoryMB is the memory the step sets.
func LambdaMemoryMB(n int64) Attr { return num(AttrLambdaMemoryMB, n) }

// LambdaTimeoutS is the timeout the step sets.
func LambdaTimeoutS(n int64) Attr { return num(AttrLambdaTimeoutS, n) }

// LambdaProvisionedRequested is the provisioned concurrency the step requests.
func LambdaProvisionedRequested(n int64) Attr { return num(AttrLambdaProvisionedWant, n) }

// LambdaReservedRequested is the reserved concurrency the step requests.
func LambdaReservedRequested(n int64) Attr { return num(AttrLambdaReservedWant, n) }

// FunctionName names the function of a recovery.observe.function span.
func FunctionName(fn string) Attr { return str(AttrFunctionName, fn) }

// ObservedFunctions is the number of functions recovery.observe read.
func ObservedFunctions(n int64) Attr { return num(AttrObserveFunctions, n) }

// Attempt is the attempt number of a retry event (1 is the first retry).
func Attempt(n int64) Attr { return num(AttrAttempt, n) }

// BackoffMS is the backoff before the next attempt, in milliseconds.
func BackoffMS(ms int64) Attr { return num(AttrBackoffMS, ms) }

// ErrorClass writes error.class. A value outside the closed enum is written as
// "unknown".
func ErrorClass(class string) Attr {
	if !IsClass(class) {
		class = ClassUnknown
	}
	return str(AttrErrorClass, class)
}

// ErrorClassOf classifies err (see ClassifyError) and writes error.class.
func ErrorClassOf(err error) Attr { return ErrorClass(ClassifyError(err)) }

// StepAlreadyApplied writes step.already_applied alone, for the
// verify.already_applied event and the verify phase, without a StepResult whose
// counters would all read zero.
func StepAlreadyApplied(v bool) Attr { return flag(AttrStepAlreadyApplied, v) }

// StepWait writes step.wait_ms and step.wait.polls alone (the wait phase), with
// the same attributes StepResult writes when the step waited.
func StepWait(ms, polls int64) WaitInfo { return WaitInfo{ms, polls} }

// WaitInfo is what StepWait returns: an Attributer with the two wait attributes.
type WaitInfo struct{ MS, Polls int64 }

// Attrs implements Attributer.
func (w WaitInfo) Attrs() []Attr {
	return []Attr{num(AttrStepWaitMS, w.MS), num(AttrStepWaitPolls, w.Polls)}
}

// DBInfo describes one DynamoDB write (intent, confirm, close).
type DBInfo struct {
	ConditionFailed  bool // the condition failed (a lost race or an own write)
	OwnWrite         bool // rule 4: the failed condition was our own earlier write
	TransactionItems int64
}

// Attrs implements Attributer.
func (d DBInfo) Attrs() []Attr {
	var b builder
	b.add(flag(AttrDBConditionFailed, d.ConditionFailed))
	b.add(flag(AttrDBOwnWrite, d.OwnWrite))
	if d.TransactionItems > 0 {
		b.add(num(AttrDBTransactionItems, d.TransactionItems))
	}
	return b
}

// LeaseOutcome is lease.outcome.
type LeaseOutcome string

// Lease outcomes: the first three belong to recovery.lease.acquire, the last
// two to recovery.lease.renew.
const (
	LeaseAcquired              LeaseOutcome = "acquired"
	LeaseBusy                  LeaseOutcome = "busy"
	LeaseStaleTakeoverRequired LeaseOutcome = "stale_takeover_required"
	LeaseRenewed               LeaseOutcome = "renewed"
	LeaseLost                  LeaseOutcome = "lost"
)

// LeaseInfo describes a lease acquire or renew.
type LeaseInfo struct {
	Outcome     LeaseOutcome
	RemainingMS int64  // on renew: time left on the lease
	HolderRunID string // on busy: the run that holds it
	Epoch       int64
}

// Attrs implements Attributer.
func (l LeaseInfo) Attrs() []Attr {
	var b builder
	b.str(AttrLeaseOutcome, string(l.Outcome))
	if l.Outcome == LeaseRenewed || l.RemainingMS > 0 {
		b.add(num(AttrLeaseRemainingMS, l.RemainingMS))
	}
	b.str(AttrLeaseHolderRunID, l.HolderRunID)
	b.num(AttrDeployLeaseEpoch, l.Epoch)
	return b
}

// MaxListItems bounds a list attribute (plan.drift.functions).
const MaxListItems = 20

// PlanInfo is what recovery.plan decided. Every count is written, zeros
// included. DriftFunctions is sorted and bounded to MaxListItems names; when
// there are more, the last item reads "…+N".
type PlanInfo struct {
	New, ChangedCode, ChangedConfig int64
	RuntimeOnly, Unchanged, Delete  int64
	DriftDetected                   bool
	DriftFunctions                  []string
	IAMRemovals                     int64
}

// Attrs implements Attributer.
func (p PlanInfo) Attrs() []Attr {
	var b builder
	b.add(num(AttrPlanFunctionsNew, p.New))
	b.add(num(AttrPlanFunctionsChangedCode, p.ChangedCode))
	b.add(num(AttrPlanFunctionsChangedConfig, p.ChangedConfig))
	b.add(num(AttrPlanFunctionsRuntimeOnly, p.RuntimeOnly))
	b.add(num(AttrPlanFunctionsUnchanged, p.Unchanged))
	b.add(num(AttrPlanFunctionsDelete, p.Delete))
	b.add(flag(AttrPlanDriftDetected, p.DriftDetected))
	if len(p.DriftFunctions) > 0 {
		b.add(Attr{AttrPlanDriftFunctions.StringSlice(boundedList(p.DriftFunctions)), true})
	}
	b.add(num(AttrPlanIAMRemovals, p.IAMRemovals))
	return b
}

func boundedList(in []string) []string {
	names := make([]string, len(in))
	for i, n := range in {
		names[i] = truncate(n, MaxAttrStringBytes)
	}
	sort.Strings(names)
	if len(names) <= MaxListItems {
		return names
	}
	more := len(names) - MaxListItems
	return append(names[:MaxListItems], fmt.Sprintf("…+%d", more))
}

// TrafficClass is validation.traffic_class.
type TrafficClass string

// Traffic classes.
const (
	TrafficLow         TrafficClass = "low"
	TrafficWithTraffic TrafficClass = "with_traffic"
	// TrafficUnmeasured is what validation.traffic_class says when the traffic could not be classified (the reason is in
	// validation.traffic_class_reason). It is only a span value: nothing persists it, an empty class stays empty.
	TrafficUnmeasured TrafficClass = "unmeasured"
)

// Decision is validation.decision.
type Decision string

// Validation decisions.
const (
	DecisionPromote  Decision = "promote"
	DecisionRollback Decision = "rollback"
	// DecisionInsufficientData: a function with traffic whose new version showed no datapoint yet in a non-final read; the
	// healthcheck decided (the release is promoted, never rolled back for lack of data).
	DecisionInsufficientData Decision = "insufficient_data"
)

// ValidationInfo is what recovery.validate measured and decided. ErrorRate and
// Threshold are written only for TrafficWithTraffic; the healthcheck fields
// only when a healthcheck ran (HealthcheckStatus != 0).
type ValidationInfo struct {
	TrafficClass       TrafficClass
	TrafficClassReason string // why the class is TrafficUnmeasured
	// TrafficRateRPS and TrafficRequiredRPS are the numbers behind the class of the Baseline: the rate measured (the median of
	// the complete minutes of the lookback) and the one the class needs, in requests per second.
	TrafficRateRPS, TrafficRequiredRPS float64
	Invocations                        int64
	WindowS                            int64
	ErrorRate                          float64
	Threshold                          float64
	HealthcheckStatus                  int64
	HealthcheckLatencyMS               int64
	CloudWatchError                    bool // CloudWatch could not be read (the decision fell back)
	Decision                           Decision
}

// Attrs implements Attributer.
func (v ValidationInfo) Attrs() []Attr {
	var b builder
	b.str(AttrValidationTrafficClass, string(v.TrafficClass))
	b.str(AttrValidationTrafficClassReason, v.TrafficClassReason)
	b.add(num(AttrValidationInvocations, v.Invocations))
	b.add(num(AttrValidationWindowS, v.WindowS))
	if v.TrafficRateRPS > 0 || v.TrafficRequiredRPS > 0 {
		b.add(flt(AttrValidationTrafficRateRPS, v.TrafficRateRPS))
		b.add(flt(AttrValidationTrafficRequiredRPS, v.TrafficRequiredRPS))
	}
	if v.TrafficClass == TrafficWithTraffic {
		b.add(flt(AttrValidationErrorRate, v.ErrorRate))
		b.add(flt(AttrValidationThreshold, v.Threshold))
	}
	if v.HealthcheckStatus != 0 {
		b.add(num(AttrValidationHealthcheckStatus, v.HealthcheckStatus))
		b.add(num(AttrValidationHealthcheckLatency, v.HealthcheckLatencyMS))
	}
	b.add(flag(AttrValidationCloudWatchError, v.CloudWatchError))
	b.str(AttrValidationDecision, string(v.Decision))
	return b
}

// PackageInfo describes a package of recovery.package.fetch.
type PackageInfo struct {
	Hash  string
	Bytes int64
	Files int64
}

// Attrs implements Attributer.
func (p PackageInfo) Attrs() []Attr {
	var b builder
	b.str(AttrPackageHash, p.Hash)
	b.add(num(AttrPackageBytes, p.Bytes))
	b.add(num(AttrPackageFiles, p.Files))
	return b
}

// PackageHash writes package.hash alone, for the places that know only the
// hash (a mismatch found before the package is fetched, or the package.verified
// event). It is the same attribute PackageInfo writes.
func PackageHash(hash string) Attr { return str(AttrPackageHash, hash) }

// PruneInfo is what recovery.prune did.
type PruneInfo struct {
	Deleted, KeptBaseline, KeptOpenOp int64
}

// Attrs implements Attributer.
func (p PruneInfo) Attrs() []Attr {
	return []Attr{num(AttrPruneDeleted, p.Deleted), num(AttrPruneKeptBaseline, p.KeptBaseline), num(AttrPruneKeptOpenOp, p.KeptOpenOp)}
}

// BaselineInfo describes a recovery.baseline.put or .get.
type BaselineInfo struct {
	SHA256 string
	Bytes  int64
}

// Attrs implements Attributer.
func (p BaselineInfo) Attrs() []Attr {
	var b builder
	b.str(AttrBaselineSHA256, p.SHA256)
	b.add(num(AttrBaselineBytes, p.Bytes))
	return b
}

// MaxReasonBytes bounds the free-text reason of a cancel or a reauthorization.
const MaxReasonBytes = 128

// emailRE catches an email-shaped token. It is a last line of defense for the
// reason text, NOT a license to pass PII: see CancelInfo.
var emailRE = regexp.MustCompile(`[^\s@]+@[^\s@]+`)

// reason bounds and scrubs a free-text reason: email-shaped tokens are
// replaced, then the text is cut to MaxReasonBytes (cut marked, runes intact).
func reason(k attribute.Key, v string) Attr {
	return Attr{k.String(truncate(emailRE.ReplaceAllString(v, "[redacted]"), MaxReasonBytes)), true}
}

// Actor identifies who canceled or reauthorized, and it is never free text: it
// is a hash of the identity (ActorHash) or a role word (ActorRole). The zero
// value is empty and not written. The only ways to build one are the two
// constructors, so an email or a name cannot reach a span as an actor.
type Actor struct{ v string }

// ActorHash identifies the actor by the first 16 hex characters of a salted
// SHA-256 of identity (an ARN, a user id, an email), written as "sha256:<hex>".
// The identity itself is never written. An empty identity gives the zero Actor,
// and the zero Actor is not written at all.
//
// This is PSEUDONYMIZATION, not anonymization: the hash is stable, so the same
// identity always gives the same value (that is what makes it correlatable), and
// the salt is a public constant of this code, so a guessable identity (an email,
// a known ARN) can be recovered by a dictionary attack.
func ActorHash(identity string) Actor {
	if identity == "" {
		return Actor{}
	}
	sum := sha256.Sum256([]byte("draft-deploy/actor/v1\x00" + identity))
	return Actor{"sha256:" + hex.EncodeToString(sum[:8])}
}

// Role is the closed enum of actor roles. The caller passes one of these
// constants; ActorRole never writes any other text.
type Role string

// Actor roles.
const (
	RoleCI       Role = "ci"
	RoleOperator Role = "operator"
	RoleAdmin    Role = "admin"
	RoleSystem   Role = "system"
)

// ActorRole identifies the actor by a role from the closed enum (RoleCI,
// RoleOperator, RoleAdmin, RoleSystem), written as "role:<role>". The caller
// passes a constant: any other value, including a user name or an email, is
// written as "unknown". An empty role gives the zero Actor.
func ActorRole(role Role) Actor {
	switch role {
	case "":
		return Actor{}
	case RoleCI, RoleOperator, RoleAdmin, RoleSystem:
		return Actor{"role:" + string(role)}
	}
	return Actor{"unknown"}
}

// String returns the value written in the span.
func (a Actor) String() string { return a.v }

// CancelInfo describes recovery.cancel (R6). RULES: Actor is a hash or a role,
// never free text (see Actor); Reason is bounded to MaxReasonBytes and MUST NOT
// contain PII (names, emails, tokens, account ids): the caller passes a short
// operational reason, and email-shaped tokens are redacted here only as a
// safety net.
type CancelInfo struct {
	Actor  Actor
	Reason string
}

// Attrs implements Attributer.
func (c CancelInfo) Attrs() []Attr {
	var b builder
	if c.Actor.v != "" {
		b.add(rawStr(AttrDeployCancelActor, c.Actor.v))
	}
	if c.Reason != "" {
		b.add(reason(AttrDeployCancelReason, c.Reason))
	}
	return b
}

// ReauthorizeInfo describes recovery.reauthorize (L4). Same RULES as CancelInfo:
// Actor is a hash or a role, Reason is at most MaxReasonBytes and PII-free.
type ReauthorizeInfo struct {
	Actor  Actor
	Reason string
}

// Attrs implements Attributer.
func (r ReauthorizeInfo) Attrs() []Attr {
	var b builder
	if r.Actor.v != "" {
		b.add(rawStr(AttrDeployReauthorizeActor, r.Actor.v))
	}
	if r.Reason != "" {
		b.add(reason(AttrDeployReauthorizeReason, r.Reason))
	}
	return b
}

// StackState is onboard.stack.state, the result of M1's stack check.
type StackState string

// Stack states (closed enum; a non-empty value outside it is written as "unknown").
const (
	StackAbsent     StackState = "absent"     // the stack does not exist: onboarding allowed
	StackPresent    StackState = "present"    // the stack exists: onboarding refused
	StackUnverified StackState = "unverified" // the check could not be completed
	// StackUnknown is what a non-empty value outside the enum is written as.
	StackUnknown StackState = "unknown"
)

// OnboardInfo describes the stack check that runs inside recovery.onboard (M1,
// called by S6). Checked is always written; State only when it is in the enum.
type OnboardInfo struct {
	StackChecked bool
	StackState   StackState
}

// Attrs implements Attributer.
func (o OnboardInfo) Attrs() []Attr {
	var b builder
	b.add(flag(AttrOnboardStackChecked, o.StackChecked))
	switch o.StackState {
	case "":
	case StackAbsent, StackPresent, StackUnverified:
		b.add(str(AttrOnboardStackState, string(o.StackState)))
	default:
		b.add(str(AttrOnboardStackState, string(StackUnknown)))
	}
	return b
}

// FinalCheckInfo is the event final_check of the rollout of a strict gradual plan: one per function judged by metrics, what the
// check after the 100% found. Decision is data_present (the new version had shown data in an earlier stage: nothing to wait for),
// waited_<n>s (its first datapoint arrived during the data grace, n seconds after the 100%) or no_data (the grace ran out).
type FinalCheckInfo struct {
	Function      string
	Decision      string
	GraceWaitedMS int64
}

// Attrs implements Attributer.
func (f FinalCheckInfo) Attrs() []Attr {
	var b builder
	b.str(AttrFunctionName, truncate(f.Function, MaxAttrStringBytes))
	b.str(AttrValidationDecision, f.Decision)
	b.add(num(AttrValidationGraceWaitedMS, f.GraceWaitedMS))
	return b
}

// ReleaseMetadataInfo is the event release_metadata of recovery.plan: what the plan decided about the release metadata
// of one function (kept or reset) and why. It exists for the functions that have no step, which have no function span.
type ReleaseMetadataInfo struct {
	Function, State, Reason string
}

// Attrs implements Attributer.
func (r ReleaseMetadataInfo) Attrs() []Attr {
	var b builder
	b.str(AttrFunctionName, truncate(r.Function, MaxAttrStringBytes))
	b.str(AttrFunctionReleaseMetadata, r.State)
	b.str(AttrFunctionReleaseMetadataReason, r.Reason)
	return b
}
