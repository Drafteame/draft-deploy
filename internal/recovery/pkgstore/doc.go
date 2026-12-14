// Package pkgstore uploads, downloads and verifies packages with their manifest in S3.
//
// A package lives under packages/<service>/<stage>/<hash>/ in the package
// bucket: one <function>.zip per function plus manifest.json. Objects are
// written with If-None-Match: * so a package is never overwritten and
// uploading the same package twice is a no-op.
//
// Shared types come from internal/recovery/model and AWS clients from
// internal/recovery/awsapi. See docs/recovery/CONTRACTS.md.
package pkgstore
