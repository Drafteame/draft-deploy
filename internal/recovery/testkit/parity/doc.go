// Package parity checks that the in-memory Lambda fake of B1 (testkit/fakes)
// behaves like real AWS Lambda. Every scenario runs the same Lambda calls
// against the fake and, only when explicitly enabled, against a disposable
// function in a dev account, and compares error codes, HTTP statuses and the
// relevant response fields. The test files carry the build tag "parity"; see
// docs/recovery/parity-runbook.md.
//
// Nothing in this package touches AWS unless DRAFT_DEPLOY_PARITY_AWS=1.
package parity
