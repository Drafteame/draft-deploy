// Package baseline stores and reads the last good state (baseline) in S3.
//
// K0 only fixes the package and its (still empty) interface; S4 fills it in.
// Shared types come from internal/recovery/model and AWS clients from
// internal/recovery/awsapi. See docs/recovery/CONTRACTS.md.
package baseline

// Baseline is intentionally empty in K0.
type Baseline any
