package planner

import (
	"errors"
	"fmt"

	"github.com/Drafteame/draft-deploy/internal/recovery/model"
)

// Generation errors. Both work with errors.Is.
var (
	// ErrStalePackage: another deploy closed after the plan was built.
	ErrStalePackage = errors.New("planner: stale package")
	// ErrGenerationIntegrity: the generations cannot both be true (the state
	// went backwards, or a value is negative). reauthorize does not fix this.
	ErrGenerationIntegrity = errors.New("planner: generation integrity violated")
)

// StalePackageError says the plan was built against generation Base and STATE
// is now at Current > Base. errors.Is(err, ErrStalePackage) is true.
//
// Running prepare again for the same package does NOT refresh the base stored in the
// manifest in S3 (never overwritten: same code and config, same hash); the deploy command
// takes the generation its own prepare read instead (run.Input.PreparedBase). The
// ways out are `reauthorize`, or changing the code or config so prepare produces
// a new package (new hash, new manifest, current generation).
type StalePackageError struct {
	Base    int64 // OP.baseGeneration
	Current int64 // STATE.generation
}

// Error implements error.
func (e *StalePackageError) Error() string {
	return fmt.Sprintf("planner: stale package: prepared against generation %d but the service is at generation %d (another deploy closed since); nothing was changed in AWS; run `reauthorize` if you really want this package, or change the code to prepare a new one (preparing the same package again does not refresh its base generation) (the plan is then recomputed against the current state, not reused as is)", e.Base, e.Current)
}

// Is implements errors.Is.
func (e *StalePackageError) Is(target error) bool { return target == ErrStalePackage }

// CheckGeneration is the pure generation rule (SPEC #campos baseGeneration; CH-01.4
// and CH-04.2): it compares the generation a plan was built against (base) with
// the service's current STATE.generation (current).
//
//   - base == current: nil, the plan may go on.
//   - base < current: *StalePackageError (ErrStalePackage); another deploy closed.
//   - base > current, or any value < 0: ErrGenerationIntegrity; state cannot go
//     backwards, so something is wrong and reauthorize must not paper over it.
//
// Where base comes from: prepare (P1), when it has a state table, reads
// STATE.generation with a read-only GetItem and stores it in
// Manifest.BaseGeneration (CONTRACTS rd/k0-contract-7); a new OP takes it as its
// OP.baseGeneration (see ManifestBase and CheckManifestGeneration). A package
// prepared before another deploy closed is rejected when the OP is created. When
// the manifest has no value (nil: prepare had no table or an older executor) the
// OP takes the generation current at its start, the earlier behavior: such a
// package cannot be recognised as stale at creation, only when an OP is resumed
// by a re-run (CH-01.4) with BaseGeneration < STATE.generation. At reserve time
// the write itself also requires generation = baseGeneration (CH-04.2, store
// condition); this function is the early, pure check that runs before any AWS call.
func CheckGeneration(base, current int64) error {
	switch {
	case base < 0 || current < 0:
		return fmt.Errorf("%w: base %d, current %d", ErrGenerationIntegrity, base, current)
	case base > current:
		return fmt.Errorf("%w: base generation %d is ahead of the current %d", ErrGenerationIntegrity, base, current)
	case base < current:
		return &StalePackageError{Base: base, Current: current}
	}
	return nil
}

// CheckOpGeneration applies CheckGeneration to op.BaseGeneration and state.Generation.
func CheckOpGeneration(op model.Op, state model.State) error {
	return CheckGeneration(op.BaseGeneration, state.Generation)
}

// NeedsReplan says whether resume must recompute the plan (classification and
// steps) instead of reusing the one computed against the old generation: true
// when the op carries a reauthorization (ReauthorizedBy), because the AWS state
// the old plan was built on is no longer the current one. reauthorize only
// re-bases the generation; it never recomputes the plan. Resume (R-task) calls
// this before executing.
func NeedsReplan(op model.Op) bool { return op.ReauthorizedBy != "" }

// ManifestBase is the baseGeneration a NEW op takes (G1/L4, CONTRACTS
// rd/k0-contract-7). prepare (P1) writes Manifest.BaseGeneration (the
// STATE.generation it read) when it had a state table; the op takes that value.
// When the manifest has no value (nil: prepare had no table, or an older
// executor) the op takes current, the generation at its start: the package
// cannot be recognised as stale (documented limitation, the old behavior).
// fromManifest says which of the two happened.
func ManifestBase(m model.Manifest, current int64) (base int64, fromManifest bool) {
	if m.BaseGeneration == nil {
		return current, false
	}
	return *m.BaseGeneration, true
}

// CheckManifestGeneration returns the base a new op takes and applies
// CheckGeneration to it against the current STATE.generation: a package
// prepared against N while the service is at N+1 gives *StalePackageError (G1
// creates the op with that base and stops; reauthorize re-bases it). Manifest
// without the field: base == current, always passes.
func CheckManifestGeneration(m model.Manifest, current int64) (int64, error) {
	base, _ := ManifestBase(m, current)
	return base, CheckGeneration(base, current)
}

// IsRerunOfLastRelease is the one exception to the stale-package rule: a package
// prepared against generation base is accepted at generation current > base when the
// facts the caller read from STATE and from the OP row that closed the service into
// current say that the package is the last release of the service:
//
//   - last is the OP that closed generation current (last.ClosedGeneration == current);
//   - last.PackageRef equals packageRef: the close came from the very same package
//     (same manifest URI, which carries the package hash);
//   - and one of:
//     SUCCEEDED, at any distance: this package is the last real release, so running it
//     again is a redeploy of what is live. The plan decides what is left to do: all NOOP
//     closes without a new generation (store.CloseNoop), a difference is reconciled and
//     closes generation current+1.
//     ROLLED_BACK with current == base+1: that close put the traffic back on the previous
//     versions, so the live state equals the content of generation base.
//
// Anything else (another package, ADOPTED, two rollbacks, a missing OP) stays stale. In
// particular A, then B, then A again is stale: the last close is B's, and A would put old
// code over B (reauthorize or revert). The plan is NOT taken from the package: run.plan
// reads the CURRENT baseline (STATE.baselineRef), observes AWS, and the new OP is created
// with baseGeneration = current, so nothing is diffed against the old baseline.
func IsRerunOfLastRelease(base, current int64, last *model.Op, packageRef string) bool {
	if current <= base || last == nil || last.ClosedGeneration != current || packageRef == "" || last.PackageRef != packageRef {
		return false
	}
	switch last.Status {
	case model.OpSucceeded:
		return true
	case model.OpRolledBack:
		return current == base+1
	}
	return false
}
