// Package regression holds REG-1: the guard that a deploy WITHOUT the
// recoverable-deploy flags (--state-table, --package-bucket, --request-id) does
// exactly what origin/main does.
//
// How it works. The harness (harness_test.go) builds a deployer.Deployer through
// the only seam main offers, deployer.New(aws.Config), with an aws.Config whose
// HTTPClient is an in-process AWS endpoint. That endpoint records every AWS call
// (service, operation, normalized parameters) in order and serves Lambda from the
// B1 fake (internal/recovery/testkit/fakes). Event source mappings, function
// policies and EventBridge rules are small stateful stand-ins in the harness.
// CloudWatch is answered by an SDK middleware that records the typed
// GetMetricStatistics input (Namespace, MetricName, Period, Statistics,
// Dimensions, window length) and serves scripted Errors/Invocations sums.
// The scenarios (scenarios_test.go, scenarios_more_test.go) run Deployer.Deploy
// and compare the recorded sequence plus the DeployResult and error with the
// golden files in testdata/golden, captured by running the SAME harness on
// origin/main (testdata/golden/MAIN_SHA).
//
// Regenerating the golden from a main SHA:
//
//	internal/recovery/regression/regen-golden.sh <main-sha>
//
// The script checks the SHA out in a separate worktree, copies in only the
// harness and the Lambda fake (lambda.go, invoke.go, doc.go: no repo imports,
// the script refuses otherwise) as untracked files, and runs with MAIN'S OWN
// go.mod/go.sum, so the golden is "main's code with main's AWS SDK". A wire change
// caused by an SDK bump in a branch therefore shows up as a diff instead of being
// baked into the golden. Never commit in that worktree.
//
// What this test does and does not prove.
//   - It proves that, for these scenarios, deployer.Deployer makes the same AWS
//     calls and returns the same results as main, and (TestDefaultDeploy...) that
//     the default deploy path does not import internal/recovery/....
//   - It does NOT test the flags layer. actions/deploy.Exec cannot be run here: it
//     loads real AWS credentials, calls STS, shells out to pkl and builds Go
//     binaries, and main has no injection point for any of it. Until a seam in Exec
//     exists (task EXEC-SEAM, a separate PR), nothing here exercises "Exec with
//     empty flags", so a pass against rd/integration-preview does NOT validate G1
//     (the wiring of --state-table/--package-bucket/--request-id into Exec). What
//     the flag layer gets today: TestResolveWithoutRecoveryConfigIsDisabled (an
//     unset or empty configuration resolves to "off", no error) and the import
//     graph test.
//
// Not covered (no way to exercise it without touching production code, or not
// modelled by the harness):
//   - actions/deploy.Exec as a whole: HTTP API reconcile, IAM role ensure, SSM
//     resolution, PKL evaluation, build, parallel deploys, summary, DryRun.
//   - Log lines (Logf) are not compared.
//   - deployer.waitForActive on a function that stays Pending (the fake creates
//     functions Active) and the non-ready polling of provisionedPollSleep.
//   - deployer.ensureAlias (unused in main), GoArch, and the real-time defaults of
//     DefaultRolloutConfig (minutes between steps): scenarios pass a fast policy.
//   - CloudWatch is answered by middleware, so its CBOR wire encoding is not
//     compared; the typed input is.
//   - Concurrent multi-function ordering (Deploy is per function).
package regression
