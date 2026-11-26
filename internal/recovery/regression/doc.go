// Package regression holds REG-1: the guard that a deploy WITHOUT the
// recoverable-deploy flags (--state-table, --package-bucket, --request-id) does
// exactly what origin/main does.
//
// How it works. The harness (harness_test.go) builds a deployer.Deployer through
// the only seam main offers, deployer.New(aws.Config), with an aws.Config whose
// HTTPClient is an in-process AWS endpoint. That endpoint records every AWS call
// (service, operation, normalized parameters) in order and serves Lambda from the
// B1 fakes (internal/recovery/testkit/fakes). The scenarios in scenarios_test.go
// run Deployer.Deploy and compare the recorded sequence plus the DeployResult
// with the golden files in testdata/golden, which were captured by running the
// SAME harness on origin/main (see testdata/golden/MAIN_SHA).
//
// Regenerating the golden from a main SHA:
//
//	internal/recovery/regression/regen-golden.sh <main-sha>
//
// The script checks the SHA out in a separate worktree, copies in only the
// harness and the fakes (untracked files), runs the harness in write mode and
// copies the JSON back. Never commit in that worktree.
//
// Scope and limits.
//   - The unit under test is deployer.Deployer.Deploy, which is what makes the
//     per-function AWS calls (Lambda, CloudWatch, CloudWatch Logs). Lambda is
//     served by the B1 fake; CloudWatch answers "no datapoints" (its rpc-v2-cbor
//     parameters are not recorded, only the operation); Logs/EventBridge answer {}.
//   - actions/deploy.Exec cannot be run here: it loads real AWS credentials, calls
//     STS, shells out to pkl and builds Go binaries, and main has no injection
//     point for any of it. The recovery flags live above that seam, so the "empty
//     flags" sibling test sets their environment variables to the empty string.
//   - Log lines (Logf) and the HTTP API / IAM / EventBridge-rule paths of Exec are
//     not compared.
package regression
