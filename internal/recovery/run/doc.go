// Package run orchestrates a complete recoverable deploy.
//
// # Split of the work (G1-A and G1-B)
//
// G1-A (this file set) takes a deploy from "a prepared package and an opt-in" to
// "the operation exists, the lease is held and renewed, and the PLAN is built":
//
//	Run(ctx, Deps, Input) -> *Session{Ctx, Lease, Op, Plan, Kit}
//
// It never executes a step. G1-B takes the Session and runs Plan.Steps in order
// through Session.Kit (validate, prune, close, release), then calls
// Session.Finish. The types G1-B consumes are Session, Plan, PlanStep, StepSpec
// and Kit; everything else is internal to Run.
//
// The order inside Run is fixed by the SPEC and by CONTRACTS ("Obligaciones de G1"):
//
//  1. resolve the idempotent request (store.ResolveRequest) and open recovery.run;
//  2. verify the package (pkgstore.Verify), errors mapped to a block reason;
//  3. onboard the service when STATE is missing (before acquiring);
//  4. planner.CheckManifestGeneration BEFORE any effect (stale package stops here
//     unless Input.Reauthorize is set);
//  5. acquire the lease: STATE reservation + OP (+ REQUEST) in ONE transaction, and
//     start the renewal goroutine (see renewer);
//  6. observe AWS, detect drift against the baseline, classify, check IAM, build
//     the plan (recovery.plan), write the FUNCTION rows.
//
// # Lease and context
//
// Session.Ctx is the work context. The renewer cancels it (with a cause that
// wraps store.ErrLeaseLost or ErrRenewalFailed) BEFORE the lease expires: some
// reads carry no lease Guard (CloudWatch, GetFunction, GetAlias), so only the
// cancellation protects them.
//
// # When Run fails after acquiring
//
// A failure that Run can describe (drift, a failed check, a refused plan) writes
// the block (OP and STATE BLOCKED) and returns *BlockedError. A failure that
// cannot be written under the lease (the context was canceled, the lease was
// lost, a read of the OP failed) does NOT release the reservation: the service
// stays BUSY and the OP PENDING until the lease expires (up to 5 minutes) and R2
// takes the turn.
//
// # G1-B: executing the plan
//
//	Session.Execute() -> *Result      (Deploy = Run + Execute + Finish, with a Report)
//
// Execute runs Plan.Steps in order through the Kit, then X9 (prune), a NEW
// observation of AWS, the baseline of generation+1 written from that observation,
// and the close (S5), which releases the lease in the same transaction. The OP goes
// PENDING -> RUNNING before the first step and its phase follows the step kinds
// (UPDATING_CODE, UPDATING_PUBLISHED_CONFIG, ROLLING_OUT, VALIDATING_SERVICE); DONE
// is the close's.
//
// Order guarantees, each pinned by a test: the function steps of every class come
// before RECONCILE_HTTP_API; every VALIDATE_SERVICE row is adjacent and after all of
// them; DELETE_FUNCTION and then RemoveStale come after VALIDATE_SERVICE; prune
// comes after the last step and before the close; the baseline is observed after
// all the steps. The renewal stops right before the close (the close releases the
// lease; a renewal after it would be refused by the fence and report a lost lease).
//
// Failure (decided by Nico): when a step fails after the alias of ANY function moved
// (a validation, a runtime field, RECONCILE_HTTP_API, SYNC_TRIGGERS, a delete, any later
// step), every moved function is restored, in REVERSE order of the movement and without
// stopping at a restoration that fails, each one validated (the restore of
// alias.Controller, VALIDATE_SERVICE included). The OP turns to ROLLBACK and closes
// ROLLED_BACK through S5 (generation+1, a baseline observed after the restore, exit code
// 3) ONLY if every restoration was validated AND the step that failed is known to have
// applied nothing. Otherwise it BLOCKS for a person (R4) and says which functions came
// back and which did not (RestoreError). Code, configuration and the fields outside
// the version are NOT reverted.
//
// Final-state rule: if NO alias moved (every UPDATE_ALIAS was verified not applied, rejected
// outright or never attempted) the operation ends FAILED instead (CloseFailed, see below), so
// an UPDATE_ALIAS verified not applied or rejected is never restored (moveNeverApplied) and the
// outcome does not depend on whether the verify read worked inside the step or later.
//
// The failed step decides ROLLED_BACK or BLOCKED by whether its effect reaches traffic,
// the API or the triggers (decided by Nico), read from the ledger and never guessed
// (stepNotApplied):
//
//   - Closes ROLLED_BACK: no failing step (a validation); a rejection of the CALL (AWS refused
//     the request); engine.ErrNotApplied (a verify read AWS); UPDATE_CODE,
//     UPDATE_PUBLISHED_CONFIG or PUBLISH_VERSION applied and then failed by a later check
//     or wait (ErrLatestMismatch, ErrPublishedMismatch, ErrUpdateFailed): a normal rollback
//     leaves those steps CONFIRMED and $LATEST is not reverted (SPEC), and the next deploy
//     does not read the changed $LATEST as drift (TestNextDeployAfterARolledBackOne...,
//     with the real L1 and L3, code and configuration); but only if no trigger of the plan
//     is bound to $LATEST: the REAL event source mappings of every remaining function are read
//     through the lister of X5 (Clients.Lifecycle) and one whose FunctionArn has no qualifier,
//     or a mapping list that cannot be read, BLOCKS; the plan's own triggers are a
//     complement. Residual limits: EventBridge rules (no reverse lookup from a function; the option
//     would be events:ListRuleNamesByTarget, which needs a new permission in the CI role and a new
//     interface, and is NOT done),
//     direct invocations by ARN without a qualifier, S3, SNS and other sources, and the
//     routes of the HTTP API.
//     Also provisioned concurrency that was put and did not become READY: asked for by
//     Nico and parity with the default deploy (bluegreen.go); the traffic is back and the
//     provisioned configuration stays as left. Reserved concurrency, tags and async invoke
//     are one call each with no wait after it (steps/runtime): a FAILED is a rejection.
//   - BLOCKS: CREATE_FUNCTION created and then found broken (ErrCreateFailed: an orphan
//     function outside the baseline); a step INTENT or UNKNOWN (the engine refuses further
//     steps after it: nothing is restored, resume resolves it); a multi-call step
//     (RECONCILE_HTTP_API, SYNC_TRIGGERS, ENSURE_IAM) that FAILED without a verify.
//
// Earlier CONFIRMED steps that restoring the aliases does not undo also block: a
// DELETE_FUNCTION (it cannot come back), a RECONCILE_HTTP_API (an already promoted stage
// is undone by R4's RestoreStage) and a SYNC_TRIGGERS in mode apply (its result does not
// say whether a source was added, and the restored old code would receive its events, so
// it is treated as possibly adding; a removal and ENSURE_IAM are ignored). A function
// whose alias is on a version that is neither the one this run published nor the previous
// one (someone moved it) is not "restored": it is reported with the version found. With no
// alias actually moved (a pending move verified not applied) there is nothing to restore
// and it blocks. A restoration that is itself left INTENT or UNKNOWN is what the block
// names (AWS_RESULT_UNKNOWN, its step).
//
// An UPDATE_ALIAS left INTENT or UNKNOWN is resolved BEFORE deciding, with X2's alias
// Verify (lease Guard, double photo, settle): applied -> the step is CONFIRMED, the
// previous version is restored (Controller.RestoreAfterResolvedMove, the same restore
// RollbackAfterFailure runs) and the OP closes ROLLED_BACK; undecidable -> the step stays
// and the service blocks AWS_RESULT_UNKNOWN for resume; not applied -> the step is closed
// FAILED (ErrNotApplied). If then EVERY alias of the run was seen unmoved (nothing to
// restore, nothing unreadable) no traffic changed at all and the operation ends FAILED
// through S5's CloseFailed (VERIFIED_NOT_APPLIED): OP FAILED, STATE AVAILABLE, no lease,
// the generation unchanged and no baseline. The same FailInput is re-sent up to
// failCloseAttempts times, only after ErrResultUnknown or a transient error (never after
// ErrTransactionCanceled, ErrInvalidInput or a lost lease); if it cannot be written the
// service BLOCKS with the detail. With any alias moved CloseFailed is never called.
// Report FAILED, exit code 1, failReason and failedStep. A re-run of the same request id
// is answered from the OP (store.RequestFailed): exit 1, no lease, no new operation; a
// new request id is needed to try again. RollbackAfterFailure itself never reverts
// INTENT/UNKNOWN.
//
// A failure of persistBaselines after its retries ran out on ErrResultUnknown blocks
// without harm instead of resolving its own write (R3 resolves it).
//
// Known limits of the tests: the fake of Lambda does not move a function's RevisionId
// on concurrency, tags or async calls (T0 measures that against AWS), so the re-read after
// a runtime field is covered with a test double that does move it; and a publish with no
// Version is unreachable through X3, whose own checks fail first, so that guard is
// defensive.
//
// The close itself checks AWS after the steps: every function of the package exists and
// is stable (planner.Classify's check, waited for a bounded time, Failed refuses),
// the deleted ones are gone, the alias serves only the published version, provisioned
// concurrency is READY and equal, reserved concurrency and tags are as requested.
// Asynchronous invoke is not compared (its observed shape differs from the package's).
//
// Provisioned concurrency that is still IN_PROGRESS when the steps end is not a failure:
// moving an alias that has it re-provisions it (about 3 minutes, T0 run 272be83e), and the
// RevisionIds of the alias and of both versions change when it turns READY. When the
// package asks for the same value no step waits for it, so the close does (up to 15 minutes,
// 10 s apart) and observes once more after READY, so the baseline holds the RevisionIds the
// next deploy finds. If it never gets there a forward close refuses. The rollback close of the run
// waits and observes again the same way, but when the wait is exhausted it does NOT fail: the
// forward flag only governs FinalStateError, so it closes with what AWS has.
//
// Session.Finish goes after the close or the block, for every disposition: Deploy
// calls it for Done and Resume sessions too.
//
// # Decisions for the X6/L2 mismatch (G1-B)
//
// L2 plans, per function, PREFLIGHT, UPDATE_ALIAS, provisioned concurrency,
// VALIDATE_STAGE, and ONE global VALIDATE_SERVICE; X6's Controller.Rollout runs the
// three steps and a VALIDATE_SERVICE of ONE function as a unit. Option (a) (Rollout
// per function) cannot work: X5 and X8 refuse every step that is not a delete after
// a VALIDATE_SERVICE in the ledger, so the second function of a plan would find its
// PREFLIGHT "after the validation". Option (c) (change L2) was not needed. This is
// option (b), driving the plan step by step with X6's public calls (Baseline,
// Preflight, MoveAlias, ValidateStage, ValidateService, RollbackAlias), and
// reproducing Rollout's sequence and rollback exactly:
//
//   - UPDATE_ALIAS of L2 is the whole sequence of moves of Rollout for that function,
//     with the stage validation between the intermediate ones (10%, 50% ... then 100%);
//     VALIDATE_STAGE of L2 is the bake after 100%. A new alias moves straight to 100%.
//   - Provisioned concurrency lives on the alias and cannot be split: a function that
//     wants it gets the direct strategy (as deployer.bluegreen and X6 say), so the
//     alias is whole when the field is applied, after UPDATE_ALIAS as L2 orders. X6
//     validates stages only for a gradual rollout: for a direct flip VALIDATE_STAGE is
//     planned and not run (the field's own step waits until READY). The old "apply it
//     to the OLD version" worry belongs to the option that was not taken.
//   - The global VALIDATE_SERVICE is the aggregate of one X6 ValidateService per
//     function that rolled out (N adjacent ledger rows, nothing between them).
//   - The Baseline of X6 (BlueVersion, traffic class) is read ONCE per function before
//     the first change and held for the whole run; never recomputed after an alias
//     moved. It is persisted BEFORE any alias moves, in the FUNCTION row of the
//     operation (model.FunctionRow.BlueVersion and TrafficClass, contract-11), once,
//     under the lease fence and with attribute_not_exists, so it is never overwritten.
//     R3 and R4 rebuild it with ReadAliasBaseline (no recomputation; an unknown class
//     reads as low traffic; an empty BlueVersion is a new alias).
//
// A plan that only deletes, or only changes runtime fields, still has a global
// VALIDATE_SERVICE with nothing rolled out, and X5 refuses to delete without a
// CONFIRMED VALIDATE_SERVICE whose result is a passed healthcheck, which nobody may
// synthesize. Decision (accepted by Nico; docs/recovery/validation-without-rollout.md): when something
// later needs the validation (a delete, the removal of stale triggers) and nothing
// rolled out, the functions that REMAIN are validated with a real healthcheck of
// their alias; a function without a healthcheck is left out of that set (X6 would
// record "skipped" and X5/X8 refuse after it). If no function can be validated, a
// plan that deletes is refused BEFORE any change (UNSUPPORTED_CHANGE), and the removal
// of stale triggers is skipped with a warning (never forced). Both messages carry
// Workaround (classic path, or a validable change). With nothing to delete
// and nothing to remove, an unchanged service has no VALIDATE_SERVICE row at all.
//
// # RevisionId
//
// A created function gets its RevisionId read after CREATE_FUNCTION (the Kit has no
// seed for it), and the RevisionId of a function is re-read after each runtime field
// step (reserved/provisioned concurrency, async invoke, tags): those calls carry
// none and may move it (T0 measures which ones do). httpapi.AddAPIGatewayPermission
// (internal/httpapi) has no RevisionId: it is a known gap of the HTTP API reconcile
// and an OBLIGATION of whoever changes that package under a contract; G1-B does not
// touch it.
//
// # Finishing a session
//
// Session.Finish goes AFTER the close or the block: it cancels Session.Ctx and
// ends recovery.run. Done and Resume sessions need Finish too (they leave the
// run span open otherwise). Finish releases nothing: the release is S5's
// (the close) or recover.Block's. If the process dies, the lease expires and R2
// takes the turn.
//
// # Contract requests (not edited here)
//
//   - The event `blocked` is emitted without attributes (RunResult is not an
//     Attributer; FinishRun writes deploy.block.*), and the catalog has no
//     `drift.blocked`: drift is `drift.detected` on recovery.plan plus `blocked`
//     on recovery.run. Request to O0.
//   - --adopt-drift has no field in Input: adopting drift is R5's.
//
// # Secrets
//
// The Plan holds resolved environment values in memory (they are sent to Lambda
// by the steps). Never serialize, log or attach a Plan to a span; Plan.Summary
// is the printable form. Baselines persisted to S3 never carry env values.
package run
