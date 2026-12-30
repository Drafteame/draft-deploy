package model

// Key is embedded by every row: the table's PK and SK.
type Key struct {
	PK string `dynamodbav:"PK"`
	SK string `dynamodbav:"SK"`
}

// State is the STATE row: one per service and stage. It says whether a deploy
// can start and who is deploying.
type State struct {
	Key
	Availability Availability `dynamodbav:"availability"`
	Generation   int64        `dynamodbav:"generation"` // closed deploys; +1 per close
	// BaselineRef is the EXACT S3 URI of the baseline of this generation
	// (contract-13): .../baselines/<service>/<stage>/<generation>-<sha256>.json.
	// It is the only way to locate the baseline: readers take it from here and
	// never build a key from the generation.
	BaselineRef string `dynamodbav:"baselineRef,omitempty"`
	// BaselineSHA256 is the SHA-256 of the baseline document that BaselineRef
	// points to (the key carries it too). Whoever reads the baseline (drift,
	// rollback, adopt) passes both to baseline.Get, which requires it, so a
	// baseline that was altered or replaced is rejected.
	BaselineSHA256    string `dynamodbav:"baselineSha256,omitempty"`
	ActiveOperationID string `dynamodbav:"activeOperationId,omitempty"`
	LeaseOwner        string `dynamodbav:"leaseOwner,omitempty"`
	LeaseEpoch        int64  `dynamodbav:"leaseEpoch"`               // fencing turn; +1 per acquire/takeover
	LeaseExpiresAt    int64  `dynamodbav:"leaseExpiresAt,omitempty"` // epoch milliseconds (UTC); compared in conditions
	LeaseRunID        string `dynamodbav:"leaseRunId,omitempty"`     // "<github run>/<attempt>"
	// YieldedRunID is the run ("<github run>/<attempt>") that gave up the reservation of its open operation at a clean cut
	// (DEV-1521). Only YieldWrite sets it: a BUSY service with an operation and no leaseOwner names the run that stopped.
	YieldedRunID string `dynamodbav:"yieldedRunId,omitempty"`
	// Exited marks a service that left draft-deploy (DEV-964, `exit`): every command but the
	// re-onboarding refuses it. The other fields say when, from which generation and stack, and
	// which EXIT operation; they stay after the re-onboarding as audit, only Exited is cleared.
	Exited           bool   `dynamodbav:"exited,omitempty"`
	ExitedAt         int64  `dynamodbav:"exitedAt,omitempty"` // epoch milliseconds (UTC)
	ExitedGeneration int64  `dynamodbav:"exitedGeneration,omitempty"`
	ExitedStackID    string `dynamodbav:"exitedStackId,omitempty"`
	ExitOpID         string `dynamodbav:"exitOpId,omitempty"`
}

// Request is the REQUEST#<hash> row: makes a deploy request idempotent.
type Request struct {
	Key
	OperationID string `dynamodbav:"operationId"`
}

// Op is the OP#<id> row: one deploy, rollback (same op, direction ROLLBACK),
// onboard or adopt.
type Op struct {
	Key
	Kind           OpKind      `dynamodbav:"kind"`
	Status         OpStatus    `dynamodbav:"status"`
	Phase          Phase       `dynamodbav:"phase,omitempty"`
	Direction      Direction   `dynamodbav:"direction"`
	Revision       int64       `dynamodbav:"revision"` // optimistic control for this row
	BaseGeneration int64       `dynamodbav:"baseGeneration"`
	PackageRef     string      `dynamodbav:"packageRef,omitempty"` // s3://.../manifest.json
	BlockReason    BlockReason `dynamodbav:"blockReason,omitempty"`
	BlockedStep    int64       `dynamodbav:"blockedStep,omitempty"`
	// BlockDetail is the one line that says what blocked the op (for DRIFT: the function, field, old and new value of the first
	// changes), written with BlockReason so a later run that finds the service blocked can say it. Bounded, no secrets, may be
	// absent (rows written before the field existed).
	BlockDetail string `dynamodbav:"blockDetail,omitempty"`
	// BlockedAt is when the op was blocked, epoch milliseconds (UTC), written
	// together with BlockReason. `status --blocked` (R6, C4) reports it as
	// `since`. Zero (attribute absent) means "not recorded": rows written
	// before the field existed.
	BlockedAt int64 `dynamodbav:"blockedAt,omitempty"`
	// FailReason and FailedStep are written together with status FAILED
	// (contract-12): why it failed and the ledger step to blame (0 = none).
	// Never set on another status.
	FailReason       FailReason `dynamodbav:"failReason,omitempty"`
	FailedStep       int64      `dynamodbav:"failedStep,omitempty"`
	ClosedGeneration int64      `dynamodbav:"closedGeneration,omitempty"`
	AdoptActor       string     `dynamodbav:"adoptActor,omitempty"`
	AdoptReason      string     `dynamodbav:"adoptReason,omitempty"`
	// Cancel audit (R6, `cancel`): only when the op ended CANCELLED. CancelActor
	// is a hash or a role, never a name or an email; CancelReason is the short
	// operational reason, without PII (telemetry bounds it to 128 bytes).
	CancelActor  string `dynamodbav:"cancelActor,omitempty"`
	CancelReason string `dynamodbav:"cancelReason,omitempty"`
	// IAM removal audit (DEV-904, `deploy --allow-iam-removal --reason`): the reason (one plain line, at most
	// MaxAdoptReasonBytes, validated like an adopt reason) and who ran it (a hash or a role, never a name or an
	// email), written in the same transaction that closes the operation.
	IAMRemovalActor  string `dynamodbav:"iamRemovalActor,omitempty"`
	IAMRemovalReason string `dynamodbav:"iamRemovalReason,omitempty"`
	// Route removal audit (`deploy --allow-route-removal --reason`): same rule as the IAM one, written in the write that moves
	// the operation to RUNNING, only when the HTTP API reimport removes routes.
	RouteRemovalActor  string `dynamodbav:"routeRemovalActor,omitempty"`
	RouteRemovalReason string `dynamodbav:"routeRemovalReason,omitempty"`
	// Secrets sync (recoverable mode, `secrets` block of service.pkl): SecretsSyncName is the Secrets Manager secret the
	// deploy syncs, written in the update that moves the OP to RUNNING so a resume (which reads no EJSON flag) still plans
	// the SYNC_SECRETS step. SecretsDeletedFrom is that secret and SecretsDeletedKeys are the NAMES (never values) of the keys the deploy removed from the secret
	// after the rollout; SecretsPrunePreviousVersion and SecretsPruneVersion are the secret versions around that removal,
	// for the restore command of rollback and revert.
	// SecretsDeletedKeys is a JSON array of strings (a plain string attribute, like the rest of the audit fields).
	SecretsSyncName             string `dynamodbav:"secretsSyncName,omitempty"`
	SecretsDeletedFrom          string `dynamodbav:"secretsDeletedFrom,omitempty"`
	SecretsDeletedKeys          string `dynamodbav:"secretsDeletedKeys,omitempty"`
	SecretsPrunePreviousVersion string `dynamodbav:"secretsPrunePreviousVersion,omitempty"`
	SecretsPruneVersion         string `dynamodbav:"secretsPruneVersion,omitempty"`
	ObservedRef                 string `dynamodbav:"observedRef,omitempty"` // ONBOARD: s3://.../observed-<op>.json
	// EXIT (DEV-964): who ran it, when (epoch milliseconds, UTC) and the CloudFormation stack that owns the
	// service again; BaseGeneration is the generation it left at. A re-onboarding ONBOARD op links the EXIT op.
	Actor    string `dynamodbav:"actor,omitempty"`
	At       int64  `dynamodbav:"at,omitempty"`
	StackID  string `dynamodbav:"stackId,omitempty"`
	LinkedOp string `dynamodbav:"linkedOp,omitempty"`
	// ReleaseSHA is the commit (GITHUB_SHA) of the checkout that created the
	// operation (contract-14), written once by whoever creates the OP row and
	// never modified. `resume` runs only from that same SHA: the policy (IAM,
	// HTTP API, healthchecks, rollout flags) comes from the checkout, not from
	// the package. Empty means an OP created before the field or without it;
	// there is NO fallback (resume refuses it).
	ReleaseSHA string `json:"releaseSha,omitempty" dynamodbav:"releaseSha,omitempty"`
	// ReleaseVersion is the release version (DEPLOY_VERSION) of the deploy that created the operation, trimmed, written once
	// with the OP row. Optional: absent when the deploy had none and on operations created before the field existed.
	ReleaseVersion string `json:"releaseVersion,omitempty" dynamodbav:"releaseVersion,omitempty"`
	// Branch and Trigger say where a deploy came from, to know who has a service live in a stage: the branch being deployed
	// (DEPLOY_BRANCH) and what started it (DEPLOY_TRIGGER: manual, merge, tag or recover). Written once with the OP row of a
	// deploy, together with Actor (GITHUB_TRIGGERING_ACTOR, else GITHUB_ACTOR). All optional: an operation created before them,
	// or by a run that had none, has them empty and every reader must accept that.
	Branch  string `dynamodbav:"branch,omitempty"`
	Trigger string `dynamodbav:"trigger,omitempty"`
	// RolledBackBy is who ran the `rollback` or `revert` command that closed the operation (GITHUB_TRIGGERING_ACTOR, else
	// GITHUB_ACTOR), written in the close transaction. It is not Actor, which stays who started the deploy. Absent when the
	// operation was rolled back by the deploy itself, when the CI exported no actor and in an op from before the field.
	RolledBackBy string `dynamodbav:"rolledBackBy,omitempty"`
	// ClosedAt is when the operation closed into ClosedGeneration (epoch milliseconds, UTC), set by the close transaction.
	// Absent on operations closed before the field existed and on those that close without raising the generation.
	ClosedAt int64 `dynamodbav:"closedAt,omitempty"`
	// Reauthorization of a package prepared against an old generation (L4,
	// `reauthorize`). Separate from AdoptActor and AdoptReason on purpose: an op
	// can carry an adopted drift AND a reauthorization, and each one is its own
	// audit record (who, why, from which generation).
	ReauthorizedBy             string `dynamodbav:"reauthorizedBy,omitempty"`
	ReauthorizeReason          string `dynamodbav:"reauthorizeReason,omitempty"`
	ReauthorizedFromGeneration int64  `dynamodbav:"reauthorizedFromGeneration,omitempty"`
	// TraceParent is the W3C traceparent of the deploy span of the FIRST
	// run of this operation. The first run stores it; every later run (resume,
	// takeover, re-run) links its deploy span to it (O0, telemetry).
	TraceParent string `dynamodbav:"traceParent,omitempty"`
	// RevertToGeneration and RevertFunction are the target of a REVERT, written once
	// when the operation is created: the generation whose baseline the aliases go back
	// to and the function key it was limited to ("" = the whole service). A revert that
	// was cut and is run again continues THIS target, whatever the flags of the new run say.
	// BaselineRef and BaselineSHA256 (contract-16) are the exact S3 URI and the SHA-256 of the baseline the
	// operation wrote when it closed (ClosedGeneration), set in the same fenced close transaction. They let a
	// reader find the baseline of any past generation from its OP row without listing S3. Absent on an op closed
	// before the field existed, and on an op that wrote no baseline (FAILED, CANCELLED).
	BaselineRef        string `dynamodbav:"baselineRef,omitempty"`
	BaselineSHA256     string `dynamodbav:"baselineSha256,omitempty"`
	RevertToGeneration int64  `dynamodbav:"revertToGeneration,omitempty"`
	RevertFunction     string `dynamodbav:"revertFunction,omitempty"`
}

// FunctionRow is the OP#<id>#FUNCTION#<fn> row: one function of one op.
type FunctionRow struct {
	Key
	Classification Classification `dynamodbav:"classification"`
	// Revision is the optimistic control of this row (a missing attribute is 0).
	// The store increments it on every update; callers pass it back as the
	// expected revision of the next update.
	Revision int64 `dynamodbav:"revision,omitempty"`
	// BlueVersion and TrafficClass are the alias baseline of this function,
	// persisted by G1-B once, BEFORE the first alias movement, and never
	// overwritten (see CONTRACTS.md, "Alias baseline persistence"). Both empty
	// means the alias is new (or the baseline was not recorded).
	BlueVersion  string       `json:"blueVersion,omitempty" dynamodbav:"blueVersion,omitempty"`
	TrafficClass TrafficClass `json:"trafficClass,omitempty" dynamodbav:"trafficClass,omitempty"`
	// FailureCause is why the lane of this function failed (error class and a bounded, single line
	// message, never a payload), written best effort by the run that stopped it. Additive and optional:
	// `status` shows it, nothing decides on it. Absent when the lane did not fail.
	FailureCause string `json:"failureCause,omitempty" dynamodbav:"failureCause,omitempty"`
}

// TrafficClass is the traffic class of the blue version, measured before the
// alias moves. It mirrors telemetry.TrafficClass (same string values): model
// cannot import telemetry because telemetry imports model.
type TrafficClass string

// Traffic classes (same values as telemetry.TrafficLow / TrafficWithTraffic).
const (
	TrafficLow         TrafficClass = "low"
	TrafficWithTraffic TrafficClass = "with_traffic"
)

// AliasBaseline is what a reader (R3, R4, status) rebuilds from a FunctionRow
// instead of recomputing it once the alias moved.
type AliasBaseline struct {
	// BlueVersion is the version the alias pointed to; empty for a new alias.
	BlueVersion string
	// Traffic is the class of BlueVersion; empty when it was not recorded. A
	// recorded value this build does not know is read as TrafficLow.
	Traffic TrafficClass
}

// NewAlias reports that the alias did not exist before the deploy.
func (b AliasBaseline) NewAlias() bool { return b.BlueVersion == "" }

// AliasBaseline builds the baseline from the persisted fields. Pure: no I/O and
// no recomputation.
func (r FunctionRow) AliasBaseline() AliasBaseline {
	t := r.TrafficClass
	switch t {
	case "", TrafficLow, TrafficWithTraffic:
	default:
		t = TrafficLow
	}
	return AliasBaseline{BlueVersion: r.BlueVersion, Traffic: t}
}

// Step is the OP#<id>#STEP#<%012d> row: one AWS call, written twice (intent,
// then result). Never modified once closed.
type Step struct {
	Key
	Kind    StepKind   `dynamodbav:"kind"`
	Status  StepStatus `dynamodbav:"status"`
	Desired string     `dynamodbav:"desired,omitempty"` // what AWS was asked; compared with AWS on resume
	// Function is the Lambda function this step is about (contract-14): the
	// plain function name, written by the engine from Spec.Function when it
	// writes the INTENT, and never changed. Empty means a global step that
	// belongs to no single function (ENSURE_IAM, RECONCILE_HTTP_API, TAKEOVER,
	// ADOPT) OR a row written before the field existed: there is NO fallback
	// that derives the function from Desired, so a reader that needs the
	// function of an empty-Function step must block, not guess.
	Function    string `json:"function,omitempty" dynamodbav:"function,omitempty"`
	ExecutionID string `dynamodbav:"executionId,omitempty"`
	LeaseEpoch  int64  `dynamodbav:"leaseEpoch"` // turn under which the step was written
	Result      string `dynamodbav:"result,omitempty"`
	// ConfirmedAt is when the step ended CONFIRMED, in Unix milliseconds of the store's clock. Resume uses it to go on judging the
	// hold of a rollout stage from the move that started it, instead of starting the window again. Rows written before the field
	// existed have none (0): the reader falls back to the time it reads them.
	ConfirmedAt int64 `dynamodbav:"confirmedAt,omitempty"`
	// TAKEOVER steps.
	PreviousOwner string `dynamodbav:"previousOwner,omitempty"`
	ConfirmedBy   string `dynamodbav:"confirmedBy,omitempty"`
	// ADOPT steps.
	ObservedRef string `dynamodbav:"observedRef,omitempty"`
	Actor       string `dynamodbav:"actor,omitempty"`
	Reason      string `dynamodbav:"reason,omitempty"`
	// FailureCause is why the run stopped at this GLOBAL step (one that belongs to no function: SYNC_TRIGGERS,
	// RECONCILE_HTTP_API, ENSURE_IAM): error class and a bounded single line message. Additive and optional,
	// written best effort after the failure; `status` shows it, nothing decides on it.
	FailureCause string `json:"failureCause,omitempty" dynamodbav:"failureCause,omitempty"`
	// Revision is the optimistic control of this row (a missing attribute is 0).
	// A step is written at least twice (intent, then result), so the second
	// write needs the revision the first one left.
	Revision int64 `dynamodbav:"revision,omitempty"`
}

// OnboardGeneration is the STATE.generation that a successful onboarding leaves
// (the baseline it writes is generation 1). `prepare` stores it as the base
// generation when STATE does not exist yet, so the first deploy after the
// onboarding is not stale. S6 imports it; nothing here writes STATE.
const OnboardGeneration int64 = 1
