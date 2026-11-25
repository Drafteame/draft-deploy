// Package planner classifies functions, detects drift, checks generations and the IAM rule.
//
// K0 only fixes the package and its (still empty) interface; L2-L5 fills it in.
// Shared types come from internal/recovery/model and AWS clients from
// internal/recovery/awsapi. See docs/recovery/CONTRACTS.md.
package planner

// Planner is intentionally empty in K0.
type Planner any
