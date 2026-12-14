package model

// Availability is STATE.availability.
type Availability string

// Availability values.
const (
	AvailabilityAvailable Availability = "AVAILABLE"
	AvailabilityBusy      Availability = "BUSY"
	AvailabilityBlocked   Availability = "BLOCKED"
	// AvailabilityExited is shown by `status` for a service that left draft-deploy (STATE.exited).
	// It is never stored: the row keeps AVAILABLE and the markers say the rest.
	AvailabilityExited Availability = "EXITED"
)

// OpKind is OP.kind.
type OpKind string

// Operation kinds. ONBOARD is the first-deploy registration (SPEC paso 0,
// caso B). A rollback is not a separate kind: it is the same operation with
// direction ROLLBACK. REVERT (DEV-943) is its own operation: it starts on a free
// service and moves the live aliases back to the versions of an earlier generation;
// it is FORWARD, closes SUCCEEDED with a new generation, and a person who wants it
// finished after a cut runs `revert` again (it is not a deploy: resume refuses it).
const (
	OpKindDeploy  OpKind = "DEPLOY"
	OpKindOnboard OpKind = "ONBOARD"
	OpKindAdopt   OpKind = "ADOPT"
	// OpKindExit records that the service went back to Serverless (DEV-964).
	OpKindExit   OpKind = "EXIT"
	OpKindRevert OpKind = "REVERT"
)

// OpStatus is OP.status. A failure that stopped with no traffic change and
// that nobody has to decide on ends FAILED (contract-12); every other failure
// leaves the op BLOCKED until someone decides.
type OpStatus string

// Operation statuses. SUCCEEDED, ROLLED_BACK, CANCELLED, ADOPTED, FAILED and NOOP
// are final.
const (
	OpPending     OpStatus = "PENDING"
	OpRunning     OpStatus = "RUNNING"
	OpBlocked     OpStatus = "BLOCKED"
	OpRollingBack OpStatus = "ROLLING_BACK"
	OpSucceeded   OpStatus = "SUCCEEDED"
	OpRolledBack  OpStatus = "ROLLED_BACK"
	OpCancelled   OpStatus = "CANCELLED"
	OpAdopted     OpStatus = "ADOPTED"
	// OpFailed: the forward deploy ended with NO traffic change (the alias of no
	// function moved, or a verified read proved a pending move was not applied).
	// The service is AVAILABLE again, generation and baseline are untouched, and
	// nobody has to decide: a new deploy can start. Reached only through
	// CanFail (PENDING or RUNNING, direction FORWARD). See CONTRACTS, "OP FAILED".
	OpFailed OpStatus = "FAILED"
	// OpNoop: a re-run of the package that is already live found nothing to change (every
	// function NOOP, no step). The service is AVAILABLE again and generation and baseline are
	// untouched, so `revert` still goes to the last real release. See CONTRACTS, "OP NOOP".
	OpNoop OpStatus = "NOOP"
)

// IsFinal reports whether no further transition is allowed.
func (s OpStatus) IsFinal() bool {
	switch s {
	case OpSucceeded, OpRolledBack, OpCancelled, OpAdopted, OpFailed, OpNoop:
		return true
	}
	return false
}

// CanFail reports whether an op in status from, going in direction dir, may end
// FAILED. Only a FORWARD op that is PENDING or RUNNING can: a ROLLBACK that
// fails BLOCKS (the service is half restored and a person decides), BLOCKED and
// ROLLING_BACK ops have a person or a rollback in charge, and final ops never
// change. "No traffic change" is a fact the closer must have established (see
// FailReason); the status machine cannot know it.
func CanFail(from OpStatus, dir Direction) bool {
	return dir == DirectionForward && (from == OpPending || from == OpRunning)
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

// FailReason is OP.failReason: why an op ended FAILED (never set on another
// status). Each reason is a closed claim that traffic did not change, and the
// model cannot check it: the WRITER owes the proof (see each reason). The set
// is deliberately closed to ONE reason; a new one is a K0 change with its own
// proof obligation.
type FailReason string

// Fail reasons.
const (
	// FailVerifiedNotApplied: an UPDATE_ALIAS was left INTENT or UNKNOWN and a
	// verified read of AWS proved it was NOT applied (the step is closed FAILED),
	// AND every alias of the run was verified unmoved: no function has a moved
	// alias that was not restored. Whoever writes it owes both facts.
	FailVerifiedNotApplied FailReason = "VERIFIED_NOT_APPLIED"
	// FailPreflightRefused: a REVERT refused to start because a version it would go
	// back to no longer exists or its code hash differs. It is written only while the
	// ledger of the operation holds no UPDATE_ALIAS at all, so no alias moved; whoever
	// writes it owes that fact (the preflight only reads AWS).
	FailPreflightRefused FailReason = "PREFLIGHT_REFUSED"
)

// Valid reports whether r is one of the defined reasons.
func (r FailReason) Valid() bool { return r == FailVerifiedNotApplied || r == FailPreflightRefused }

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
	StepSyncSecrets            StepKind = "SYNC_SECRETS"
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
