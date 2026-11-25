package model

// Availability is STATE.availability.
type Availability string

// Availability values.
const (
	AvailabilityAvailable Availability = "AVAILABLE"
	AvailabilityBusy      Availability = "BUSY"
	AvailabilityBlocked   Availability = "BLOCKED"
)

// OpKind is OP.kind.
type OpKind string

// Operation kinds. ONBOARD is the first-deploy registration (SPEC paso 0,
// caso B). A rollback is not a separate kind: it is the same operation with
// direction ROLLBACK.
const (
	OpKindDeploy  OpKind = "DEPLOY"
	OpKindOnboard OpKind = "ONBOARD"
	OpKindAdopt   OpKind = "ADOPT"
)

// OpStatus is OP.status. There is no FAILED: a failure leaves the op BLOCKED.
type OpStatus string

// Operation statuses. SUCCEEDED, ROLLED_BACK, CANCELLED and ADOPTED are final.
const (
	OpPending     OpStatus = "PENDING"
	OpRunning     OpStatus = "RUNNING"
	OpBlocked     OpStatus = "BLOCKED"
	OpRollingBack OpStatus = "ROLLING_BACK"
	OpSucceeded   OpStatus = "SUCCEEDED"
	OpRolledBack  OpStatus = "ROLLED_BACK"
	OpCancelled   OpStatus = "CANCELLED"
	OpAdopted     OpStatus = "ADOPTED"
)

// IsFinal reports whether no further transition is allowed.
func (s OpStatus) IsFinal() bool {
	switch s {
	case OpSucceeded, OpRolledBack, OpCancelled, OpAdopted:
		return true
	}
	return false
}

// Phase is OP.phase: what the op is doing inside its status.
type Phase string

// Operation phases (those named by the SPEC; owners may add more by changing
// this file through K0).
const (
	PhaseObserving               Phase = "OBSERVING"
	PhaseUpdatingCode            Phase = "UPDATING_CODE"
	PhaseUpdatingPublishedConfig Phase = "UPDATING_PUBLISHED_CONFIG"
	PhaseRollingOut              Phase = "ROLLING_OUT"
	PhaseValidatingService       Phase = "VALIDATING_SERVICE"
	PhaseReconciling             Phase = "RECONCILING"
	PhaseRestoring               Phase = "RESTORING"
	PhaseDone                    Phase = "DONE"
)

// Direction is OP.direction. Once ROLLBACK, never FORWARD again.
type Direction string

// Directions.
const (
	DirectionForward  Direction = "FORWARD"
	DirectionRollback Direction = "ROLLBACK"
)

// BlockReason is OP.blockReason.
type BlockReason string

// Block reasons.
const (
	BlockDrift                BlockReason = "DRIFT"
	BlockUnsupportedChange    BlockReason = "UNSUPPORTED_CHANGE"
	BlockAWSResultUnknown     BlockReason = "AWS_RESULT_UNKNOWN"
	BlockAWSError             BlockReason = "AWS_ERROR"
	BlockCheckFailed          BlockReason = "CHECK_FAILED"
	BlockLeaseLost            BlockReason = "LEASE_LOST"
	BlockArtifactUnavailable  BlockReason = "ARTIFACT_UNAVAILABLE"
	BlockIncompatibleExecutor BlockReason = "INCOMPATIBLE_EXECUTOR"
	BlockCodeStorageQuota     BlockReason = "CODE_STORAGE_QUOTA"
	BlockManualIntervention   BlockReason = "MANUAL_INTERVENTION"
)

// Classification is FUNCTION.classification.
type Classification string

// Function classes.
const (
	ClassNoop              Classification = "NOOP"
	ClassCodeOnly          Classification = "CODE_ONLY"
	ClassConfigOnly        Classification = "CONFIG_ONLY"
	ClassCodeAndConfig     Classification = "CODE_AND_CONFIG"
	ClassCreate            Classification = "CREATE"
	ClassDelete            Classification = "DELETE"
	ClassDrift             Classification = "DRIFT"
	ClassUnsupportedChange Classification = "UNSUPPORTED_CHANGE"
)

// StepStatus is STEP.status. INTENT -> UNKNOWN -> CONFIRMED | FAILED.
// A closed step is never modified; a retry creates a new step.
type StepStatus string

// Step statuses.
const (
	StepIntent    StepStatus = "INTENT"
	StepUnknown   StepStatus = "UNKNOWN"
	StepConfirmed StepStatus = "CONFIRMED"
	StepFailed    StepStatus = "FAILED"
)

// IsClosed reports whether the step can no longer change.
func (s StepStatus) IsClosed() bool { return s == StepConfirmed || s == StepFailed }

// CanTransitionTo encodes the step state machine. INTENT may go straight to
// CONFIRMED or FAILED (the answer arrived) or to UNKNOWN (no answer).
// UNKNOWN is resolved by reading AWS into CONFIRMED or FAILED. Closed steps
// have no transitions.
func (s StepStatus) CanTransitionTo(next StepStatus) bool {
	switch s {
	case StepIntent:
		return next == StepUnknown || next == StepConfirmed || next == StepFailed
	case StepUnknown:
		return next == StepConfirmed || next == StepFailed
	}
	return false
}

// StepKind is STEP.kind. It tells resume what to ask AWS to know whether the
// step was applied.
type StepKind string

// Step kinds. Owners of step families (X3-X9, R2, R5) use these; new kinds are
// added here by K0 only.
const (
	StepCreateFunction         StepKind = "CREATE_FUNCTION"
	StepUpdateCode             StepKind = "UPDATE_CODE"
	StepUpdatePublishedConfig  StepKind = "UPDATE_PUBLISHED_CONFIG"
	StepPublishVersion         StepKind = "PUBLISH_VERSION"
	StepUpdateUnpublishedField StepKind = "UPDATE_UNPUBLISHED_FIELD" // provisioned/reserved concurrency, async invoke, tags
	StepPreflight              StepKind = "PREFLIGHT"
	StepUpdateAlias            StepKind = "UPDATE_ALIAS"
	StepValidateStage          StepKind = "VALIDATE_STAGE"
	StepValidateService        StepKind = "VALIDATE_SERVICE"
	StepEnsureIAM              StepKind = "ENSURE_IAM"
	StepReconcileHTTPAPI       StepKind = "RECONCILE_HTTP_API"
	StepSyncTriggers           StepKind = "SYNC_TRIGGERS"
	StepDeleteFunction         StepKind = "DELETE_FUNCTION"
	StepTakeover               StepKind = "TAKEOVER"
	StepAdopt                  StepKind = "ADOPT"
)

// FieldAction says what a manifest does with one configuration field.
type FieldAction string

// Field actions.
const (
	FieldSet      FieldAction = "SET"      // apply this value
	FieldRemove   FieldAction = "REMOVE"   // remove it, only when explicitly requested
	FieldPreserve FieldAction = "PRESERVE" // do not touch
)
