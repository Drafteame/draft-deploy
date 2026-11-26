// Package model holds the shared types of the recoverable deploy mode: the
// DynamoDB row shapes, their enums, the Snapshot of AWS and the package
// Manifest. It has no behavior beyond key construction and lives under one
// owner (K0); every other recovery package consumes it and must not redefine it.
// See docs/recovery/CONTRACTS.md.
package model
