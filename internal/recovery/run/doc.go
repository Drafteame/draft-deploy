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
// # Decision pending for G1-B: how X6 and the plan fit
//
// L2's order and X6's Controller.Rollout do not match one to one:
//
//   - Rollout runs PREFLIGHT, the UPDATE_ALIAS moves, VALIDATE_STAGE and a
//     VALIDATE_SERVICE of ONE function as a unit; L2 plans per function PREFLIGHT,
//     UPDATE_ALIAS, provisioned concurrency, VALIDATE_STAGE, and ONE global
//     VALIDATE_SERVICE after RECONCILE_HTTP_API and SYNC_TRIGGERS.
//   - Provisioned concurrency (a field of the alias) sits between UPDATE_ALIAS
//     and VALIDATE_STAGE in the plan, but Rollout does not stop there.
//
// Options for G1-B (not decided here, X6 is not touched): (a) run Rollout per
// function and treat L2's global VALIDATE_SERVICE as the aggregate of the
// per-function ones (X5 needs a CONFIRMED passed VALIDATE_SERVICE), with the
// provisioned concurrency applied with the direct strategy before Rollout; (b)
// ask X6 for finer steps (Preflight, MoveAlias, ValidateStage, ValidateService as
// public calls, they exist) and drive the plan step by step, which follows L2
// exactly but must reproduce Rollout's rollback logic; (c) change L2 to the shape
// of Rollout.
//
// Further notes for G1-B:
//
//   - A plan with only DELETE_FUNCTION steps, or only runtime fields, still has a
//     VALIDATE_SERVICE step with ValidateService == [] (no function is rolled
//     out), and X5 demands a CONFIRMED VALIDATE_SERVICE with a passed healthcheck
//     that nobody may synthesize. How to validate (or to refuse the delete) in that
//     case is a G1-B decision.
//   - Option (a) above (provisioned concurrency with the direct strategy before
//     Rollout) applies it to the OLD version, because provisioned concurrency
//     lives on the alias; T0 must confirm that against AWS before relying on it.
//   - --adopt-drift has no field in Input: adopting drift is R5's.
//
// # Finishing a session
//
// Session.Finish goes AFTER the close or the block: it cancels Session.Ctx and
// ends recovery.run. Done and Resume sessions need Finish too (they leave the
// run span open otherwise). Finish releases nothing: the release is S5's
// (ReleaseWrite) or recover.Block's. If G1-B dies, the lease expires and R2 takes
// the turn.
//
// # Contract requests (not edited here)
//
//   - The event `blocked` is emitted without attributes (RunResult is not an
//     Attributer; FinishRun writes deploy.block.*), and the catalog has no
//     `drift.blocked`: drift is `drift.detected` on recovery.plan plus `blocked`
//     on recovery.run. Request to O0.
//
// # Secrets
//
// The Plan holds resolved environment values in memory (they are sent to Lambda
// by the steps). Never serialize, log or attach a Plan to a span; Plan.Summary
// is the printable form. Baselines persisted to S3 never carry env values.
package run
