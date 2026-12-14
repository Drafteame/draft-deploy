// Package testkit provides fakes of Lambda, S3, GitHub and CloudFormation, a fault injector and a DynamoDB fake or Local.
//
// K0 only fixes the package and its (still empty) interface; B1 and B2 fills it in.
// Shared types come from internal/recovery/model and AWS clients from
// internal/recovery/awsapi. See docs/recovery/CONTRACTS.md.
package testkit

// Kit is intentionally empty in K0.
type Kit any
