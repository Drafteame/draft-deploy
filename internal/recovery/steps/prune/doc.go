// Package prune deletes old published Lambda versions without ever touching the
// ones a rollback may need (X9). The decision is a pure function (Decide); the
// executor (Prune) only lists, applies the decision and reports.
//
// A version is kept when it is $LATEST, one of the N most recent (default 5),
// pointed to by an alias (including AdditionalVersionWeights), the baseline
// version, or a version of an open or blocked deploy.
//
// A prune failure is information, never a reason to fail or roll back a
// deploy: Prune returns no error, and callers must not map a Result onto the
// outcome of the operation. X1 wraps Prune as a step; no new StepKind is needed
// if it is recorded as DELETE_FUNCTION with a qualifier, or as best-effort
// outside the step log (decision for X1/K0).
package prune
