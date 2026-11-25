// Package baseline stores and reads the last good state (baseline) in S3.
//
// A baseline is written once per generation at
// baselines/<service>/<stage>/<generation>.json with an If-None-Match: *
// condition, so it is never overwritten. The document is canonical JSON (map
// keys sorted, integers without decimals), so the same state always gives the
// same bytes and the same SHA-256. Shared types come from
// internal/recovery/model and the S3 client from internal/recovery/awsapi. See
// docs/recovery/CONTRACTS.md.
package baseline
