// Package regression holds the guards of the default (no-flags) deploy path: a
// deploy that does not use --state-table, --package-bucket or --request-id must not
// reach the recoverable-deploy code.
//
// The tests are plain unit tests and run with `go test ./...`:
//
//   - TestRecoveryImportersAreAllowlisted: only internal/actions/... and cmd/... may
//     import internal/recovery/..., with and without -tags faultinject. Those
//     importers must use it only behind recovery.Resolve(...).Enabled(); a graph
//     test cannot check that part, so it stays a review item.
//   - TestDefaultDeployPathDoesNotDependOnRecovery: the default deploy path
//     (internal/deployer) does not depend on internal/recovery at all.
//   - TestResolveWithoutRecoveryConfigIsDisabled: with no flags and no environment
//     the recoverable mode resolves to "off" without an error.
//   - TestExecPublicSignatureIsUnchanged: actions/deploy.Exec keeps the signature
//     cmd/ calls.
//
// There is no comparison against recorded AWS calls of main: it ran green on
// 5ac7bb0 and was retired because nobody uses draft-deploy.
package regression
