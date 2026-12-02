// Package baseline stores and reads the last good state (baseline) in S3.
//
// A baseline is written at a content-addressed key,
// baselines/<service>/<stage>/<generation>-<sha256>.json (contract-13), with an
// If-None-Match: * condition, so it is never overwritten and never collides:
// the same content is the same key (an idempotent retry), other content is
// another key (an orphan of a failed close is harmless). The close stores the
// exact key and the hash in STATE; every reader gets the key from STATE
// (Get takes the Ref), never from a generation. The document is canonical JSON (map
// keys sorted, integers without decimals), so the same state always gives the
// same bytes and the same SHA-256. Shared types come from
// internal/recovery/model and the S3 client from internal/recovery/awsapi. See
// docs/recovery/CONTRACTS.md.
//
// What is persisted: the observed state of each function, with environment
// variables reduced to their sorted NAMES (PublishedConfig.EnvKeys) plus the
// RevisionId of the published configuration. Env VALUES are never persisted
// (not in S3, DynamoDB, spans or logs): PublishedConfig.Env is json:"-", so the
// type itself keeps them out of the baseline. Drift on env is detected by
// comparing keys and RevisionId, never values. After Get, Env is nil.
package baseline
