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
// # Secrets
//
// The Plan holds resolved environment values in memory (they are sent to Lambda
// by the steps). Never serialize, log or attach a Plan to a span; Plan.Summary
// is the printable form. Baselines persisted to S3 never carry env values.
package run
