// Package observe reads AWS and returns a model.Snapshot.
//
// K0 only fixes the package and its (still empty) interface; L1 fills it in.
// Shared types come from internal/recovery/model and AWS clients from
// internal/recovery/awsapi. See docs/recovery/CONTRACTS.md.
package observe

// Observer is intentionally empty in K0.
type Observer any
