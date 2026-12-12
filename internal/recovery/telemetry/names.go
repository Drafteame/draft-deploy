package telemetry

import (
	"go.opentelemetry.io/otel/attribute"
)

// TracerName is the instrumentation scope of every recovery span.
const TracerName = "github.com/Drafteame/draft-deploy/recovery"

// SpanName is the fixed name of a span of the catalog. It is a struct, not a
// string, so a helper cannot be called with a free string: the only values are
// the Span* variables below. Variable data goes in attributes, never in a name.
type SpanName struct{ s string }

// String returns the span name as exported.
func (n SpanName) String() string { return n.s }

// EventName is the fixed name of a span event of the catalog (see Event).
type EventName struct{ s string }

// String returns the event name as exported.
func (n EventName) String() string { return n.s }

var (
	spanRegistry  []SpanName
	eventRegistry []EventName
	attrRegistry  []attribute.Key
)

func span(s string) SpanName {
	n := SpanName{s}
	spanRegistry = append(spanRegistry, n)
	return n
}

func event(s string) EventName {
	n := EventName{s}
	eventRegistry = append(eventRegistry, n)
	return n
}

func key(s string) attribute.Key {
	k := attribute.Key(s)
	attrRegistry = append(attrRegistry, k)
	return k
}

// SpanNames lists every span name of the catalog.
func SpanNames() []SpanName { return append([]SpanName(nil), spanRegistry...) }

// EventNames lists every event name of the catalog.
func EventNames() []EventName { return append([]EventName(nil), eventRegistry...) }

// AttrKeys lists every attribute key of the catalog.
func AttrKeys() []attribute.Key { return append([]attribute.Key(nil), attrRegistry...) }

// Span names. The tree is documented in docs/recovery/CONTRACTS.md.
var (
	SpanRun             = span("deploy")
	SpanBusyWait        = span("deploy.wait")
	SpanPackageFetch    = span("recovery.package.fetch")
	SpanLeaseAcquire    = span("recovery.lease.acquire")
	SpanLeaseRenew      = span("recovery.lease.renew")
	SpanOnboard         = span("recovery.onboard")
	SpanObserve         = span("recovery.observe")
	SpanObserveFunction = span("recovery.observe.function")
	SpanPlan            = span("recovery.plan")
	SpanStep            = span("recovery.step")
	SpanStepIntent      = span("recovery.step.intent")
	SpanStepWait        = span("recovery.step.wait")
	SpanStepVerify      = span("recovery.step.verify")
	SpanStepConfirm     = span("recovery.step.confirm")
	SpanValidate        = span("recovery.validate")
	SpanPrune           = span("recovery.prune")
	SpanClose           = span("recovery.close")
	// Additions to the PLAN catalog (see CONTRACTS.md, "Catalog additions").
	SpanBaselinePut = span("recovery.baseline.put")
	SpanBaselineGet = span("recovery.baseline.get")
	SpanReauthorize = span("recovery.reauthorize")
	SpanCancel      = span("recovery.cancel")
	SpanTakeover    = span("recovery.takeover")
	SpanAdopt       = span("recovery.adopt")
)

// The phase model (see phases.go): with the default detail a deploy exports
// these spans in place of the fine grained ones above, which only the full
// detail (DRAFT_DEPLOY_OTEL_DETAIL=full) exports.
var (
	SpanPreflight   = span("deploy.preflight")    // before the package: the reads of the execution roles and aliases
	SpanPackage     = span("deploy.package")      // compile, zip and upload of the package (prepare)
	SpanPrepare     = span("deploy.prepare")      // lease, verify, observe, plan, baseline
	SpanPublish     = span("deploy.publish")      // code and configuration of the functions
	SpanFunction    = span("deploy.function")     // one per function, under publish
	SpanTrafficSwap = span("deploy.traffic_swap") // aliases, health and metrics
	SpanStage       = span("deploy.stage")        // one per VALIDATE_STAGE (gradual rollouts, bake)
	SpanFinalize    = span("deploy.finalize")     // triggers, deletes, prune, close
)

// Event names. Each one is a point in time inside a span, for things that
// repeat or happen at an instant (a retry, a lost lease). Aggregates stay in
// attributes (step.retry.count) so queries are cheap; events give the detail.
var (
	EventLive               = event("deploy.live") // the last alias reached 100% (only a deploy that got there)
	EventRetry              = event("retry")
	EventThrottled          = event("throttled")
	EventLeaseRenewFailed   = event("lease.renew_failed")
	EventLeaseLost          = event("lease.lost")
	EventTakeover           = event("takeover")
	EventDriftDetected      = event("drift.detected")
	EventReleaseMetadata    = event("release_metadata") // one per function of the plan: kept or reset, and why
	EventFinalCheck         = event("final_check")      // strict gradual: one per function judged by metrics, what the check after the 100% found
	EventBlocked            = event("blocked")
	EventOwnWriteRecognized = event("own_write_recognized")
	EventVerifyAlreadyDone  = event("verify.already_applied")
	EventPackageVerified    = event("package.verified")
	EventOnboardStackGone   = event("onboard.stack_gone") // M1: stack gone, onboarding allowed
)

// Attribute keys. Run-level keys marked (common) are copied to every
// recovery.step.
var (
	AttrDeployCommand        = key("deploy.command") // (common)
	AttrDeployService        = key("deploy.service") // (common)
	AttrDeployStage          = key("deploy.stage")   // (common)
	AttrDeployOpID           = key("deploy.op.id")
	AttrDeployOpKind         = key("deploy.op.kind")
	AttrDeployOpDirection    = key("deploy.op.direction")
	AttrDeployRequestHash    = key("deploy.request.hash")
	AttrDeployReleaseID      = key("deploy.release.id")
	AttrDeployReleaseVersion = key("deploy.release.version") // the version of the release (APP_VERSION): joins with the version tag of APM and logs
	AttrDeployActor          = key("deploy.actor")           // GITHUB_ACTOR of the CI run
	AttrAWSAccountID         = key("aws.account_id")
	AttrDeployGenerationBase = key("deploy.generation.base")
	AttrDeployGenerationDone = key("deploy.generation.closed")
	AttrDeployLeaseEpoch     = key("deploy.lease.epoch")
	AttrDeployRunAttempt     = key("deploy.run.attempt")
	AttrDeployResumed        = key("deploy.resumed")
	AttrDeployFunctionsCount = key("deploy.functions.count")
	AttrDeployStepsCount     = key("deploy.steps.count")
	AttrDeployStrategy       = key("deploy.strategy")     // direct | gradual
	AttrDeployToolVersion    = key("deploy.tool.version") // draft-deploy build that ran (the replay to CI Visibility drops service.version)
	// Result of the run, only on deploy.
	AttrDeployOutcome     = key("deploy.outcome")
	AttrTimeToLiveMS      = key("deploy.time_to_live_ms") // from the start of the deploy to the last alias at 100%; absent when it never got there
	AttrDeployBlockReason = key("deploy.block.reason")
	AttrDeployBlockStep   = key("deploy.block.step")
	AttrBusyWaitedS       = key("busy.waited_s")
	AttrDeployErrorID     = key("deploy.error.id")     // outcome catalog id (rolled_back.no_data, stale_package, ...)
	AttrDeployErrorTitle  = key("deploy.error.title")  // the one-line title a developer reads
	AttrDeployErrorAction = key("deploy.error.action") // the one thing to do
	// Contract additions (S3, R6, L4): request resolution and the actor/reason
	// of a cancel or a reauthorization. Actor is a hash or a role, reason is
	// bounded and PII-free (see Actor and MaxReasonBytes).
	AttrDeployRequestResolution = key("deploy.request.resolution")
	AttrDeployCancelActor       = key("deploy.cancel.actor")
	AttrDeployCancelReason      = key("deploy.cancel.reason")
	AttrDeployReauthorizeActor  = key("deploy.reauthorize.actor")
	AttrDeployReauthorizeReason = key("deploy.reauthorize.reason")

	AttrStepSeq            = key("step.seq")
	AttrStepKind           = key("step.kind")
	AttrStepFunction       = key("step.function")
	AttrStepStatus         = key("step.status")
	AttrStepAttempts       = key("step.attempts")
	AttrStepRetryCount     = key("step.retry.count")
	AttrStepRetryBackoffMS = key("step.retry.backoff_ms")
	AttrStepThrottled      = key("step.throttled.count")
	AttrStepAlreadyApplied = key("step.already_applied")
	AttrStepWaitMS         = key("step.wait_ms")
	AttrStepWaitPolls      = key("step.wait.polls")

	AttrLambdaRevisionBefore  = key("lambda.revision_id.before")
	AttrLambdaRevisionAfter   = key("lambda.revision_id.after")
	AttrLambdaVersion         = key("lambda.version")
	AttrLambdaVersionPrevious = key("lambda.previous_version") // deploy.function: the version the alias served before the deploy
	AttrLambdaCodeSHA256      = key("lambda.code_sha256")
	AttrLambdaCodeSizeBytes   = key("lambda.code_size_bytes")
	AttrLambdaMemoryMB        = key("lambda.memory_mb")
	AttrLambdaTimeoutS        = key("lambda.timeout_s")
	AttrLambdaProvisionedWant = key("lambda.provisioned.requested")
	AttrLambdaReservedWant    = key("lambda.reserved.requested")

	AttrErrorClass   = key("error.class")
	AttrErrorMessage = key("error.message")
	AttrErrorType    = key("error.type")
	AttrErrorStack   = key("error.stack")

	AttrDBConditionFailed  = key("db.condition_failed")
	AttrDBOwnWrite         = key("db.own_write")
	AttrDBTransactionItems = key("db.transaction.items")

	AttrLeaseOutcome     = key("lease.outcome")
	AttrLeaseRemainingMS = key("lease.remaining_ms")
	AttrLeaseHolderRunID = key("lease.holder.run_id")

	AttrPlanFunctionsNew           = key("plan.functions.new")
	AttrPlanFunctionsChangedCode   = key("plan.functions.changed_code")
	AttrPlanFunctionsChangedConfig = key("plan.functions.changed_config")
	AttrPlanFunctionsRuntimeOnly   = key("plan.functions.runtime_only")
	AttrPlanFunctionsUnchanged     = key("plan.functions.unchanged")
	AttrPlanFunctionsDelete        = key("plan.functions.delete")
	AttrPlanDriftDetected          = key("plan.drift.detected")
	AttrPlanDriftFunctions         = key("plan.drift.functions")
	AttrPlanIAMRemovals            = key("plan.iam.removals")

	AttrValidationTrafficClass       = key("validation.traffic_class")
	AttrValidationTrafficClassReason = key("validation.traffic_class_reason") // why the class is unmeasured (a fallback, never silent)
	AttrValidationInvocations        = key("validation.invocations")
	AttrValidationWindowS            = key("validation.window_s")
	AttrValidationErrorRate          = key("validation.error_rate")
	AttrValidationThreshold          = key("validation.threshold")
	AttrValidationHealthcheckStatus  = key("validation.healthcheck.status")
	AttrValidationHealthcheckLatency = key("validation.healthcheck.latency_ms")
	AttrValidationCloudWatchError    = key("validation.cloudwatch_error")
	AttrValidationTrafficRateRPS     = key("validation.traffic_rate_rps")     // Baseline: the median rate of the complete minutes of the lookback
	AttrValidationTrafficRequiredRPS = key("validation.traffic_required_rps") // Baseline: the rate the class with_traffic needs
	AttrValidationDecision           = key("validation.decision")
	AttrValidationGraceWaitedMS      = key("validation.grace_waited_ms") // final_check: how long the strict data grace waited for the first datapoint

	AttrPackageHash  = key("package.hash")
	AttrPackageBytes = key("package.bytes")
	AttrPackageFiles = key("package.files")

	AttrPruneDeleted      = key("prune.deleted")
	AttrPruneKeptBaseline = key("prune.kept.baseline")
	AttrPruneKeptOpenOp   = key("prune.kept.open_op")

	// Counters of the phase model: totals of the AWS calls made under a span.
	AttrAWSCalls                      = key("aws.calls")
	AttrAWSRetries                    = key("aws.retries")
	AttrAWSThrottles                  = key("aws.throttles")
	AttrFunctionClass                 = key("function.class")                   // deploy.function: planner class
	AttrFunctionChangedFields         = key("function.changed_fields")          // deploy.function: config fields the deploy changes (names)
	AttrFunctionChangedEnvKeys        = key("function.changed_env_keys")        // deploy.function: NAMES of the environment variables it changes, never values
	AttrFunctionTrigger               = key("function.trigger")                 // deploy.function: http, sqs, schedule, ...
	AttrFunctionReleaseMetadata       = key("function.release_metadata")        // deploy.function: kept (the deployed APP_VERSION, DD_VERSION, DD_GIT_COMMIT_SHA stay) or reset (the package values apply)
	AttrFunctionReleaseMetadataReason = key("function.release_metadata_reason") // why it is reset
	AttrLambdaRuntime                 = key("lambda.runtime")
	AttrLambdaArchitecture            = key("lambda.architecture")
	AttrPhaseSteps                    = key("phase.steps")    // ledger steps run under the span
	AttrLeaseRenewals                 = key("lease.renewals") // renewals during the span

	// Rollout and stage attributes of the phase model.
	AttrTrafficPercent       = key("traffic.percent")      // deploy.stage: percent of traffic on the new version
	AttrStageKind            = key("stage.kind")           // deploy.stage: "step" | "bake"
	AttrRolloutPreflightOK   = key("rollout.preflight.ok") // deploy.traffic_swap: health invokes that passed before the move
	AttrRolloutPreflightFail = key("rollout.preflight.failed")
	AttrRolloutPingsOK       = key("rollout.pings.ok") // deploy.traffic_swap: health invokes after the move (direct: the final pings)
	AttrRolloutPingsFail     = key("rollout.pings.failed")
	AttrRolloutPingsWaitMS   = key("rollout.pings.wait_ms") // deploy.traffic_swap: time slept between the pings (not the invokes)
	AttrRolloutHTTPAPIMS     = key("rollout.http_api.ms")   // deploy.traffic_swap: time of an HTTP API reconcile that ran inside it
	AttrFinalizeHTTPAPIMS    = key("finalize.http_api.ms")  // deploy.finalize: time of the HTTP API reconcile
	AttrPublishHTTPAPIMS     = key("publish.http_api.ms")   // deploy.publish: time of an HTTP API reconcile that ran before the rollout
	// Where deploy.prepare spent its time (sub-steps folded into the phase) and what it waited for.
	AttrPrepareLeaseMS     = key("prepare.lease.ms")
	AttrPrepareVerifyMS    = key("prepare.verify.ms")
	AttrPrepareObserveMS   = key("prepare.observe.ms")
	AttrPreparePlanMS      = key("prepare.plan.ms")
	AttrPrepareBaselineMS  = key("prepare.baseline.ms")
	AttrPrepareValidateMS  = key("prepare.validate.ms")
	AttrPrepareUntrackedMS = key("prepare.untracked.ms") // the rest: time with no span of the catalog running
	AttrObserveRetries     = key("observe.retries")      // observations repeated because the functions were still updating
	AttrObserveWaitMS      = key("observe.wait_ms")      // time slept between those observations
	AttrRolloutDecision    = key("rollout.decision")     // deploy.traffic_swap: promote | rollback
	// Functions of the run by planner class, on deploy.
	AttrFunctionsNoop          = key("deploy.functions.noop")
	AttrFunctionsCodeOnly      = key("deploy.functions.code_only")
	AttrFunctionsConfigOnly    = key("deploy.functions.config_only")
	AttrFunctionsCodeAndConfig = key("deploy.functions.code_and_config")
	AttrFunctionsCreate        = key("deploy.functions.create")
	AttrFunctionsDelete        = key("deploy.functions.delete")

	// Additions to the PLAN catalog.
	AttrFunctionName     = key("function.name") // recovery.observe.function
	AttrObserveFunctions = key("observe.functions.count")
	AttrBaselineSHA256   = key("baseline.sha256")
	AttrBaselineBytes    = key("baseline.bytes")

	// Stack check of M1, inside recovery.onboard (S6).
	AttrOnboardStackChecked = key("onboard.stack.checked")
	AttrOnboardStackState   = key("onboard.stack.state")

	// Event-only attributes.
	AttrAttempt   = key("attempt")
	AttrBackoffMS = key("backoff_ms")
)

// Error classes: the closed enum of error.class.
const (
	ClassThrottle          = "throttle"
	ClassTimeout           = "timeout"
	ClassServer5xx         = "server_5xx"
	ClassConditionalFailed = "conditional_failed"
	ClassLostResponse      = "lost_response"
	ClassValidation        = "validation"
	ClassPermission        = "permission"
	ClassNotFound          = "not_found"
	ClassConflict          = "conflict"
	ClassCapacity          = "capacity" // provisioned concurrency FAILED or timed out waiting for capacity
	ClassCanceled          = "canceled"
	ClassUnknown           = "unknown"
)

// Classes lists the error classes (the closed enum).
func Classes() []string {
	return []string{
		ClassThrottle, ClassTimeout, ClassServer5xx, ClassConditionalFailed, ClassLostResponse,
		ClassValidation, ClassPermission, ClassNotFound, ClassConflict, ClassCapacity, ClassCanceled, ClassUnknown,
	}
}

// IsClass reports whether c belongs to the closed enum of error classes.
func IsClass(c string) bool {
	for _, k := range Classes() {
		if k == c {
			return true
		}
	}
	return false
}
