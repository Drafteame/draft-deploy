// Package pkgstore uploads, downloads and verifies packages with their manifest in S3.
//
// K0 only fixes the package and its (still empty) interface; P1 and P2 fills it in.
// Shared types come from internal/recovery/model and AWS clients from
// internal/recovery/awsapi. See docs/recovery/CONTRACTS.md.
package pkgstore

// PackageStore is intentionally empty in K0.
type PackageStore any
