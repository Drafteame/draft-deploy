// Package run orchestrates a complete recoverable deploy.
//
// K0 only fixes the package and its (still empty) interface; G1 fills it in.
// Shared types come from internal/recovery/model and AWS clients from
// internal/recovery/awsapi. See docs/recovery/CONTRACTS.md.
package run

// Runner is intentionally empty in K0.
type Runner any
