// Package store persists STATE, REQUEST, OP, FUNCTION and STEP rows in DynamoDB and enforces the five race rules.
//
// K0 only fixes the package and its (still empty) interface; S1 (then S2, S3, S5, S7) fills it in.
// Shared types come from internal/recovery/model and AWS clients from
// internal/recovery/awsapi. See docs/recovery/CONTRACTS.md.
package store

// Store is intentionally empty in K0.
type Store any
