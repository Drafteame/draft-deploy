// Package engine runs steps (INTENT, call, CONFIRMED|FAILED|UNKNOWN) and verifies unknown ones against AWS.
//
// K0 only fixes the package and its (still empty) interface; X1 and X2 fills it in.
// Shared types come from internal/recovery/model and AWS clients from
// internal/recovery/awsapi. See docs/recovery/CONTRACTS.md.
package engine

// Engine is intentionally empty in K0.
type Engine any
